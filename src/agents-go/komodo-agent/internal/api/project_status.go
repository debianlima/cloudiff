package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"cloudiff.local/agents/komodo-agent/internal/komodo"
)

// handleProjectStatus implements the v132 read-only project status contract.
// It performs only Komodo read calls plus an optional read-only Docker
// fallback; it never mutates a stack, repository or container.
func (s *Server) handleProjectStatus(w http.ResponseWriter, r *http.Request) {
	payload := map[string]any{}
	if r.Method == http.MethodPost {
		decoded, err := readJSONObject(w, r, s.cfg.Limits.MaxBody)
		if err != nil {
			code := http.StatusBadRequest
			if err == errBodyTooLarge {
				code = http.StatusRequestEntityTooLarge
			}
			writeJSON(w, code, errorEnvelope(err.Error(), nil))
			return
		}
		payload = decoded
	} else {
		q := r.URL.Query()
		for _, key := range []string{"project", "project_slug", "slug", "repo_id", "stack_id"} {
			if v := q.Get(key); v != "" {
				payload[key] = v
			}
		}
	}

	body, code := s.projectStatusResult(r.Context(),
		normalizeProject(pick(payload, "project", "project_slug", "slug", "name")),
		pick(payload, "repo_id", "repo"),
		pick(payload, "stack_id", "stack"))
	if code == 0 {
		return
	}
	writeJSON(w, code, body)
}

// projectStatusResult builds the v132 read-only status body and the HTTP code
// the contract implies. It is shared with /komodo/project/deploy-full, which
// polls this exact shape. A zero code means the request was cancelled before a
// response could be produced.
func (s *Server) projectStatusResult(ctx context.Context, project, repoIDIn, stackIDIn string) (map[string]any, int) {
	if s.komodo == nil {
		return errorEnvelope("komodo_not_configured", nil), http.StatusBadGateway
	}
	if s.komodo.AuthMethod() == "none" {
		return errorEnvelope("komodo_auth_not_configured", nil), http.StatusBadGateway
	}

	repo, repoID, repoAttempts, repoUnavailable := s.resolveRepo(ctx, repoIDIn, project)
	stack, stackID, stackAttempts, stackUnavailable := s.resolveStack(ctx, stackIDIn, project)
	if repoID == "" && stackID == "" && repoUnavailable && stackUnavailable {
		return errorEnvelope("komodo_unavailable", map[string]any{
			"detail":         "Komodo read calls failed and no resource could be resolved",
			"repo_attempts":  repoAttempts,
			"stack_attempts": stackAttempts,
			"project":        project,
		}), http.StatusBadGateway
	}

	warnings := []string{}
	repoState, _ := s.readState(ctx, komodo.Read, "GetRepoActionState", "repo", repoID, &warnings)
	stackState, _ := s.readState(ctx, komodo.Read, "GetStackActionState", "stack", stackID, &warnings)

	repoBusy := anyTrue(repoState, "cloning", "pulling", "building", "renaming")
	stackBusy := anyTrue(stackState, "pulling", "deploying", "starting", "restarting",
		"pausing", "unpausing", "stopping", "destroying")

	stackInfo := childMap(stack, "info")

	stackName := strVal(stack["name"])
	if stackName == "" {
		stackName = "cloudif-" + project
	}

	runtimeServices := []any{}
	var running map[string]any
	if stackID != "" {
		res := s.komodo.Call(ctx, komodo.Read, "ListStackServices", map[string]any{"stack": stackID})
		if res.OK {
			if items, ok := decodeArray(res.Data); ok {
				runtimeServices = items
			}
		} else if isHardFailure(res) {
			warnings = append(warnings, "stack_services_unavailable")
		}
		for _, row := range runtimeServices {
			rowMap, ok := row.(map[string]any)
			if !ok {
				continue
			}
			container := childMap(rowMap, "container")
			if strings.EqualFold(strVal(container["state"]), "running") {
				running = cloneMap(container)
				running["service"] = strVal(rowMap["service"])
				break
			}
		}
		if running == nil {
			all := s.komodo.Call(ctx, komodo.Read, "ListAllDockerContainers", map[string]any{})
			if all.OK {
				for _, item := range listItems(all.Data) {
					m, ok := item.(map[string]any)
					if !ok {
						continue
					}
					name := strVal(m["name"])
					if strings.EqualFold(strVal(m["state"]), "running") &&
						(strings.Contains(name, stackName) || strings.Contains(name, project)) {
						running = cloneMap(m)
						break
					}
				}
			} else if isHardFailure(all) {
				warnings = append(warnings, "docker_inventory_unavailable")
			}
		}
		if running == nil && s.docker != nil {
			var local []any
			dctx, dcancel := context.WithTimeout(ctx, 5*time.Second)
			containers, derr := s.docker.ListContainers(dctx, false)
			dcancel()
			if derr == nil {
				for _, c := range containers {
					if c.Labels["com.docker.compose.project"] != stackName {
						continue
					}
					service := c.Labels["com.docker.compose.service"]
					if service == "" {
						continue
					}
					row := map[string]any{
						"service": service,
						"container": map[string]any{
							"name":   c.Name(),
							"state":  c.State,
							"health": c.Health(),
						},
					}
					local = append(local, row)
					if running == nil && !dbLikeService(service) {
						running = map[string]any{
							"name":                   c.Name(),
							"state":                  c.State,
							"health":                 c.Health(),
							"service":                service,
							"local_compose_fallback": true,
						}
					}
				}
			}
			if len(local) > 0 {
				runtimeServices = local
			}
		}
	}

	if err := ctx.Err(); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return errorEnvelope("timeout", map[string]any{
				"detail": "project status budget exhausted before a complete answer",
			}), http.StatusGatewayTimeout
		}
		return nil, 0
	}

	missing := childValue(stackInfo, "missing_files")
	errorsList := childValue(stackInfo, "remote_errors")
	deployedHash := strVal(stackInfo["deployed_hash"])
	latestHash := strVal(stackInfo["latest_hash"])

	runtimeRunning := running != nil
	deployStatus := "ready"
	switch {
	case repoBusy || stackBusy:
		deployStatus = "in_progress"
	case sliceLen(errorsList) > 0:
		deployStatus = "failed"
	case sliceLen(missing) > 0:
		deployStatus = "needs_attention"
	case runtimeRunning:
		deployStatus = "completed"
	case latestHash != "" || deployedHash != "":
		deployStatus = "in_progress"
	}

	okStatus := deployStatus == "completed" || deployStatus == "ready" || deployStatus == "in_progress"

	stackView := summaryStack(stack)
	stackView["deployed_hash"] = stackInfo["deployed_hash"]
	stackView["deployed_message"] = stackInfo["deployed_message"]
	stackView["deployed_services"] = stackInfo["deployed_services"]
	stackView["latest_services"] = stackInfo["latest_services"]

	runtimeView := map[string]any{
		"running":         runtimeRunning,
		"container_name":  "",
		"container_state": "missing",
		"service":         "",
		"services_count":  len(runtimeServices),
	}
	if runtimeRunning {
		runtimeView["container_name"] = strVal(running["name"])
		runtimeView["container_state"] = strVal(running["state"])
		runtimeView["service"] = strVal(running["service"])
	}

	body := map[string]any{
		"ok":            okStatus,
		"project":       project,
		"repo_id":       repoID,
		"stack_id":      stackID,
		"deploy_status": deployStatus,
		"repo":          summaryRepo(repo),
		"stack":         stackView,
		"action_state": map[string]any{
			"repo":  repoState,
			"stack": stackState,
		},
		"busy": map[string]any{
			"repo":  repoBusy,
			"stack": stackBusy,
		},
		"runtime": runtimeView,
		"lookup": map[string]any{
			"repo_attempts_count":  repoAttempts,
			"stack_attempts_count": stackAttempts,
		},
	}
	if len(warnings) > 0 {
		body["warnings"] = warnings
	}
	code := http.StatusOK
	if !okStatus {
		code = http.StatusMultiStatus
	}
	return body, code
}

// readState calls a *ActionState read and returns the decoded body.
func (s *Server) readState(ctx context.Context, kind komodo.Kind, op, param, id string, warnings *[]string) (map[string]any, bool) {
	if id == "" {
		return nil, true
	}
	res := s.komodo.Call(ctx, kind, op, map[string]any{param: id})
	if !res.OK {
		if isHardFailure(res) {
			*warnings = append(*warnings, strings.ToLower(op)+"_unavailable")
		}
		return nil, false
	}
	m, ok := decodeMap(res.Data)
	if !ok {
		return nil, false
	}
	return m, true
}

func (s *Server) resolveRepo(ctx context.Context, repoID, project string) (map[string]any, string, int, bool) {
	name := resourceName(project)
	path := "cloudif/" + name
	attempts := 0
	responses := 0
	hardFailures := 0

	try := func(params map[string]any) (map[string]any, string, bool) {
		res := s.komodo.Call(ctx, komodo.Read, "GetRepo", params)
		attempts++
		if isHardFailure(res) {
			hardFailures++
		} else {
			responses++
		}
		if res.OK {
			if m, ok := decodeMap(res.Data); ok && strVal(m["name"]) != "" {
				return m, oidFromMap(m), true
			}
		}
		return nil, "", false
	}
	if repoID != "" {
		if m, id, ok := try(map[string]any{"id": repoID}); ok {
			return m, id, attempts, false
		}
	}
	if m, id, ok := try(map[string]any{"name": name}); ok {
		return m, id, attempts, false
	}
	if m, id, ok := try(map[string]any{"repo": path}); ok {
		return m, id, attempts, false
	}

	res := s.komodo.Call(ctx, komodo.Read, "ListRepos", map[string]any{})
	attempts++
	if isHardFailure(res) {
		hardFailures++
	} else {
		responses++
	}
	if res.OK {
		for _, item := range listItems(res.Data) {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			cfg := childMap(m, "config")
			if strVal(m["name"]) == name || strVal(cfg["repo"]) == path {
				return m, oidFromMap(m), attempts, false
			}
		}
	}
	return map[string]any{}, "", attempts, hardFailures > 0 && responses == 0
}

func (s *Server) resolveStack(ctx context.Context, stackID, project string) (map[string]any, string, int, bool) {
	name := resourceName(project)
	attempts := 0
	responses := 0
	hardFailures := 0

	try := func(params map[string]any) (map[string]any, string, bool) {
		res := s.komodo.Call(ctx, komodo.Read, "GetStack", params)
		attempts++
		if isHardFailure(res) {
			hardFailures++
		} else {
			responses++
		}
		if res.OK {
			if m, ok := decodeMap(res.Data); ok && strVal(m["name"]) != "" {
				return m, oidFromMap(m), true
			}
		}
		return nil, "", false
	}
	if stackID != "" {
		if m, id, ok := try(map[string]any{"id": stackID}); ok {
			return m, id, attempts, false
		}
	}
	if m, id, ok := try(map[string]any{"name": name}); ok {
		return m, id, attempts, false
	}

	res := s.komodo.Call(ctx, komodo.Read, "ListStacks", map[string]any{})
	attempts++
	if isHardFailure(res) {
		hardFailures++
	} else {
		responses++
	}
	if res.OK {
		for _, item := range listItems(res.Data) {
			m, ok := item.(map[string]any)
			if ok && strVal(m["name"]) == name {
				return m, oidFromMap(m), attempts, false
			}
		}
	}
	return map[string]any{}, "", attempts, hardFailures > 0 && responses == 0
}

func summaryRepo(repo map[string]any) map[string]any {
	info := childMap(repo, "info")
	cfg := childMap(repo, "config")
	return map[string]any{
		"id":             oidFromMap(repo),
		"name":           nilIfMissing(repo, "name"),
		"last_pulled_at": info["last_pulled_at"],
		"latest_hash":    info["latest_hash"],
		"latest_message": info["latest_message"],
		"cloned_hash":    info["cloned_hash"],
		"cloned_message": info["cloned_message"],
		"git_account":    cfg["git_account"],
		"repo":           cfg["repo"],
		"branch":         cfg["branch"],
	}
}

func summaryStack(stack map[string]any) map[string]any {
	info := childMap(stack, "info")
	cfg := childMap(stack, "config")
	return map[string]any{
		"id":             oidFromMap(stack),
		"name":           nilIfMissing(stack, "name"),
		"state":          info["state"],
		"status":         info["status"],
		"missing_files":  info["missing_files"],
		"latest_hash":    info["latest_hash"],
		"latest_message": info["latest_message"],
		"remote_errors":  info["remote_errors"],
		"services":       info["services"],
		"git_account":    cfg["git_account"],
		"repo":           cfg["repo"],
		"file_paths":     cfg["file_paths"],
		"reclone":        cfg["reclone"],
	}
}

func normalizeProject(raw string) string {
	p := strings.ToLower(strings.TrimSpace(raw))
	p = strings.TrimPrefix(p, "cloudif-")
	return p
}

func resourceName(project string) string {
	if project == "" {
		return "cloudif-unknown"
	}
	if strings.HasPrefix(project, "cloudif-") {
		return project
	}
	return "cloudif-" + project
}

func pick(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k]; ok {
			if s := strVal(v); s != "" {
				return s
			}
		}
	}
	return ""
}

func oidFromMap(m map[string]any) string {
	if m == nil {
		return ""
	}
	if raw, ok := m["_id"]; ok {
		switch t := raw.(type) {
		case string:
			return t
		case map[string]any:
			if v := strVal(t["$oid"]); v != "" {
				return v
			}
			return strVal(t["oid"])
		}
	}
	if raw, ok := m["id"]; ok {
		switch t := raw.(type) {
		case string:
			return t
		case map[string]any:
			return strVal(t["$oid"])
		}
	}
	return ""
}

func decodeMap(raw json.RawMessage) (map[string]any, bool) {
	if len(raw) == 0 {
		return nil, false
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil || m == nil {
		return nil, false
	}
	return m, true
}

func decodeArray(raw json.RawMessage) ([]any, bool) {
	if len(raw) == 0 {
		return nil, false
	}
	var a []any
	if err := json.Unmarshal(raw, &a); err != nil || a == nil {
		return nil, false
	}
	return a, true
}

// listItems accepts both a JSON array and the several object wrappers Komodo
// has used over time.
func listItems(raw json.RawMessage) []any {
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil
	}
	switch t := v.(type) {
	case []any:
		return t
	case map[string]any:
		for _, key := range []string{"data", "items", "repos", "stacks", "resources"} {
			if arr, ok := t[key].([]any); ok {
				return arr
			}
		}
		for _, value := range t {
			if arr, ok := value.([]any); ok {
				return arr
			}
		}
	}
	return nil
}

func childMap(m map[string]any, key string) map[string]any {
	if m == nil {
		return map[string]any{}
	}
	if child, ok := m[key].(map[string]any); ok {
		return child
	}
	return map[string]any{}
}

func childValue(m map[string]any, key string) any {
	if m == nil {
		return nil
	}
	return m[key]
}

func anyTrue(m map[string]any, keys ...string) bool {
	for _, k := range keys {
		if b, ok := m[k].(bool); ok && b {
			return true
		}
	}
	return false
}

func sliceLen(v any) int {
	if arr, ok := v.([]any); ok {
		return len(arr)
	}
	return 0
}

func nilIfMissing(m map[string]any, key string) any {
	if m == nil {
		return nil
	}
	return m[key]
}

func cloneMap(m map[string]any) map[string]any {
	out := make(map[string]any, len(m)+1)
	for k, v := range m {
		out[k] = v
	}
	return out
}

func dbLikeService(name string) bool {
	switch strings.ToLower(name) {
	case "db", "database", "postgres", "postgresql", "mysql", "mariadb", "mongo", "mongodb", "redis", "valkey":
		return true
	}
	return false
}

func isHardFailure(res komodo.Result) bool {
	if res.OK {
		return false
	}
	if res.Status == 0 {
		return true
	}
	if res.Status == http.StatusUnauthorized || res.Status == http.StatusForbidden {
		return true
	}
	return res.Status >= 500
}
