package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"cloudiff.local/agents/komodo-agent/internal/komodo"
	"cloudiff.local/agents/komodo-agent/internal/state"
)

// This file ports the read-only Komodo routes whose only host effects are
// bounded docker probes and state-table reads:
//
//	POST /komodo/project/runtime-info        cloudif_project_runtime_info (3805)
//	POST /komodo/project/base/status         _cloudif_project_base_status (5398)
//	POST /komodo/project/preview/status      cloudif_preview_request status (6169)
//	POST /komodo/publication/release/status  cloudif_publication_release_status (4389)
//
// Validation order, status codes and envelopes follow the effective Python
// definitions (the last definition wins at import time).

var reLegacyBackendName = regexp.MustCompile(`^cloudif-p([0-9]+)-d[1-9][0-9]*-(?:app|web)$`)

// handleProjectRuntimeInfo ports cloudif_project_runtime_info (3805).
func (s *Server) handleProjectRuntimeInfo(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	payload, ok := s.readPublicationPayload(w, r)
	if !ok {
		return
	}
	project := state.NormalizeProject(strVal(payload["project"]))
	kind := strings.ToLower(strings.TrimSpace(strVal(payload["kind"])))
	environment := strings.ToLower(strings.TrimSpace(strVal(payload["environment"])))
	stageCode := strVal(payload["stage_code"])
	publicNumber := pyIntOrZero(payload["public_number"])
	stackID := normalizeResourceID(strVal(payload["stack_id"]))
	deploymentID := strings.TrimSpace(strVal(payload["deployment_id"]))
	legacyBackendContainer := strings.TrimSpace(strVal(payload["legacy_backend_container"]))
	service := pyOrDefault(payload, "service", "web")
	if project == "" || (kind != "php" && kind != "node") {
		writeJSON(w, http.StatusBadRequest, errorEnvelope("invalid_request", nil))
		return
	}
	if deploymentID != "" && !reDeploymentID.MatchString(deploymentID) {
		writeJSON(w, http.StatusBadRequest, errorEnvelope("invalid_deployment_id", nil))
		return
	}
	if stackID != "" && deploymentID != "" {
		writeJSON(w, http.StatusBadRequest, errorEnvelope("ambiguous_runtime_identity", nil))
		return
	}
	requested := []string{}
	if explicit, ok := payload["container_candidates"].([]any); ok {
		for i, raw := range explicit {
			if i >= 32 {
				break
			}
			value := strings.TrimSpace(strVal(raw))
			if value != "" && reDockerName.MatchString(value) && !containsString(requested, value) {
				requested = append(requested, value)
			}
		}
	}
	candidates := []string{}
	candidateServices := map[string]string{}
	audit := map[string]any{}
	active := map[string]any{}

	switch {
	case stackID != "":
		listed := s.komodoCall(ctx, komodo.Read, "ListStackServices", map[string]any{"stack": stackID})
		type stackRow struct{ container, service string }
		rows := []stackRow{}
		for _, raw := range decodeList(listed.Data) {
			item, _ := raw.(map[string]any)
			if item == nil {
				continue
			}
			containerObj := mapField(item, "container")
			if containerObj == nil {
				continue
			}
			name := strings.TrimSpace(strVal(containerObj["name"]))
			stateName := strings.ToLower(strVal(containerObj["state"]))
			svc := strings.TrimSpace(strVal(item["service"]))
			if name != "" && stateName == "running" && reDockerName.MatchString(name) {
				rows = append(rows, stackRow{name, svc})
			}
		}
		allowed := map[string]bool{}
		for _, row := range rows {
			allowed[row.container] = true
		}
		if len(requested) > 0 {
			for _, name := range requested {
				if allowed[name] {
					candidates = append(candidates, name)
				}
			}
		} else {
			sort.SliceStable(rows, func(i, j int) bool {
				di, dj := 0, 0
				if dbLikeService(rows[i].service) {
					di = 1
				}
				if dbLikeService(rows[j].service) {
					dj = 1
				}
				if di != dj {
					return di < dj
				}
				if rows[i].service != rows[j].service {
					return rows[i].service < rows[j].service
				}
				return rows[i].container < rows[j].container
			})
			for _, row := range rows {
				candidates = append(candidates, row.container)
			}
		}
		for _, row := range rows {
			candidateServices[row.container] = row.service
		}
		if len(requested) > 0 && len(candidates) == 0 {
			writeJSON(w, http.StatusConflict, map[string]any{
				"ok": false, "error": "stage_container_not_in_stack",
				"stageCode": stageCode, "environment": environment,
			})
			return
		}
	case deploymentID != "":
		if len(requested) > 0 {
			candidates = append(candidates, requested...)
		} else {
			res := s.hostRun(ctx, "docker", []string{"ps", "-a", "--filter", "label=org.cloudiff.deployment=" + deploymentID, "--format", "{{.Names}}"}, "", 15*time.Second)
			if res.OK() {
				for _, line := range strings.Split(res.Stdout, "\n") {
					line = strings.TrimSpace(line)
					if line != "" {
						candidates = append(candidates, line)
					}
				}
			}
		}
	case len(requested) > 0:
		candidates = append(candidates, requested...)
	default:
		integration, fail := s.integrationFor(ctx, project)
		baseStackID := ""
		if fail == nil {
			baseStackID = normalizeResourceID(integration.StackID)
		}
		active = s.activePublicationStack(ctx, project, baseStackID)
		resolved := baseStackID
		if pyTruthy(active["ok"]) {
			resolved = normalizeResourceID(strVal(active["stack_id"]))
		}
		audit, _ = s.projectAuditData(ctx, map[string]any{
			"project": project, "stack_id": resolved, "service": service,
			"terminal": "cloudif-" + project, "shell": "sh",
		})
		for _, value := range []string{strVal(active["container"]), strVal(audit["container_name"])} {
			value = strings.TrimSpace(value)
			if value != "" && !containsString(candidates, value) && reDockerName.MatchString(value) {
				candidates = append(candidates, value)
			}
		}
	}

	running := []string{}
	for _, candidate := range candidates {
		item, ok := s.dockerInspectJSON(ctx, candidate, 12*time.Second)
		if !ok {
			continue
		}
		stateObj := mapField(item, "State")
		labels := mapField(mapField(item, "Config"), "Labels")
		switch {
		case deploymentID != "":
			if strVal(labels["org.cloudiff.deployment"]) != deploymentID || strVal(labels["org.cloudiff.project"]) != project {
				continue
			}
			candidateServices[candidate] = strVal(labels["org.cloudiff.service"])
		case environment == "preview" && stackID == "" && publicNumber > 0:
			generation := 0
			if m := reWGeneration.FindStringSubmatch(strings.ToUpper(strings.TrimSpace(stageCode))); m != nil {
				generation, _ = strconv.Atoi(m[1])
			}
			exact := map[string]bool{}
			if generation > 0 {
				exact[fmt.Sprintf("cloudif-p%d-w%d-preview-app", publicNumber, generation)] = true
				exact[fmt.Sprintf("cloudif-p%d-w%d-preview-web", publicNumber, generation)] = true
			}
			exact[fmt.Sprintf("cloudif-p%d-preview-web", publicNumber)] = true
			labelOK := strVal(labels["org.cloudiff.project"]) == project &&
				(strVal(labels["org.cloudiff.stage"]) == "preview" || strVal(labels["org.cloudiff.stage"]) == "restored-candidate")
			if !exact[candidate] && !labelOK {
				continue
			}
			switch {
			case strings.HasSuffix(candidate, "-preview-app"):
				candidateServices[candidate] = "app"
			case strings.HasSuffix(candidate, "-preview-web") || strings.HasSuffix(candidate, "-preview-web-1"):
				candidateServices[candidate] = "web"
			}
		case environment == "production" && stackID == "" && deploymentID == "" && publicNumber > 0:
			publication := 0
			if m := rePGeneration.FindStringSubmatch(strings.ToUpper(strings.TrimSpace(stageCode))); m != nil {
				publication, _ = strconv.Atoi(m[1])
			}
			expected := ""
			if publication > 0 {
				expected = fmt.Sprintf("cloudif-p%d-p%d-publication-web", publicNumber, publication)
			}
			isBridge := expected != "" && candidate == expected
			isBackend := false
			if legacyBackendContainer != "" && candidate == legacyBackendContainer {
				if m := reLegacyBackendName.FindStringSubmatch(candidate); m != nil && m[1] == strconv.Itoa(publicNumber) {
					isBackend = true
				}
			}
			if !isBridge && !isBackend {
				continue
			}
			if isBackend {
				if strVal(labels["cloudiff.project"]) != project || !reStageDNumber.MatchString(strVal(labels["cloudiff.stage"])) {
					continue
				}
				if strings.HasSuffix(candidate, "-app") {
					candidateServices[candidate] = "app"
				} else {
					candidateServices[candidate] = "web"
				}
			} else {
				candidateServices[candidate] = "web"
			}
		}
		if pyTruthy(stateObj["Running"]) {
			running = append(running, candidate)
		}
	}
	if len(running) == 0 {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
			"ok": false, "error": "stage_containers_not_running",
			"stageCode": stageCode, "environment": environment, "candidates": candidates,
		})
		return
	}

	services := func() map[string]any {
		out := map[string]any{}
		for _, name := range running {
			out[name] = candidateServices[name]
		}
		return out
	}()

	binary := "node"
	if kind == "php" {
		binary = "php"
	}
	container := ""
	for _, candidate := range running {
		probe := s.hostRun(ctx, "docker", []string{"exec", candidate, "sh", "-lc", "command -v " + binary + " >/dev/null 2>&1"}, "", 12*time.Second)
		if probe.OK() {
			container = candidate
			break
		}
	}
	if container == "" {
		label := "Node.js"
		if kind == "php" {
			label = "PHP"
		}
		lines := [][2]string{{label + " não está instalado nos serviços deste estágio.", ""}}
		const versionsScript = "for x in php node npm python python3; do if command -v $x >/dev/null 2>&1; then printf '%s=' $x; $x --version 2>&1 | head -n1; else printf '%s=ausente\\n' $x; fi; done"
		for _, candidate := range running {
			probe := s.hostRun(ctx, "docker", []string{"exec", candidate, "sh", "-lc", versionsScript}, "", 20*time.Second)
			lines = append(lines, [2]string{"--- " + candidate + " ---", strings.TrimSpace(probe.Stdout)})
		}
		parts := make([]string, 0, len(lines))
		for _, pair := range lines {
			if pair[1] != "" {
				parts = append(parts, pair[0]+"\n"+pair[1])
			} else {
				parts = append(parts, pair[0])
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok": true, "available": false, "project": project, "kind": kind,
			"environment": environment, "stageCode": stageCode, "container": "",
			"containers": running, "services": services, "deploymentId": deploymentID,
			"stackId": stackID, "output": clipRunes(strings.Join(parts, "\n"), 120000), "returncode": 0,
		})
		return
	}

	const phpScript = `php -v
printf '\n---INI---\n'; php --ini
printf '\n---CONFIG---\n'; php -r '$k=["memory_limit","upload_max_filesize","post_max_size","max_execution_time","date.timezone"]; foreach($k as $x){echo $x,"=",ini_get($x),PHP_EOL;}'
printf '\n---MODULES---\n'; php -m
`
	const nodeScript = `node -e 'console.log(process.version); console.log("---VERSIONS---"); console.log(JSON.stringify(process.versions,null,2)); console.log("---PLATFORM---"); console.log(process.platform+" "+process.arch)'
printf '\n---NPM---\n'; (npm --version 2>/dev/null || true)
printf '\n---PACKAGE---\n'
for p in /app/package.json /usr/src/app/package.json /var/www/html/api/package.json /var/www/html/package.json; do if [ -f "$p" ]; then echo "$p"; cat "$p"; exit 0; fi; done
echo 'package.json não encontrado neste container'
`
	script := nodeScript
	if kind == "php" {
		script = phpScript
	}
	res := s.hostRun(ctx, "docker", []string{"exec", container, "sh", "-lc", script}, "", 30*time.Second)
	if res.ExitCode < 0 {
		detail := redactError(res.Err)
		if detail == "" {
			detail = strings.TrimSpace(res.Text())
		}
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"ok": false, "error": "runtime_info_failed", "detail": clipRunes(detail, 300),
		})
		return
	}
	body := map[string]any{
		"ok": res.OK(), "available": true, "project": project, "kind": kind,
		"environment": environment, "stageCode": stageCode, "container": container,
		"service": candidateServices[container], "containers": running, "services": services,
		"deploymentId": deploymentID, "stackId": stackID,
		"output": clipRunes(res.Stdout, 120000), "stderr": clipRunes(res.Stderr, 4000),
		"returncode": res.ExitCode,
	}
	status := http.StatusOK
	if !res.OK() {
		status = http.StatusUnprocessableEntity
	}
	writeJSON(w, status, body)
}

// handleProjectBaseStatus ports the `status` operation of
// _cloudif_project_base_request (5474) / _cloudif_project_base_status (5398).
func (s *Server) handleProjectBaseStatus(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	payload, ok := s.readPublicationPayload(w, r)
	if !ok {
		return
	}
	allowed := map[string]bool{"project": true, "project_slug": true, "public_number": true, "actor": true}
	for key := range payload {
		if !allowed[key] {
			writeJSON(w, http.StatusBadRequest, errorEnvelope("invalid_request", nil))
			return
		}
	}
	rawProject := strVal(payload["project"])
	if strings.TrimSpace(rawProject) == "" {
		rawProject = strVal(payload["project_slug"])
	}
	project := state.NormalizeProject(rawProject)
	publicNumber := pyIntOrZero(payload["public_number"])
	result := s.projectBaseStatusData(ctx, project, publicNumber)
	if code, _ := result["error"].(string); code == "state_unavailable" {
		writeJSON(w, http.StatusServiceUnavailable, result)
		return
	}
	status := http.StatusOK
	if okValue, _ := result["ok"].(bool); !okValue {
		status = http.StatusUnprocessableEntity
	}
	writeJSON(w, status, result)
}

func (s *Server) projectBaseStatusData(ctx context.Context, project string, publicNumber int) map[string]any {
	if project == "" || publicNumber < 1 {
		return map[string]any{"ok": false, "error": "invalid_project_base_request"}
	}
	var row state.ProjectBaseState
	if reader, ok := s.store.(state.BaseStateReader); ok {
		value, err := reader.GetProjectBaseState(ctx, project)
		switch {
		case err == nil:
			row = value
		case errors.Is(err, state.ErrNotFound):
			// Legacy row absence yields zero-valued base fields.
		default:
			return stateErrorResult(s, err)
		}
	}
	workspace := fmt.Sprintf("cloudif-p%d-base-editor", publicNumber)
	statusName := "missing"
	sourceImage := ""
	present := false
	if out, ok := s.dockerInspectFormat(ctx, workspace, "{{.State.Status}}|{{.Config.Image}}", 15*time.Second); ok {
		present = true
		parts := strings.SplitN(out, "|", 2)
		statusName = parts[0]
		if len(parts) > 1 {
			sourceImage = parts[1]
		}
	}
	return map[string]any{
		"ok": true, "project": project, "public_number": publicNumber,
		"workspace_container": workspace, "workspace_status": statusName,
		"workspace_present": present, "workspace_image": sourceImage,
		"base_revision": row.CurrentRevision, "base_image": row.CurrentImage,
		"base_image_id": row.CurrentImageID, "runtime_template": row.RuntimeTemplate,
		"php_version": row.PHPVersion, "updated_at": row.UpdatedAt,
		"secretValuesIncluded": false, "environmentValuesIncluded": false,
	}
}

// handleProjectPreviewStatus ports the effective `status` operation of
// cloudif_preview_request (6169, CloudIFF v144).
func (s *Server) handleProjectPreviewStatus(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	payload, ok := s.readPublicationPayload(w, r)
	if !ok {
		return
	}
	project := state.NormalizeProject(strVal(payload["project"]))
	num, okNum := pyIntStrict(payload["public_number"])
	if pyTruthy(payload["environment_revision"]) {
		if _, okEnv := pyIntStrict(payload["environment_revision"]); !okEnv {
			okNum = false
		}
	}
	if !okNum || project == "" || num < 1 {
		writeJSON(w, http.StatusBadRequest, errorEnvelope("invalid_preview_request", nil))
		return
	}
	reader, supported := s.store.(state.PreviewStateReader)
	if !supported {
		s.stateUnavailable(w, nil, "state backend cannot serve project_preview_state")
		return
	}
	row, err := reader.GetProjectPreviewState(ctx, project)
	if errors.Is(err, state.ErrNotFound) {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok": true, "project": project, "configured": false, "secretValuesIncluded": false,
		})
		return
	}
	if err != nil {
		s.stateUnavailable(w, err, "")
		return
	}
	pubNumber := row.PublicNumber
	if pubNumber == 0 {
		pubNumber = num
	}
	container := strings.TrimSpace(row.Container)
	if _, present := s.dockerInspectJSON(ctx, container, 15*time.Second); container == "" || !present {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok": true, "project": project, "configured": false,
			"public_number": pubNumber, "generation": 1, "stageCode": "W1",
			"staleState": true, "secretValuesIncluded": false,
		})
		return
	}
	health := s.waitHealth(ctx, container, 1)
	gitStatus := row.GitSyncStatus
	if gitStatus == "" {
		gitStatus = "unknown"
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "project": project, "configured": true,
		"branch":        s.previewCurrentBranch(ctx, row.WorkspacePath),
		"public_number": pubNumber, "generation": 1, "stageCode": "W1",
		"container": container, "stack_id": row.StackID, "stack_name": row.StackName,
		"healthy": pyTruthy(health["ok"]), "continuous": true,
		"git": map[string]any{
			"ok":              gitStatus != "missing",
			"remoteAvailable": gitStatus != "degraded" && gitStatus != "missing",
			"status":          gitStatus,
			"message":         row.GitSyncMessage,
			"head":            row.GitHead,
		},
		"environmentRevision":  row.EnvironmentRevision,
		"environmentDigest":    row.EnvironmentDigest,
		"secretValuesIncluded": false,
	})
}

// handlePublicationReleaseStatus ports cloudif_publication_release_status
// (4389).
func (s *Server) handlePublicationReleaseStatus(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	payload, ok := s.readPublicationPayload(w, r)
	if !ok {
		return
	}
	project := state.NormalizeProject(strVal(payload["project"]))
	num, okNum := pyIntStrict(payload["public_number"])
	publication, okPublication := pyIntStrict(payload["publication_number"])
	if !okNum || !okPublication {
		writeJSON(w, http.StatusBadRequest, errorEnvelope("invalid_release_request", nil))
		return
	}
	reader, supported := s.store.(state.ProductionReleaseReader)
	if !supported {
		s.stateUnavailable(w, nil, "state backend cannot serve stage_production_releases")
		return
	}
	row, err := reader.GetProductionRelease(ctx, project, publication)
	if errors.Is(err, state.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, errorEnvelope("production_release_not_found", nil))
		return
	}
	if err != nil {
		s.stateUnavailable(w, err, "")
		return
	}
	target := strings.TrimSpace(row.Container)
	item, exists := s.dockerInspectJSON(ctx, target, 15*time.Second)
	if !exists {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok": true, "project": project, "publication_number": publication,
			"container": target, "exists": false, "online": false, "healthy": false,
			"isActive": row.IsActive, "secretValuesIncluded": false,
		})
		return
	}
	stateObj := mapField(item, "State")
	healthObj := mapField(stateObj, "Health")
	health := strVal(healthObj["Status"])
	running := pyTruthy(stateObj["Running"])
	healthy := running && (health == "" || health == "healthy")
	aliases := []string{}
	networks := mapField(mapField(item, "NetworkSettings"), "Networks")
	net := mapField(networks, "cloudif-publications")
	for _, raw := range listField(net, "Aliases") {
		aliases = append(aliases, strVal(raw))
	}
	activeAlias := fmt.Sprintf("cloudif-p%d-active-web", num)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "project": project, "publication_number": publication,
		"container": target, "exists": true, "online": running, "healthy": healthy,
		"health": health, "isActive": row.IsActive,
		"hasActiveAlias": containsString(aliases, activeAlias), "secretValuesIncluded": false,
	})
}
