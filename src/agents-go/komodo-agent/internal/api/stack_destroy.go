package api

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"cloudiff.local/agents/komodo-agent/internal/dockerops"
	"cloudiff.local/agents/komodo-agent/internal/komodo"
	"cloudiff.local/agents/komodo-agent/internal/state"
)

// stack_destroy ports the `destroy` branch of stack_action
// (cloudif-komodo-agent.py:946) together with
// _cloudif_remove_project_application_containers (770) and
// _cloudif_delete_related_resources (789).
//
// Host effects use the audited surfaces:
//   - container discovery and docker image probes/removal go through hostcmd
//     with fixed argv;
//   - container removal goes through DockerOps (allowlisted names, fixed
//     `docker rm -f`, no shell);
//   - Komodo DestroyStack/DeleteStack/DeleteRepo/DeleteTerminal/DeleteBuild are
//     the existing client calls;
//   - operation polling uses Komodo GetUpdate/ListUpdates instead of mongosh;
//   - the legacy SQLite delete of project_base_state/project_base_revisions is
//     replaced by Store 0003 DeleteProjectBase (never the legacy SQLite file);
//   - images, paths and derived rows are only removed for explicit project /
//     public-number matches (no wildcard SQLite).

var (
	rePubStackName = regexp.MustCompile(`^cloudif-p([0-9]+)-d([0-9]+)$`)
	rePubContainer = regexp.MustCompile(`^cloudif-p([0-9]+)-d([0-9]+)-web$`)
	reBaseEditor   = regexp.MustCompile(`^cloudif-p([0-9]+)-base-editor$`)
)

func (s *Server) handleStackDestroy(w http.ResponseWriter, r *http.Request) {
	if !s.komodoReady(w) {
		return
	}
	payload, err := readJSONObject(w, r, s.cfg.Limits.MaxBody)
	if err != nil {
		writeBodyError(w, err)
		return
	}
	ctx := r.Context()
	project := state.NormalizeProject(pick(payload, "project"))
	tenant := state.NormalizeProject(pick(payload, "tenant"))
	actor := strVal(payload["actor"])
	if strings.TrimSpace(actor) == "" {
		actor = "unknown"
	}

	integration, fail := s.integrationFor(ctx, project)
	if fail != nil {
		writeJSON(w, fail.Status, errorEnvelope(fail.Code, fail.Extra))
		return
	}

	// No integration row: legacy still cleans derived resources and
	// application containers, reports idempotent_absent and writes the audit
	// row. 200 when both cleanups are ok, 422 otherwise.
	if integration.Project == "" {
		derived := s.deleteRelatedResources(ctx, project, payload["public_number"], tenant)
		cleanup := s.removeProjectApplicationContainers(ctx, project)
		ok := cleanup["ok"] == true && derived["ok"] == true
		message := "Projeto ausente do Komodo, mas restaram containers de aplicação."
		if cleanup["ok"] == true {
			message = "Projeto já ausente do Komodo; containers de aplicação verificados."
		}
		result := map[string]any{
			"ok":                ok,
			"stage":             "integration",
			"project":           project,
			"tenant":            tenant,
			"actor":             actor,
			"action":            "destroy",
			"idempotent_absent": true,
			"container_cleanup": cleanup,
			"derived_cleanup":   derived,
			"message":           message,
		}
		status := "failed"
		if ok {
			status = "ok"
		}
		result["audit"] = s.writeAudit(ctx, state.Deployment{
			Project: project, Tenant: tenant, Actor: actor, Action: "destroy",
			Status: status, Message: message,
		}, payload, result)
		code := http.StatusOK
		if !ok {
			code = http.StatusUnprocessableEntity
		}
		writeJSON(w, code, result)
		return
	}

	stackID := normalizeResourceID(integration.StackID)
	stackName := strings.TrimSpace(integration.StackName)

	// Derived cleanup runs before DestroyStack in the legacy handler.
	derivedCleanup := s.deleteRelatedResources(ctx, project, payload["public_number"], tenant)

	attempts := []any{}
	ok := false
	var last komodo.Result
	for _, params := range []map[string]any{
		{"stack": stackID},
		{"id": stackID},
		{"stack_id": stackID},
		{"name": stackName},
	} {
		res := s.komodoCall(ctx, komodo.Execute, "DestroyStack", params)
		alreadyAbsent := strings.Contains(komodoResponseText(res), "Did not find any Stack matching")
		attempt := map[string]any{"op": "DestroyStack", "params": params, "response": res}
		if alreadyAbsent {
			attempt["idempotent_absent"] = true
		}
		attempts = append(attempts, attempt)
		last = res
		if res.OK || alreadyAbsent {
			ok = true
			break
		}
	}

	operationID := ""
	operationFinal := map[string]any{}
	verifiedAbsent := false
	absenceCheck := map[string]any{}
	deleteStack := map[string]any{}
	deleteRepo := map[string]any{}
	repoVerifiedAbsent := true
	repoAbsenceCheck := map[string]any{"ok": true, "found": nil}
	containerCleanup := map[string]any{}

	if ok {
		operationID = komodoResultOperationID(last)
		idempotentAbsent := false
		for _, raw := range attempts {
			if attempt, isMap := raw.(map[string]any); isMap && attempt["idempotent_absent"] == true {
				idempotentAbsent = true
				break
			}
		}
		operationOK := false
		if operationID != "" {
			operationFinal = s.waitKomodoUpdate(ctx, operationID, 180*time.Second)
			operationOK = isTrueBool(operationFinal["success"]) && pyTruthy(operationFinal["end_ts"])
		} else {
			operationOK = idempotentAbsent
		}
		if operationOK && !idempotentAbsent {
			params := map[string]any{"id": stackID}
			res := s.komodoCall(ctx, komodo.Write, "DeleteStack", params)
			deleteStack = v131Envelope(res, komodo.Write, "DeleteStack", params)
		} else {
			deleteStack = map[string]any{"ok": idempotentAbsent, "idempotent_absent": idempotentAbsent}
		}
		verifiedAbsent, absenceCheck = s.stackAbsent(ctx, stackID, stackName)
		repoID, repoName := s.resolveRepoResource(ctx, integration)
		if repoID != "" {
			params := map[string]any{"id": repoID}
			res := s.komodoCall(ctx, komodo.Write, "DeleteRepo", params)
			deleteRepo = v131Envelope(res, komodo.Write, "DeleteRepo", params)
		} else {
			deleteRepo = map[string]any{"ok": true, "skipped": true, "reason": "repo_not_found"}
		}
		repoVerifiedAbsent, repoAbsenceCheck = s.repoAbsent(ctx, repoID, repoName)
		containerCleanup = s.removeProjectApplicationContainers(ctx, project)
		stackFinalOK := verifiedAbsent && containerCleanup["ok"] == true
		repoFinalOK := repoVerifiedAbsent
		ok = operationOK && stackFinalOK && repoFinalOK && derivedCleanup["ok"] == true
	} else {
		containerCleanup = map[string]any{"ok": false, "skipped": true}
	}

	message := "Ação não concluída ou ausência da stack não confirmada."
	if ok {
		message = "Stack destruída e ausência confirmada."
	}
	result := map[string]any{
		"ok":                   ok,
		"project":              project,
		"tenant":               tenant,
		"actor":                actor,
		"action":               "destroy",
		"stack_id":             stackID,
		"stack_name":           stackName,
		"attempts":             attempts,
		"operation_id":         operationID,
		"operation_final":      operationFinal,
		"delete_stack":         deleteStack,
		"verified_absent":      verifiedAbsent,
		"absence_check":        absenceCheck,
		"delete_repo":          deleteRepo,
		"repo_verified_absent": repoVerifiedAbsent,
		"repo_absence_check":   repoAbsenceCheck,
		"container_cleanup":    containerCleanup,
		"derived_cleanup":      derivedCleanup,
		"message":              message,
	}
	status := "failed"
	if ok {
		status = "ok"
	}
	result["audit"] = s.writeAudit(ctx, state.Deployment{
		Project: project, Tenant: tenant, Actor: actor, Action: "destroy",
		Status: status, Message: message,
		StackID: stackID, StackName: stackName,
		RepoID: integration.RepoID, RepoName: integration.RepoName,
	}, payload, result)

	code := http.StatusOK
	if !ok {
		code = http.StatusUnprocessableEntity
	}
	writeJSON(w, code, result)
}

// ---------------------------------------------------------------------------
// Komodo absence checks (cloudif-komodo-agent.py:695-745)
// ---------------------------------------------------------------------------

func (s *Server) stackAbsent(ctx context.Context, stackID, stackName string) (bool, map[string]any) {
	listed := s.komodoCall(ctx, komodo.Read, "ListStacks", map[string]any{})
	if !listed.OK {
		return false, v131Envelope(listed, komodo.Read, "ListStacks", map[string]any{})
	}
	wantedID := normalizeResourceID(stackID)
	wantedName := strings.TrimSpace(stackName)
	for _, raw := range listItems(listed.Data) {
		item, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		itemID := resourceIDOf(item)
		itemName := strings.TrimSpace(strVal(item["name"]))
		if (wantedID != "" && itemID == wantedID) || (wantedName != "" && itemName == wantedName) {
			return false, map[string]any{"ok": true, "found": map[string]any{"id": itemID, "name": itemName}}
		}
	}
	return true, map[string]any{"ok": true, "found": nil}
}

func (s *Server) repoAbsent(ctx context.Context, repoID, repoName string) (bool, map[string]any) {
	listed := s.komodoCall(ctx, komodo.Read, "ListRepos", map[string]any{})
	if !listed.OK {
		return false, v131Envelope(listed, komodo.Read, "ListRepos", map[string]any{})
	}
	wantedID := normalizeResourceID(repoID)
	wantedName := strings.TrimSpace(repoName)
	for _, raw := range listItems(listed.Data) {
		item, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		itemID := resourceIDOf(item)
		itemName := strings.TrimSpace(strVal(item["name"]))
		if (wantedID != "" && itemID == wantedID) || (wantedName != "" && itemName == wantedName) {
			return false, map[string]any{"ok": true, "found": map[string]any{"id": itemID, "name": itemName}}
		}
	}
	return true, map[string]any{"ok": true, "found": nil}
}

func (s *Server) resolveRepoResource(ctx context.Context, integration state.Integration) (string, string) {
	repoID := normalizeResourceID(integration.RepoID)
	repoName := strings.TrimSpace(integration.RepoName)
	if repoID != "" {
		return repoID, repoName
	}
	listed := s.komodoCall(ctx, komodo.Read, "ListRepos", map[string]any{})
	for _, raw := range listItems(listed.Data) {
		item, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		name := strings.TrimSpace(strVal(item["name"]))
		if repoName != "" && name == repoName {
			return resourceIDOf(item), name
		}
		if repoName == "" && name == strings.TrimSpace(integration.StackName) {
			return resourceIDOf(item), name
		}
	}
	return "", repoName
}

// ---------------------------------------------------------------------------
// Project container discovery/removal
// (cloudif-komodo-agent.py:747-785)
// ---------------------------------------------------------------------------

func labelString(labels map[string]any, key string) string {
	if labels == nil {
		return ""
	}
	return strVal(labels[key])
}

func labelsAreDatabase(labels map[string]any, name, service string) bool {
	lowered := strings.ToLower(name + " " + service + " " + marshalAudit(labels))
	for _, marker := range []string{
		"cloudif.role=database", "cloudif.service=database", "-db-", "_db_", "postgres", "supabase-db",
	} {
		if strings.Contains(lowered, marker) {
			return true
		}
	}
	// The legacy marker expected `cloudif.role=database`, but labels are
	// serialized as JSON with a colon; honour the explicit label intent too.
	if strings.EqualFold(labelString(labels, "cloudif.role"), "database") ||
		strings.EqualFold(labelString(labels, "cloudif.service"), "database") {
		return true
	}
	return false
}

func pathUnderRoot(path, root string) bool {
	if strings.TrimSpace(path) == "" || strings.TrimSpace(root) == "" {
		return false
	}
	p := filepath.ToSlash(filepath.Clean(path))
	r := strings.TrimSuffix(filepath.ToSlash(filepath.Clean(root)), "/")
	return strings.HasPrefix(p, r+"/")
}

func (s *Server) projectContainers(ctx context.Context, project string) map[string]any {
	project = state.NormalizeProject(project)
	expectedRoot := resolveLocalPath(s.projectStackDir(project))
	items := []any{}
	errs := []any{}
	ps := s.hostRun(ctx, "docker", []string{"ps", "-a", "--format", "{{.ID}}"}, "", 30*time.Second)
	ids := strings.Fields(ps.Stdout)
	if len(ids) > 2000 {
		ids = ids[:2000]
	}
	for _, cid := range ids {
		raw := s.hostRun(ctx, "docker", []string{"inspect", cid}, "", 20*time.Second)
		if !raw.OK() {
			errs = append(errs, map[string]any{"id": cid, "error": clipRunes(raw.DetailHead(300), 300)})
			continue
		}
		rows, err := dockerInspectRowsFromStdout(raw.Stdout)
		if err != nil || len(rows) == 0 {
			detail := "invalid inspect output"
			if err != nil {
				detail = clipRunes(redactError(err), 300)
			}
			errs = append(errs, map[string]any{"id": cid, "error": detail})
			continue
		}
		info := rows[0]
		cfg := childMap(info, "Config")
		labels := mapField(cfg, "Labels")
		if labels == nil {
			labels = map[string]any{}
		}
		name := strings.TrimPrefix(strVal(info["Name"]), "/")
		configFiles := labelString(labels, "com.docker.compose.project.config_files")
		explicitProject := labelString(labels, "cloudif.project")
		belongs := explicitProject == project
		if !belongs {
			for _, candidate := range strings.Split(configFiles, ",") {
				if pathUnderRoot(strings.TrimSpace(candidate), expectedRoot) {
					belongs = true
					break
				}
			}
		}
		if !belongs {
			continue
		}
		service := labelString(labels, "com.docker.compose.service")
		if service == "" {
			service = labelString(labels, "cloudif.service")
		}
		items = append(items, map[string]any{
			"id":           cid,
			"name":         name,
			"labels":       labels,
			"service":      service,
			"database":     labelsAreDatabase(labels, name, service),
			"config_files": configFiles,
		})
	}
	stderr := rawClip(ps.Stderr, 500)
	return map[string]any{
		"ok":            ps.OK() && len(errs) == 0,
		"items":         items,
		"errors":        errs,
		"stderr":        stderr,
		"expected_root": expectedRoot,
	}
}

func (s *Server) removeProjectApplicationContainers(ctx context.Context, project string) map[string]any {
	before := s.projectContainers(ctx, project)
	beforeItems, _ := before["items"].([]any)
	removed := []string{}
	errs := []any{}
	for _, raw := range beforeItems {
		item, _ := raw.(map[string]any)
		if item == nil || item["database"] == true {
			continue
		}
		name := strVal(item["name"])
		ref := name
		if strings.TrimSpace(ref) == "" {
			ref = strVal(item["id"])
		}
		var removeErr error
		if s.dockerOps == nil {
			removeErr = dockerops.ErrUnavailable
		} else {
			removeErr = s.dockerOps.Remove(ctx, ref, dockerops.RemoveOptions{Force: true})
		}
		if removeErr == nil {
			removed = append(removed, name)
			continue
		}
		detail := redactError(removeErr)
		if strings.TrimSpace(detail) == "" {
			detail = "remove_failed"
		}
		errs = append(errs, map[string]any{"name": name, "error": clipRunes(detail, 500)})
	}
	if before["ok"] != true {
		errs = append(errs, map[string]any{"name": "", "error": "container_discovery_failed", "stage": "before"})
	}
	after := s.projectContainers(ctx, project)
	if after["ok"] != true {
		errs = append(errs, map[string]any{"name": "", "error": "container_discovery_failed", "stage": "after"})
	}
	afterItems, _ := after["items"].([]any)
	remainingApplication := []any{}
	preservedDatabase := []string{}
	for _, raw := range afterItems {
		item, _ := raw.(map[string]any)
		if item == nil {
			continue
		}
		if item["database"] == true {
			preservedDatabase = append(preservedDatabase, strVal(item["name"]))
			continue
		}
		remainingApplication = append(remainingApplication, item)
	}
	return map[string]any{
		"ok":                    len(errs) == 0 && len(remainingApplication) == 0,
		"removed":               removed,
		"errors":                errs,
		"remaining_application": remainingApplication,
		"preserved_database":    preservedDatabase,
	}
}

func rawClip(s string, n int) string {
	if n <= 0 {
		return ""
	}
	if len(s) > n {
		return s[:n]
	}
	return s
}

// ---------------------------------------------------------------------------
// Derived resources (cloudif-komodo-agent.py:789-944)
// ---------------------------------------------------------------------------

type derivedPubStack struct {
	id   string
	name string
}

func sortedAnySet(m map[string]bool) []any {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]any, 0, len(keys))
	for _, k := range keys {
		out = append(out, k)
	}
	return out
}

func sortedStringSet(m map[string]bool) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func (s *Server) deleteRelatedResources(ctx context.Context, project string, publicNumberRaw any, tenant string) map[string]any {
	project = state.NormalizeProject(project)
	tenant = state.NormalizeProject(tenant)
	publicNumbers := map[string]bool{}
	if n, ok := pyIntStrict(publicNumberRaw); ok && n > 0 {
		publicNumbers[strconv.Itoa(n)] = true
	}
	baseName := "cloudif-" + project
	terminalPrefix := baseName + "-"

	type section struct {
		matched   []any
		deleted   []any
		destroyed []any
		errors    []any
		key       string
	}
	terminals := &section{key: "terminals", matched: []any{}, deleted: []any{}, destroyed: []any{}, errors: []any{}}
	pubStacksSec := &section{key: "publication_stacks", matched: []any{}, deleted: []any{}, destroyed: []any{}, errors: []any{}}
	builds := &section{key: "builds", matched: []any{}, deleted: []any{}, destroyed: []any{}, errors: []any{}}
	images := &section{key: "images", matched: []any{}, deleted: []any{}, destroyed: []any{}, errors: []any{}}
	paths := &section{key: "paths", matched: []any{}, deleted: []any{}, destroyed: []any{}, errors: []any{}}

	result := map[string]any{
		"ok":                     true,
		"project":                project,
		"tenant_preserved":       tenant,
		"public_numbers":         []any{},
		"tenant_stack_preserved": "cloudif-tenant-" + tenant,
	}
	syncSection := func(sec *section) {
		m := map[string]any{"matched": sec.matched, "deleted": sec.deleted, "errors": sec.errors}
		if sec.key == "publication_stacks" {
			m["destroyed"] = sec.destroyed
		}
		result[sec.key] = m
	}
	syncAll := func() {
		for _, sec := range []*section{terminals, pubStacksSec, builds, images, paths} {
			syncSection(sec)
		}
	}

	// 1. Discover public numbers from containers of this project.
	expectedRoot := resolveLocalPath(s.projectStackDir(project))
	if ids, err := dockerPSIDs(ctx, s, true); err != nil {
		pubStacksSec.errors = append(pubStacksSec.errors, map[string]any{
			"stage": "container_discovery", "error": clipRunes(redactError(err), 300),
		})
	} else if len(ids) > 0 {
		if rows, err := dockerInspectRows(ctx, s, ids, 30*time.Second); err != nil {
			pubStacksSec.errors = append(pubStacksSec.errors, map[string]any{
				"stage": "container_discovery", "error": clipRunes(redactError(err), 300),
			})
		} else {
			for _, row := range rows {
				name := strings.TrimPrefix(strVal(row["Name"]), "/")
				labels := mapField(mapField(row, "Config"), "Labels")
				configFiles := labelString(labels, "com.docker.compose.project.config_files")
				explicitProject := labelString(labels, "cloudif.project")
				belongs := explicitProject == project
				if !belongs {
					for _, candidate := range strings.Split(configFiles, ",") {
						if pathUnderRoot(strings.TrimSpace(candidate), expectedRoot) {
							belongs = true
							break
						}
					}
				}
				if !belongs {
					continue
				}
				if m := rePubContainer.FindStringSubmatch(name); m != nil {
					publicNumbers[m[1]] = true
				}
			}
		}
	}

	// 2. List stacks: base stack id + publication stacks for these numbers.
	listed := s.komodoCall(ctx, komodo.Read, "ListStacks", map[string]any{"limit": 0})
	relatedStackIDs := map[string]bool{}
	pubStacks := []derivedPubStack{}
	for _, raw := range listItems(listed.Data) {
		item, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		name := strVal(item["name"])
		rid := resourceIDOf(item)
		if name == baseName && rid != "" {
			relatedStackIDs[rid] = true
		}
		if m := rePubStackName.FindStringSubmatch(name); m != nil {
			if len(publicNumbers) == 0 || publicNumbers[m[1]] {
				publicNumbers[m[1]] = true
				pubStacks = append(pubStacks, derivedPubStack{id: rid, name: name})
				if rid != "" {
					relatedStackIDs[rid] = true
				}
			}
		}
	}
	result["public_numbers"] = sortedAnySet(publicNumbers)

	// 3. Terminals are independent resources and are removed before stacks.
	terminalsRes := s.komodoCall(ctx, komodo.Read, "ListTerminals", map[string]any{"limit": 0, "use_names": false})
	for _, raw := range listItems(terminalsRes.Data) {
		item, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		name := strVal(item["name"])
		target := mapField(item, "target")
		params := mapField(target, "params")
		targetType := strVal(target["type"])
		targetStack := ""
		if targetType == "Stack" {
			targetStack = normalizeResourceIDAny(params["stack"])
		}
		container := ""
		if targetType == "Container" {
			container = strVal(params["container"])
		}
		containerMatch := rePubContainer.FindStringSubmatch(container)
		baseEditorMatch := reBaseEditor.FindStringSubmatch(container)
		belongs := strings.HasPrefix(name, terminalPrefix) ||
			(targetStack != "" && relatedStackIDs[targetStack]) ||
			(containerMatch != nil && publicNumbers[containerMatch[1]]) ||
			(baseEditorMatch != nil && publicNumbers[baseEditorMatch[1]])
		if !belongs {
			continue
		}
		terminals.matched = append(terminals.matched, name)
		delParams := map[string]any{"target": target, "terminal": name}
		deleted := s.komodoCall(ctx, komodo.Write, "DeleteTerminal", delParams)
		if deleted.OK {
			terminals.deleted = append(terminals.deleted, name)
		} else {
			terminals.errors = append(terminals.errors, map[string]any{
				"name": name, "response": v131Envelope(deleted, komodo.Write, "DeleteTerminal", delParams),
			})
		}
	}

	// 4. Destroy/delete publication stacks. The tenant stack is excluded.
	for _, st := range pubStacks {
		pubStacksSec.matched = append(pubStacksSec.matched, st.name)
		ref := st.id
		if ref == "" {
			ref = st.name
		}
		destroyParams := map[string]any{"stack": ref}
		destroyed := s.komodoCall(ctx, komodo.Execute, "DestroyStack", destroyParams)
		destroyOK := destroyed.OK
		if destroyOK {
			opid := komodoResultOperationID(destroyed)
			if opid != "" {
				final := s.waitKomodoUpdate(ctx, opid, 180*time.Second)
				destroyOK = isTrueBool(final["success"])
			}
		}
		if destroyOK {
			pubStacksSec.destroyed = append(pubStacksSec.destroyed, st.name)
		} else if !strings.Contains(komodoResponseText(destroyed), "Did not find any Stack matching") {
			pubStacksSec.errors = append(pubStacksSec.errors, map[string]any{
				"name": st.name, "stage": "destroy",
				"response": v131Envelope(destroyed, komodo.Execute, "DestroyStack", destroyParams),
			})
		}
		deleteParams := map[string]any{"id": ref}
		deleted := s.komodoCall(ctx, komodo.Write, "DeleteStack", deleteParams)
		if deleted.OK || strings.Contains(komodoResponseText(deleted), "Did not find any Stack matching") {
			pubStacksSec.deleted = append(pubStacksSec.deleted, st.name)
		} else {
			pubStacksSec.errors = append(pubStacksSec.errors, map[string]any{
				"name": st.name, "stage": "delete",
				"response": v131Envelope(deleted, komodo.Write, "DeleteStack", deleteParams),
			})
		}
	}

	// 5. Komodo Build resources matched by project slug or public number.
	buildsRes := s.komodoCall(ctx, komodo.Read, "ListBuilds", map[string]any{"limit": 0})
	if !buildsRes.OK {
		builds.errors = append(builds.errors, map[string]any{
			"name": "", "error": "list_builds_failed",
			"response": v131Envelope(buildsRes, komodo.Read, "ListBuilds", map[string]any{"limit": 0}),
		})
	}
	for _, raw := range listItems(buildsRes.Data) {
		item, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		name := strVal(item["name"])
		rid := resourceIDOf(item)
		cfg := mapField(item, "config")
		haystack := strings.Join([]string{
			name, strVal(cfg["repo"]), strVal(cfg["image_name"]), marshalAudit(cfg),
		}, " ")
		belongs := strings.Contains(haystack, project)
		if !belongs {
			for number := range publicNumbers {
				if strings.Contains(haystack, "p"+number) || strings.Contains(haystack, "publication-p"+number) {
					belongs = true
					break
				}
			}
		}
		if !belongs {
			continue
		}
		builds.matched = append(builds.matched, name)
		ref := rid
		if ref == "" {
			ref = name
		}
		params := map[string]any{"id": ref}
		deleted := s.komodoCall(ctx, komodo.Write, "DeleteBuild", params)
		if deleted.OK {
			builds.deleted = append(builds.deleted, name)
		} else {
			builds.errors = append(builds.errors, map[string]any{
				"name": name, "response": v131Envelope(deleted, komodo.Write, "DeleteBuild", params),
			})
		}
	}

	// 6. Project-specific images only; shared runtime base images never match.
	imagesRes := s.hostRun(ctx, "docker", []string{"images", "--format", "{{.Repository}}:{{.Tag}}"}, "", 30*time.Second)
	if !imagesRes.OK() {
		images.errors = append(images.errors, map[string]any{
			"error": clipRunes("docker_images_failed: "+imagesRes.DetailHead(300), 300),
		})
	} else {
		matchedImages := map[string]bool{}
		for _, line := range strings.Split(imagesRes.Stdout, "\n") {
			image := strings.TrimSpace(line)
			if image == "" {
				continue
			}
			for number := range publicNumbers {
				if strings.HasPrefix(image, "cloudif/publication-p"+number+"-d") ||
					strings.HasPrefix(image, "cloudif/project-"+number+":") {
					matchedImages[image] = true
				}
			}
		}
		for _, image := range sortedStringSet(matchedImages) {
			images.matched = append(images.matched, image)
			rm := s.hostRun(ctx, "docker", []string{"image", "rm", "-f", image}, "", 120*time.Second)
			if rm.OK() {
				images.deleted = append(images.deleted, image)
			} else {
				images.errors = append(images.errors, map[string]any{
					"image": image, "error": clipRunes(rm.DetailHead(500), 500),
				})
			}
		}
	}

	// 7. Immutable publication snapshots and version stack directories.
	pathSet := map[string]bool{}
	for number := range publicNumbers {
		if strings.TrimSpace(s.publicationsRoot) != "" {
			pathSet[filepath.Join(s.publicationsRoot, "p"+number)] = true
		}
		if strings.TrimSpace(s.publicationSecretsRoot) != "" {
			pathSet[filepath.Join(s.publicationSecretsRoot, "p"+number)] = true
		}
		if strings.TrimSpace(s.stackRoot) != "" {
			matches, _ := filepath.Glob(filepath.Join(s.stackRoot, "cloudif-p"+number+"-d*"))
			for _, match := range matches {
				pathSet[match] = true
			}
		}
	}
	for _, p := range sortedStringSet(pathSet) {
		info, err := os.Lstat(p)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			paths.errors = append(paths.errors, map[string]any{"path": p, "error": clipRunes(redactError(err), 300)})
			continue
		}
		paths.matched = append(paths.matched, p)
		if info.IsDir() {
			err = os.RemoveAll(p)
		} else {
			err = os.Remove(p)
		}
		if err == nil {
			paths.deleted = append(paths.deleted, p)
		} else {
			paths.errors = append(paths.errors, map[string]any{"path": p, "error": clipRunes(redactError(err), 300)})
		}
	}

	// 8. Verify absence of publication stacks and terminals.
	remainingStacks := []any{}
	afterStacks := s.komodoCall(ctx, komodo.Read, "ListStacks", map[string]any{"limit": 0})
	if !afterStacks.OK {
		pubStacksSec.errors = append(pubStacksSec.errors, map[string]any{
			"stage": "verify_stacks", "error": "list_stacks_failed",
			"response": v131Envelope(afterStacks, komodo.Read, "ListStacks", map[string]any{"limit": 0}),
		})
	}
	for _, raw := range listItems(afterStacks.Data) {
		item, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		name := strVal(item["name"])
		if m := rePubStackName.FindStringSubmatch(name); m != nil {
			if len(publicNumbers) == 0 || publicNumbers[m[1]] {
				remainingStacks = append(remainingStacks, name)
			}
		}
	}
	remainingTerminals := []any{}
	afterTerms := s.komodoCall(ctx, komodo.Read, "ListTerminals", map[string]any{"limit": 0, "use_names": false})
	if !afterTerms.OK {
		terminals.errors = append(terminals.errors, map[string]any{
			"name": "", "stage": "verify_terminals", "error": "list_terminals_failed",
			"response": v131Envelope(afterTerms, komodo.Read, "ListTerminals", map[string]any{"limit": 0, "use_names": false}),
		})
	}
	for _, raw := range listItems(afterTerms.Data) {
		item, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		name := strVal(item["name"])
		target := mapField(item, "target")
		params := mapField(target, "params")
		container := strVal(params["container"])
		if strings.HasPrefix(name, terminalPrefix) {
			remainingTerminals = append(remainingTerminals, name)
			continue
		}
		if m := reBaseEditor.FindStringSubmatch(container); m != nil && publicNumbers[m[1]] {
			remainingTerminals = append(remainingTerminals, name)
		}
	}
	result["remaining"] = map[string]any{
		"publication_stacks": remainingStacks,
		"terminals":          remainingTerminals,
	}

	ok := len(remainingStacks) == 0 && len(remainingTerminals) == 0
	for _, sec := range []*section{terminals, pubStacksSec, builds, images, paths} {
		if len(sec.errors) > 0 {
			ok = false
		}
	}

	// 9. Legacy DB rows -> Store 0003 (project_base_state + revisions) by
	// explicit project key. The legacy SQLite file is never touched.
	baseCleanup := map[string]any{"ok": true, "backend": s.storeMode()}
	if !ok {
		baseCleanup["skipped"] = true
		baseCleanup["reason"] = "earlier_cleanup_errors"
	}
	if ok {
		if s.store == nil {
			ok = false
			baseCleanup["ok"] = false
			baseCleanup["error"] = "state_unavailable"
			paths.errors = append(paths.errors, map[string]any{
				"path": "komodo-db:project-base-state", "error": "state_unavailable",
			})
		} else if err := s.store.DeleteProjectBase(ctx, project); err != nil {
			ok = false
			baseCleanup["ok"] = false
			baseCleanup["error"] = state.Classify(err)
			paths.errors = append(paths.errors, map[string]any{
				"path": "komodo-db:project-base-state", "error": state.Classify(err),
			})
		}
	}
	result["project_base_cleanup"] = baseCleanup
	result["ok"] = ok
	syncAll()
	return result
}
