package api

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"time"
	"unicode"

	"cloudiff.local/agents/komodo-agent/internal/forgejo"
	"cloudiff.local/agents/komodo-agent/internal/komodo"
	"cloudiff.local/agents/komodo-agent/internal/state"
)

// stack_rollback_filecontents ports v53c_handle_rollback_filecontents
// (cloudif-komodo-agent.py:2059).
//
// Sequence (identical to the effective legacy handler):
//   - read the compose file at the requested commit from Forgejo
//     (docker-compose.yml, compose.yaml, compose.yml; 3 attempts each);
//   - locate the cloudif-<project> stack and its server_id;
//   - UpdateStack with files_on_host=false/file_contents=<compose>;
//   - DeployStack;
//   - poll the operation until success/end_ts (240s budget) and compute the
//     final v132 status.
//
// The only replacement is the polling backend: the legacy code used
// komodo_query_updates -> mongosh via `docker exec` on Komodo Mongo. The Go
// agent polls the Komodo read API (GetUpdate, fallback ListUpdates) and never
// runs docker exec or mongosh. Without an operation update the route answers
// 422 (unless the legacy 429 safe-noop condition is proven from the logs).

func v124GitAccount() string {
	for _, key := range []string{"KOMODO_GIT_ACCOUNT", "FORGEJO_SERVICE_USER"} {
		if v := strings.TrimSpace(os.Getenv(key)); v != "" {
			return v
		}
	}
	return legacyDefaultGitAccount
}

func decodeBase64Loose(encoded string) ([]byte, error) {
	clean := strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return -1
		}
		return r
	}, encoded)
	raw, err := base64.StdEncoding.DecodeString(clean)
	if err == nil {
		return raw, nil
	}
	if raw2, err2 := base64.RawStdEncoding.DecodeString(clean); err2 == nil {
		return raw2, nil
	}
	return nil, err
}

func (s *Server) getComposeAtCommit(ctx context.Context, project, commit string) map[string]any {
	_, repoName, _ := repoParts(project)
	attempts := []any{}
	for _, filename := range []string{"docker-compose.yml", "compose.yaml", "compose.yml"} {
		for attempt := 1; attempt <= 3; attempt++ {
			res := forgejo.OpResult{OK: false, Status: 0, Data: json.RawMessage(`{}`), Error: "forgejo_not_configured"}
			if s.forgejo != nil {
				res = s.forgejo.Contents(ctx, "cloudif", repoName, filename, commit)
			}
			attempts = append(attempts, map[string]any{
				"filename": filename,
				"attempt":  attempt,
				"ok":       res.OK,
				"status":   res.Status,
			})
			if res.OK {
				data, _ := decodeMap(res.Data)
				if data == nil {
					data = map[string]any{}
				}
				encoded := strVal(data["content"])
				raw, err := decodeBase64Loose(encoded)
				if err != nil {
					return map[string]any{
						"ok": false, "error": "compose_decode_failed", "filename": filename,
						"detail": clipRunes(err.Error(), 300), "attempts": attempts,
					}
				}
				content := strings.ToValidUTF8(string(raw), "")
				if strings.TrimSpace(content) == "" {
					return map[string]any{
						"ok": false, "error": "compose_empty", "filename": filename, "attempts": attempts,
					}
				}
				return map[string]any{
					"ok": true, "content": content, "filename": filename,
					"attempts": attempts, "forgejo": data,
				}
			}
			retryable := res.Status == 0 || res.Status == 404 || res.Status == 408 || res.Status == 429 ||
				res.Status == 500 || res.Status == 502 || res.Status == 503 || res.Status == 504
			if !retryable {
				break
			}
			if attempt < 3 && s.composeRetryDelay > 0 {
				timer := time.NewTimer(s.composeRetryDelay * time.Duration(attempt))
				select {
				case <-ctx.Done():
					timer.Stop()
					return map[string]any{"ok": false, "error": "compose_not_found", "attempts": attempts}
				case <-timer.C:
				}
			}
		}
	}
	return map[string]any{"ok": false, "error": "compose_not_found", "attempts": attempts}
}

func (s *Server) v53cLocateStack(ctx context.Context, project string) map[string]any {
	_, repoName, repoPath := repoParts(project)
	stackName := repoName
	listed := s.komodoCall(ctx, komodo.Read, "ListStacks", map[string]any{})
	var stack map[string]any
	for _, raw := range listItems(listed.Data) {
		item, ok := raw.(map[string]any)
		if ok && strVal(item["name"]) == stackName {
			stack = item
			break
		}
	}
	if stack == nil {
		return map[string]any{
			"ok": false, "error": "stack_not_found", "stack_name": stackName,
			"stacks": v131Envelope(listed, komodo.Read, "ListStacks", map[string]any{}),
		}
	}
	stackID := legacyItemID(stack)
	serverID := strVal(childMap(stack, "info")["server_id"])
	if stackID == "" || serverID == "" {
		return map[string]any{"ok": false, "error": "stack_id_or_server_id_empty", "stack": stack}
	}
	return map[string]any{
		"ok": true, "stack": stack, "stack_id": stackID, "server_id": serverID,
		"stack_name": stackName, "repo_path": repoPath,
	}
}

func (s *Server) handleRollbackFileContents(w http.ResponseWriter, r *http.Request) {
	if !s.komodoReady(w) {
		return
	}
	payload, err := readJSONObject(w, r, s.cfg.Limits.MaxBody)
	if err != nil {
		writeBodyError(w, err)
		return
	}
	ctx := r.Context()
	project := strVal(payload["project"])
	tenant := strVal(payload["tenant"])
	actor := "portal"
	if v, ok := payload["actor"]; ok {
		actor = strVal(v)
	}
	commit := pick(payload, "commit", "sha")

	if strings.TrimSpace(project) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "project obrigatório"})
		return
	}
	if len(commit) < 7 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "commit obrigatório"})
		return
	}

	compose := s.getComposeAtCommit(ctx, project, commit)
	if compose["ok"] != true {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
			"ok": false, "project": project, "commit": commit, "compose": compose,
		})
		return
	}
	located := s.v53cLocateStack(ctx, project)
	if located["ok"] != true {
		writeJSON(w, http.StatusNotFound, map[string]any{
			"ok": false, "project": project, "locate": located,
		})
		return
	}
	stackID := strVal(located["stack_id"])
	serverID := strVal(located["server_id"])
	stackName := strVal(located["stack_name"])

	config := map[string]any{
		"server_id":       serverID,
		"files_on_host":   false,
		"file_contents":   compose["content"],
		"file_paths":      []any{},
		"linked_repo":     "",
		"repo":            "",
		"branch":          "",
		"commit":          "",
		"git_provider":    "",
		"git_https":       true,
		"git_account":     v124GitAccount(),
		"run_directory":   ".",
		"webhook_enabled": false,
		"reclone":         false,
	}
	updateParams := map[string]any{"id": stackID, "config": config}
	update := s.komodoCall(ctx, komodo.Write, "UpdateStack", updateParams)
	deployParams := map[string]any{"stack": stackID}
	deploy := s.komodoCall(ctx, komodo.Execute, "DeployStack", deployParams)

	operationID := komodoResultOperationID(deploy)
	operationFinal := map[string]any{}
	pollSnapshots := []any{}
	if update.OK && deploy.OK && operationID != "" {
		var snaps []any
		operationFinal, snaps = s.pollKomodoUpdate(ctx, operationID, 240*time.Second)
		pollSnapshots = lastNSnapshots(snaps, 20)
	}
	operationOK := operationID != "" && len(operationFinal) > 0 &&
		isTrueBool(operationFinal["success"]) && pyTruthy(operationFinal["end_ts"])

	finalStack, _ := s.projectStatusResult(ctx, state.NormalizeProject(project), "", stackID)
	if finalStack == nil {
		finalStack = map[string]any{}
	}

	deployedContents := []any{}
	if updateData, ok := decodeMap(update.Data); ok {
		if info := mapField(updateData, "info"); info != nil {
			if list, ok := info["deployed_contents"].([]any); ok {
				deployedContents = list
			}
		}
	}
	composeContent := strings.TrimSpace(strVal(compose["content"]))
	sameContent := false
	for _, raw := range deployedContents {
		if item, ok := raw.(map[string]any); ok && strings.TrimSpace(strVal(item["contents"])) == composeContent {
			sameContent = true
			break
		}
	}
	logs := []any{}
	if raw, ok := operationFinal["logs"].([]any); ok {
		logs = raw
	}
	rateLimitedPull := len(logs) > 0
	for _, raw := range logs {
		item, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if strVal(item["stage"]) != "Compose Pull" || !strings.Contains(strVal(item["stderr"]), "429 Too Many Requests") {
			rateLimitedPull = false
			break
		}
	}
	busy := mapField(finalStack, "busy")
	deployStatus := strVal(finalStack["deploy_status"])
	finalHealthy := isTrueBool(finalStack["ok"]) &&
		(deployStatus == "ready" || deployStatus == "completed") &&
		!pyTruthy(busy["repo"]) && !pyTruthy(busy["stack"])
	safeNoop := update.OK && deploy.OK && !operationOK && sameContent && rateLimitedPull && finalHealthy
	ok := update.OK && deploy.OK && (operationOK || safeNoop)

	message := "Deploy por file_contents não foi confirmado pelo Komodo."
	if operationOK {
		message = "Deploy por file_contents confirmado pelo Komodo."
	} else if safeNoop {
		message = "Conteúdo já implantado; pull limitado por 429 tratado como no-op seguro."
	}
	result := map[string]any{
		"ok":                ok,
		"project":           project,
		"tenant":            tenant,
		"actor":             actor,
		"action":            "rollback-filecontents",
		"commit":            commit,
		"commit_short":      clipRunes(commit, 7),
		"stack_id":          stackID,
		"stack_name":        stackName,
		"mode":              "file_contents",
		"update":            v131Envelope(update, komodo.Write, "UpdateStack", updateParams),
		"deploy":            v131Envelope(deploy, komodo.Execute, "DeployStack", deployParams),
		"operation_id":      operationID,
		"operation_final":   operationFinal,
		"safe_noop":         safeNoop,
		"same_content":      sameContent,
		"rate_limited_pull": rateLimitedPull,
		"poll_snapshots":    pollSnapshots,
		"final_status":      finalStack,
		"message":           message,
	}
	status := "failed"
	if ok {
		status = "ok"
	}
	result["audit"] = s.writeAudit(ctx, state.Deployment{
		Project: project, Tenant: tenant, Actor: actor, Action: "rollback-filecontents",
		Status: status, Message: message, StackID: stackID, StackName: stackName,
	}, payload, result)
	code := http.StatusOK
	if !ok {
		code = http.StatusUnprocessableEntity
	}
	writeJSON(w, code, result)
}
