package api

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"cloudiff.local/agents/komodo-agent/internal/komodo"
	"cloudiff.local/agents/komodo-agent/internal/state"
)

// handleProjectAudit ports cloudif_project_audit (3780) and the read-only
// _cloudif_project_audit_data (3600) collector.
func (s *Server) handleProjectAudit(w http.ResponseWriter, r *http.Request) {
	payload, ok := s.readPublicationPayload(w, r)
	if !ok {
		return
	}
	result, fail := s.projectAuditData(r.Context(), payload)
	if fail != nil {
		writeJSON(w, fail.Status, errorEnvelope(fail.Code, fail.Extra))
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (s *Server) projectAuditData(ctx context.Context, payload map[string]any) (map[string]any, *lookupFailure) {
	project := state.NormalizeProject(pick(payload, "project", "slug", "project_slug"))
	stackID := strings.TrimSpace(strVal(payload["stack_id"]))
	service := state.NormalizeProject(pyOrDefault(payload, "service", "web"))
	terminal := state.NormalizeProject(pyOrDefault(payload, "terminal", "cloudif-"+project))
	shell := strings.TrimSpace(strVal(payload["shell"]))
	if shell == "" {
		shell = "sh"
	}
	if stackID == "" {
		integration, fail := s.integrationFor(ctx, project)
		if fail != nil {
			return nil, fail
		}
		stackID = normalizeResourceID(integration.StackID)
	}
	if stackID == "" {
		return nil, &lookupFailure{Status: http.StatusBadRequest, Code: "invalid_payload", Extra: map[string]any{"project": project, "stack_id": stackID}}
	}
	requestedStackID := stackID
	integration, fail := s.integrationFor(ctx, project)
	if fail != nil {
		return nil, fail
	}
	baseStackID := normalizeResourceID(integration.StackID)
	if baseStackID != "" && stackID == baseStackID {
		active := s.activePublicationStack(ctx, project, baseStackID)
		if pyTruthy(active["ok"]) {
			if sid := normalizeResourceID(strVal(active["stack_id"])); sid != "" {
				stackID = sid
			}
		}
	}
	stackRes := s.komodoCall(ctx, komodo.Read, "GetStack", map[string]any{"stack": stackID})
	stackOK := stackRes.OK
	stackData, _ := decodeMap(stackRes.Data)
	if stackData == nil {
		stackData = map[string]any{}
	}
	if !stackOK {
		listed := s.komodoCall(ctx, komodo.Read, "ListStacks", map[string]any{})
		wanted := "cloudif-" + project
		for _, raw := range decodeList(listed.Data) {
			item, _ := raw.(map[string]any)
			if item != nil && strVal(item["name"]) == wanted {
				if id := oidFromMap(item); id != "" {
					stackID = id
					stackRes = s.komodoCall(ctx, komodo.Read, "GetStack", map[string]any{"stack": stackID})
					stackOK = stackRes.OK
					stackData, _ = decodeMap(stackRes.Data)
					if stackData == nil {
						stackData = map[string]any{}
					}
				}
				break
			}
		}
	}
	info := mapField(stackData, "info")
	config := mapField(stackData, "config")
	unifiedCompose := filepath.Join(s.projectStackDir(project), ".cloudif", "docker-compose.yml")
	missing := []string{}
	for _, raw := range listField(info, "missing_files") {
		missing = append(missing, strVal(raw))
	}
	if fi, err := os.Stat(unifiedCompose); err == nil && fi.Mode().IsRegular() {
		filtered := missing[:0]
		for _, item := range missing {
			if item != "docker-compose.yml" && item != ".cloudif/docker-compose.yml" {
				filtered = append(filtered, item)
			}
		}
		missing = filtered
	}
	servicesRes := s.komodoCall(ctx, komodo.Read, "ListStackServices", map[string]any{"stack": stackID})
	services := decodeList(servicesRes.Data)
	var serviceRow map[string]any
	for _, raw := range services {
		row, _ := raw.(map[string]any)
		if row == nil {
			continue
		}
		if strVal(row["service"]) == service {
			serviceRow = row
			break
		}
	}
	containerState := func(row map[string]any) string {
		if row == nil {
			return ""
		}
		return strings.ToLower(strVal(mapField(row, "container")["state"]))
	}
	if serviceRow == nil || containerState(serviceRow) != "running" {
		for _, raw := range services {
			row, _ := raw.(map[string]any)
			if row != nil && containerState(row) == "running" {
				serviceRow = row
				break
			}
		}
	}
	if serviceRow != nil && strVal(serviceRow["service"]) != "" {
		service = state.NormalizeProject(strVal(serviceRow["service"]))
	}
	container := mapField(serviceRow, "container")
	if container == nil {
		container = map[string]any{}
	}
	containerRunning := func() bool {
		return strings.ToLower(strVal(container["state"])) == "running"
	}
	if !containerRunning() {
		expectedCompose := resolveLocalPath(unifiedCompose)
		if ids, err := dockerPSIDs(ctx, s, true); err == nil && len(ids) > 0 {
			if rows, err := dockerInspectRows(ctx, s, ids, 30*time.Second); err == nil {
				for _, row := range rows {
					cfg := mapField(row, "Config")
					labels := mapField(cfg, "Labels")
					stateObj := mapField(row, "State")
					configFiles := strings.Split(strVal(labels["com.docker.compose.project.config_files"]), ",")
					matches := false
					for _, f := range configFiles {
						if f == expectedCompose {
							matches = true
							break
						}
					}
					if matches && strVal(labels["com.docker.compose.service"]) == service && pyTruthy(stateObj["Running"]) {
						container = map[string]any{
							"name":             strings.TrimPrefix(strVal(row["Name"]), "/"),
							"state":            "running",
							"status":           firstNonEmpty(strVal(stateObj["Status"]), "running"),
							"image":            strVal(cfg["Image"]),
							"stats":            map[string]any{},
							"local_discovered": true,
						}
						break
					}
				}
			}
		}
	}
	if !containerRunning() {
		allRes := s.komodoCall(ctx, komodo.Read, "ListAllDockerContainers", map[string]any{})
		allItems := decodeList(allRes.Data)
		stackName := firstNonEmpty(strVal(stackData["name"]), "cloudif-"+project)
		expected := map[string]bool{
			stackName + "-" + service: true, stackName + "-web": true,
			"cloudif-" + project + "-" + service: true, "cloudif-" + project + "-web": true,
		}
		var found map[string]any
		for _, raw := range allItems {
			item, _ := raw.(map[string]any)
			if item != nil && strings.ToLower(strVal(item["state"])) == "running" && expected[strVal(item["name"])] {
				found = item
				break
			}
		}
		if found == nil {
			for _, raw := range allItems {
				item, _ := raw.(map[string]any)
				if item == nil || strings.ToLower(strVal(item["state"])) != "running" {
					continue
				}
				name := strVal(item["name"])
				if strings.Contains(name, stackName) || strings.Contains(name, project) {
					found = item
					break
				}
			}
		}
		if found != nil {
			container = found
		}
	}
	stateName := firstNonEmpty(strings.ToLower(strVal(container["state"])), "missing")
	serverID := strings.TrimSpace(strVal(container["server_id"]))
	if serverID == "" {
		serverID = strings.TrimSpace(strVal(info["server_id"]))
	}
	if serverID == "" {
		serverID = strings.TrimSpace(strVal(config["server_id"]))
	}
	if serverID == "" && stateName == "running" {
		serversRes := s.komodoCall(ctx, komodo.Read, "ListServers", map[string]any{})
		var preferred map[string]any
		for _, raw := range decodeList(serversRes.Data) {
			item, _ := raw.(map[string]any)
			if item == nil {
				continue
			}
			if strVal(item["name"]) == "Local" {
				preferred = item
				break
			}
			if preferred == nil && strings.ToLower(strVal(mapField(item, "info")["state"])) == "ok" {
				preferred = item
			}
		}
		if preferred != nil {
			serverID = oidFromMap(preferred)
		}
	}
	containerName := strVal(container["name"])
	target := map[string]any{}
	if stackOK && stackID != "" && service != "" {
		target = map[string]any{"type": "Stack", "params": map[string]any{"stack": stackID, "service": service}}
	} else {
		target = map[string]any{"type": "Container", "params": map[string]any{"server": serverID, "container": containerName}}
	}
	terminalsRes := s.komodoCall(ctx, komodo.Read, "ListTerminals", map[string]any{"target": target})
	var item map[string]any
	for _, raw := range decodeList(terminalsRes.Data) {
		candidate, _ := raw.(map[string]any)
		if candidate != nil && strVal(candidate["name"]) == terminal {
			item = candidate
			break
		}
	}
	if item == nil {
		for _, raw := range decodeList(terminalsRes.Data) {
			candidate, _ := raw.(map[string]any)
			if candidate == nil {
				continue
			}
			name := strVal(candidate["name"])
			if strings.HasPrefix(name, terminal+"-") && strings.HasSuffix(strVal(candidate["command"]), " "+shell) {
				item = candidate
				break
			}
		}
	}
	command := strVal(item["command"])
	terminalOK := item != nil && strings.HasSuffix(command, " "+shell)
	running := stateName == "running"
	issues := []string{}
	if !stackOK && !pyTruthy(container["local_discovered"]) {
		issues = append(issues, "stack_unavailable")
	}
	if len(missing) > 0 {
		issues = append(issues, "missing_compose")
	}
	if !running {
		issues = append(issues, "stack_not_running")
	}
	if !terminalOK {
		issues = append(issues, "terminal_invalid")
	}
	containerImage := strVal(container["image"])
	if containerImage == "" && serviceRow != nil {
		containerImage = strVal(serviceRow["image"])
	}
	containerStats := mapField(container, "stats")
	if containerStats == nil {
		containerStats = map[string]any{}
	}
	return map[string]any{
		"ok":                   true,
		"project":              project,
		"stack_id":             stackID,
		"service":              service,
		"terminal":             terminal,
		"shell":                shell,
		"stack_name":           strVal(stackData["name"]),
		"requested_stack_id":   requestedStackID,
		"resolved_stack_id":    stackID,
		"stack_id_stale":       stackID != requestedStackID,
		"state":                stateName,
		"running":              running,
		"missing_files":        missing,
		"container_name":       containerName,
		"container_status":     strVal(container["status"]),
		"container_image":      containerImage,
		"container_stats":      containerStats,
		"server_id":            serverID,
		"terminal_target_type": target["type"],
		"terminal_ok":          terminalOK,
		"terminal_command":     command,
		"issues":               issues,
		"healthy":              len(issues) == 0,
		"target":               target,
	}, nil
}

// handleProjectRepair ports cloudif_project_repair (3784).
func (s *Server) handleProjectRepair(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	payload, ok := s.readPublicationPayload(w, r)
	if !ok {
		return
	}
	before, fail := s.projectAuditData(ctx, payload)
	if fail != nil {
		writeJSON(w, fail.Status, errorEnvelope(fail.Code, fail.Extra))
		return
	}
	if beforeOK, _ := before["ok"].(bool); !beforeOK {
		writeJSON(w, http.StatusBadRequest, before)
		return
	}
	if missing, _ := before["missing_files"].([]string); len(missing) > 0 {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
			"ok":      false,
			"error":   "missing_compose",
			"audit":   before,
			"message": "O repositório não possui docker-compose.yml.",
		})
		return
	}
	actions := []any{}
	stackID := strVal(before["stack_id"])
	if running, _ := before["running"].(bool); !running {
		pull := s.komodoCall(ctx, komodo.Execute, "PullStack", map[string]any{"stack": stackID})
		actions = append(actions, map[string]any{"action": "pull", "result": pull})
		deploy := s.komodoCall(ctx, komodo.Execute, "DeployStack", map[string]any{"stack": stackID})
		actions = append(actions, map[string]any{"action": "deploy", "result": deploy})
		if s.repairDelay > 0 {
			timer := time.NewTimer(s.repairDelay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
	}
	target := before["target"]
	terminal := strVal(before["terminal"])
	shell := strVal(before["shell"])
	listed := s.komodoCall(ctx, komodo.Read, "ListTerminals", map[string]any{"target": target})
	var existing map[string]any
	for _, raw := range decodeList(listed.Data) {
		item, _ := raw.(map[string]any)
		if item != nil && strVal(item["name"]) == terminal {
			existing = item
			break
		}
	}
	if existing != nil && !strings.HasSuffix(strVal(existing["command"]), " "+shell) {
		deleted := s.komodoCall(ctx, komodo.Write, "DeleteTerminal", map[string]any{"target": target, "terminal": terminal})
		actions = append(actions, map[string]any{"action": "delete_terminal", "result": deleted})
		existing = nil
	}
	if existing == nil {
		created := s.komodoCall(ctx, komodo.Write, "CreateTerminal", map[string]any{
			"target": target, "name": terminal, "command": shell, "mode": "exec",
		})
		actions = append(actions, map[string]any{"action": "create_terminal", "result": created})
	}
	after, fail := s.projectAuditData(ctx, payload)
	if fail != nil {
		writeJSON(w, fail.Status, errorEnvelope(fail.Code, fail.Extra))
		return
	}
	status := http.StatusOK
	afterHealthy, _ := after["healthy"].(bool)
	if !afterHealthy {
		status = http.StatusAccepted
	}
	writeJSON(w, status, map[string]any{
		"ok":      afterHealthy,
		"actions": actions,
		"before":  before,
		"after":   after,
	})
}
