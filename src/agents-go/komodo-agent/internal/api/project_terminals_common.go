package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"cloudiff.local/agents/komodo-agent/internal/authz"
	"cloudiff.local/agents/komodo-agent/internal/dockerops"
	"cloudiff.local/agents/komodo-agent/internal/komodo"
	"cloudiff.local/agents/komodo-agent/internal/state"
)

// Shared helpers for the R3 terminal/membership routes ported from the
// effective Python handlers:
//
//	POST /komodo/project/preview/terminal       cloudif_preview_terminal (6269)
//	POST /komodo/project/preview/snapshot       cloudif_preview_snapshot (4281)
//	POST /komodo/project/stage/terminal         cloudif_stage_terminal (6543)
//	POST /komodo/project/terminal/ensure        cloudif_project_terminal_ensure (3979)
//	POST /komodo/project/membership/reconcile   cloudif_project_membership_reconcile (6622)
//
// Docker writes (commit/image inspect) go through internal/dockerops; ACL sync
// goes through the injected authz.AuthzSyncer; Komodo ListTerminals /
// CreateTerminal / DeleteTerminal go through the Komodo client.

var (
	reHex40   = regexp.MustCompile(`^[a-f0-9]{40}$`)
	reTermSan = regexp.MustCompile(`[^a-zA-Z0-9_.-]+`)
	reSlugRun = regexp.MustCompile(`[^a-z0-9._-]+`)
)

// legacySafeSlug mirrors Python safe_slug exactly (collapse invalid runs, trim,
// truncate to 80). Used for terminal names and actor keys where the legacy
// naming is part of the observable contract.
func legacySafeSlug(s string) string {
	s = strings.TrimSpace(strings.ToLower(s))
	s = reSlugRun.ReplaceAllString(s, "-")
	s = strings.Trim(s, ".-_")
	if len(s) > 80 {
		s = s[:80]
	}
	if s == "" {
		return "unknown"
	}
	return s
}

func atoiOrZero(s string) int {
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil {
		return 0
	}
	return n
}

func regexpMustCompile(pattern string) *regexp.Regexp {
	return regexp.MustCompile(pattern)
}

// pyIntOrZeroOK reproduces `try: int(payload.get(key) or 0) except: 400`.
func pyIntOrZeroOK(v any) (int, bool) {
	if !pyTruthy(v) {
		return 0, true
	}
	return pyIntStrict(v)
}

// previewStateRow reads project_preview_state. A missing row is (zero, false,
// nil); a backend that cannot serve the table returns the error so the handler
// answers 503 instead of pretending the preview is not configured.
func (s *Server) previewStateRow(ctx context.Context, project string) (state.ProjectPreviewState, bool, error) {
	if s.store == nil {
		return state.ProjectPreviewState{}, false, state.ErrUnsupported
	}
	row, err := s.store.GetProjectPreviewState(ctx, project)
	if errors.Is(err, state.ErrNotFound) {
		return state.ProjectPreviewState{}, false, nil
	}
	if err != nil {
		return state.ProjectPreviewState{}, false, err
	}
	return row, true, nil
}

// stackTargetFor ports _cloudif_v144_stack_target: prefer the `web` service,
// otherwise the first service item; a stack without services has no target.
func (s *Server) stackTargetFor(ctx context.Context, stackID string) map[string]any {
	stackID = normalizeResourceID(stackID)
	if stackID == "" {
		return nil
	}
	listed := s.komodoCall(ctx, komodo.Read, "ListStackServices", map[string]any{"stack": stackID})
	services := decodeList(listed.Data)
	var chosen map[string]any
	for _, raw := range services {
		item, _ := raw.(map[string]any)
		if item != nil && strVal(item["service"]) == "web" {
			chosen = item
			break
		}
	}
	if chosen == nil {
		for _, raw := range services {
			if item, ok := raw.(map[string]any); ok && item != nil {
				chosen = item
				break
			}
		}
	}
	if chosen == nil {
		return nil
	}
	service := strVal(chosen["service"])
	if service == "" {
		service = "web"
	}
	return map[string]any{
		"type":   "Stack",
		"params": map[string]any{"stack": stackID, "service": service},
	}
}

// serverIDForProject ports _cloudif_v143_server_id. A missing/unreadable
// integration never fails the probe: it falls back to ListServers (Local
// preferred, otherwise the first server).
func (s *Server) serverIDForProject(ctx context.Context, project string) string {
	project = state.NormalizeProject(project)
	if integration, fail := s.integrationFor(ctx, project); fail == nil {
		if id := normalizeResourceID(integration.ServerID); id != "" {
			return id
		}
	}
	servers := s.komodoCall(ctx, komodo.Read, "ListServers", map[string]any{})
	items := decodeList(servers.Data)
	var preferred map[string]any
	for _, raw := range items {
		item, _ := raw.(map[string]any)
		if item != nil && strVal(item["name"]) == "Local" {
			preferred = item
			break
		}
	}
	if preferred == nil {
		for _, raw := range items {
			if item, ok := raw.(map[string]any); ok && item != nil {
				preferred = item
				break
			}
		}
	}
	return oidFromMap(preferred)
}

// ensureContainerTerminal ports _cloudif_ensure_container_terminal.
func (s *Server) ensureContainerTerminal(ctx context.Context, serverID, container string) map[string]any {
	sanitized := reTermSan.ReplaceAllString(container, "-")
	terminal := "sh-" + clipTailRunes(sanitized, 48)
	target := map[string]any{
		"type":   "Container",
		"params": map[string]any{"server": serverID, "container": container},
	}
	listed := s.komodoCall(ctx, komodo.Read, "ListTerminals", map[string]any{"target": target})
	for _, raw := range decodeList(listed.Data) {
		item, _ := raw.(map[string]any)
		if item != nil && strVal(item["name"]) == terminal {
			return map[string]any{"ok": true, "created": false, "terminal": terminal, "target": target}
		}
	}
	created := s.komodoCall(ctx, komodo.Write, "CreateTerminal", map[string]any{
		"target": target, "name": terminal, "command": "sh", "mode": "exec",
	})
	return map[string]any{
		"ok": created.OK, "created": created.OK, "terminal": terminal, "target": target, "result": created,
	}
}

// ensureTerminalOnTarget looks up a named terminal on a Komodo target and
// creates it with `sh` when missing. created reports whether a create call was
// issued; result carries the CreateTerminal envelope for failure responses.
func (s *Server) ensureTerminalOnTarget(ctx context.Context, target map[string]any, terminal string) (created bool, result komodo.Result, ok bool) {
	listed := s.komodoCall(ctx, komodo.Read, "ListTerminals", map[string]any{"target": target})
	for _, raw := range decodeList(listed.Data) {
		item, _ := raw.(map[string]any)
		if item != nil && strVal(item["name"]) == terminal {
			return false, komodo.Result{}, true
		}
	}
	res := s.komodoCall(ctx, komodo.Write, "CreateTerminal", map[string]any{
		"target": target, "name": terminal, "command": "sh", "mode": "exec",
	})
	return true, res, res.OK
}

// dockerInspectObjectRaw runs `docker inspect <name>` and distinguishes a
// failed inspect (missing container) from an unparsable payload, because the
// legacy terminal handlers answer different 409 codes for each.
func (s *Server) dockerInspectObjectRaw(ctx context.Context, name string, timeout time.Duration) (row map[string]any, inspected bool, parsed bool) {
	if strings.TrimSpace(name) == "" {
		return nil, false, false
	}
	res := s.hostRun(ctx, "docker", []string{"inspect", name}, "", timeout)
	if !res.OK() {
		return nil, false, false
	}
	var rows []map[string]any
	if err := json.Unmarshal([]byte(res.Stdout), &rows); err != nil || len(rows) == 0 {
		return nil, true, false
	}
	return rows[0], true, true
}

// dockerInspectExists reports whether `docker inspect <name>` exits 0.
func (s *Server) dockerInspectExists(ctx context.Context, name string, timeout time.Duration) bool {
	if strings.TrimSpace(name) == "" {
		return false
	}
	return s.hostRun(ctx, "docker", []string{"inspect", name}, "", timeout).OK()
}

// gitRevParse returns `git -C workspace rev-parse <ref>` stdout (trimmed) or
// "" when the command fails, matching the legacy helper that only reads stdout.
func (s *Server) gitRevParse(ctx context.Context, workspace, ref string, timeout time.Duration) string {
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	res := s.hostRun(ctx, "git", []string{"-C", workspace, "rev-parse", ref}, "", timeout)
	if !res.OK() {
		return ""
	}
	return strings.TrimSpace(res.Stdout)
}

// previewGitSync ports _cloudif_preview_git_sync. Every git command is a fixed
// argv through hostcmd; no shell is involved.
// reconcileUnifiedStackMetadata ports _cloudif_reconcile_unified_stack_metadata
// (3939). It only updates Komodo metadata for a project whose unified compose
// file exists; otherwise it is a no-op `not_unified`.
func (s *Server) reconcileUnifiedStackMetadata(ctx context.Context, project, stackID string) map[string]any {
	project = state.NormalizeProject(project)
	stackID = normalizeResourceID(stackID)
	compose := filepath.Join(s.projectStackDir(project), ".cloudif", "docker-compose.yml")
	fi, err := os.Stat(compose)
	if project == "" || stackID == "" || err != nil || !fi.Mode().IsRegular() {
		return map[string]any{"ok": true, "changed": false, "reason": "not_unified"}
	}
	publicNumber, deployNumber := "", ""
	if ids, err := dockerPSIDs(ctx, s, true); err == nil && len(ids) > 0 {
		if rows, err := dockerInspectRows(ctx, s, ids, 30*time.Second); err == nil {
			expected := resolveLocalPath(compose)
			for _, row := range rows {
				labels := mapField(mapField(row, "Config"), "Labels")
				matches := false
				for _, file := range strings.Split(strVal(labels["com.docker.compose.project.config_files"]), ",") {
					if strings.TrimSpace(file) == expected {
						matches = true
						break
					}
				}
				if !matches {
					continue
				}
				name := strings.TrimPrefix(strVal(row["Name"]), "/")
				if m := reWebContainer.FindStringSubmatch(name); m != nil {
					publicNumber, deployNumber = m[1], m[2]
					break
				}
			}
		}
	}
	environment := ""
	if publicNumber != "" && deployNumber != "" {
		environment = "CLOUDIF_PUBLIC_NUMBER=" + publicNumber + "\nCLOUDIF_DEPLOY_NUMBER=" + deployNumber
	}
	config := map[string]any{
		"project_name":  "cloudif",
		"file_paths":    []any{".cloudif/docker-compose.yml"},
		"run_directory": ".",
	}
	if environment != "" {
		config["environment"] = environment
	}
	update := s.komodoCall(ctx, komodo.Write, "UpdateStack", map[string]any{"id": stackID, "config": config})
	if !update.OK {
		return map[string]any{"ok": false, "error": "stack_metadata_update_failed", "update": update}
	}
	refresh := s.komodoCall(ctx, komodo.Write, "RefreshStackCache", map[string]any{"stack": stackID})
	if !refresh.OK {
		return map[string]any{"ok": false, "error": "stack_cache_refresh_failed", "refresh": refresh}
	}
	deadline := time.Now().Add(30 * time.Second)
	services := []any{}
	for time.Now().Before(deadline) {
		listed := s.komodoCall(ctx, komodo.Read, "ListStackServices", map[string]any{"stack": stackID})
		services = decodeList(listed.Data)
		if len(services) > 0 {
			break
		}
		delay := s.metadataPollDelay
		if delay <= 0 {
			delay = 2 * time.Second
		}
		select {
		case <-ctx.Done():
			// Leave services empty so the caller sees the timeout state.
			services = []any{}
			goto done
		case <-time.After(delay):
		}
	}
done:
	names := make([]string, 0, len(services))
	for _, raw := range services {
		item, _ := raw.(map[string]any)
		if item == nil {
			continue
		}
		name := strVal(item["service"])
		if name == "" {
			name = strVal(item["service_name"])
		}
		names = append(names, name)
	}
	errCode := ""
	if len(services) == 0 {
		errCode = "stack_services_not_discovered"
	}
	return map[string]any{
		"ok": len(services) > 0, "changed": true, "public_number": publicNumber,
		"deploy_number": deployNumber, "services": names, "error": errCode,
	}
}

// projectActivePublicationStack ports the effective
// _cloudif_active_publication_stack (5595): it resolves the active deploy from
// the integration binding and publication_runtimes, falling back to ListStacks.
func (s *Server) projectActivePublicationStack(ctx context.Context, project, fallbackStackID string) map[string]any {
	project = state.NormalizeProject(project)
	fallbackStackID = normalizeResourceID(fallbackStackID)
	integration, fail := s.integrationFor(ctx, project)
	if fail != nil {
		return map[string]any{"ok": false, "stack_id": fallbackStackID, "reason": "state_unavailable"}
	}
	number, deploy := integration.PublicNumber, integration.ActiveDeploy
	if number == 0 || deploy == 0 {
		return map[string]any{"ok": false, "stack_id": fallbackStackID, "reason": "active_version_not_bound"}
	}
	name := fmt.Sprintf("cloudif-p%d-d%d", number, deploy)
	if s.store != nil {
		if rows, err := s.store.ListPublicationRuntimes(ctx, project); err == nil {
			for _, row := range rows {
				if row.DeployNumber != deploy {
					continue
				}
				stackID := normalizeResourceID(row.StackID)
				stackName := row.StackName
				if stackName == "" {
					stackName = name
				}
				container := row.Container
				if container == "" {
					container = name + "-web"
				}
				ok := row.StackID != ""
				if stackID == "" {
					stackID = fallbackStackID
				}
				return map[string]any{
					"ok": ok, "stack_id": stackID, "stack_name": stackName, "container": container,
					"public_number": number, "deploy_number": deploy,
				}
			}
		}
	}
	listed := s.komodoCall(ctx, komodo.Read, "ListStacks", map[string]any{})
	sid := ""
	for _, raw := range decodeList(listed.Data) {
		item, _ := raw.(map[string]any)
		if item != nil && strVal(item["name"]) == name {
			sid = oidFromMap(item)
			break
		}
	}
	return map[string]any{
		"ok": sid != "", "stack_id": firstNonEmpty(sid, fallbackStackID), "stack_name": name,
		"container": name + "-web", "public_number": number, "deploy_number": deploy,
	}
}

// runAuthzSync invokes the injected AuthzSyncer (or the host helper) and maps
// the outcome to the legacy _cloudif_sync_project_authz result object. A
// rejected/partial helper answer keeps its own {"ok":false,...} object; launch,
// timeout or malformed-output failures use the legacy synthesized envelope.
func (s *Server) runAuthzSync(ctx context.Context, req authz.Request) map[string]any {
	result, err := s.authzFor().Sync(ctx, req)
	if err == nil {
		if result == nil {
			return map[string]any{"ok": true}
		}
		return map[string]any(result)
	}
	if ae, ok := err.(*authz.Error); ok {
		if resp := ae.Response(); resp != nil {
			return map[string]any(resp)
		}
		return map[string]any{"ok": false, "error": ae.Code, "detail": ae.Detail}
	}
	return map[string]any{"ok": false, "error": authz.CodeSyncFailed, "detail": redactError(err)}
}

// syncProjectAuthzViaSyncer runs the injected AuthzSyncer with the legacy
// _cloudif_sync_project_authz arguments and returns the legacy-shaped map.
func (s *Server) syncProjectAuthzViaSyncer(ctx context.Context, project, owner string, acl []any, stackID, repoID string, stackIDs []string, serverID string) map[string]any {
	entries := make([]authz.ACLEntry, 0, len(acl))
	for _, raw := range acl {
		item, _ := raw.(map[string]any)
		if item == nil {
			continue
		}
		entries = append(entries, authz.ACLEntry{Type: strVal(item["type"]), Subject: strVal(item["subject"])})
	}
	if stackIDs == nil {
		stackIDs = []string{}
		if stackID != "" {
			stackIDs = append(stackIDs, stackID)
		}
	}
	return s.runAuthzSync(ctx, authz.Request{
		Project: project, Owner: owner, ACL: entries,
		StackID: stackID, StackIDs: stackIDs, RepoID: repoID, ServerID: serverID,
	})
}

// dockerOpsCommit commits a container using the injected/derived DockerOps.
func (s *Server) dockerOpsCommit(ctx context.Context, spec dockerops.CommitSpec) (string, error) {
	ops := s.dockerOpsFor()
	if ops == nil {
		return "", errors.New("docker_ops_unavailable")
	}
	return ops.Commit(ctx, spec)
}
