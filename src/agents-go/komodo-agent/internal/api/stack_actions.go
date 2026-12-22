package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"cloudiff.local/agents/komodo-agent/internal/komodo"
	"cloudiff.local/agents/komodo-agent/internal/state"
)

// This file ports the mutating Komodo routes whose legacy contract is
// self-contained: stack actions, the v51/v52/v53 rollback orchestration and
// the fixed-target HTTP smoke. Every request/response shape below is taken from
// `cloudif-komodo-agent.py` release t074-apponly-route-20261205 (line numbers
// in the comments). Routes whose legacy handler needs host git, docker exec,
// mongosh, Authentik or the legacy SQLite schema stay 501; see
// BLOCKED-CONTRACT.md.

// ---------------------------------------------------------------------------
// Shared helpers
// ---------------------------------------------------------------------------

type auditOutcome struct {
	OK    bool   `json:"ok"`
	ID    int64  `json:"id,omitempty"`
	Error string `json:"error,omitempty"`
}

func marshalAudit(v any) string {
	if v == nil {
		return "{}"
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return "{}"
	}
	return string(raw)
}

// writeAudit records the legacy deployment row. A failure is reported in the
// response as an additive `audit` field: the Komodo effect may have happened,
// so the audit sink must not silently swallow the problem.
func (s *Server) writeAudit(ctx context.Context, d state.Deployment, request, response any) auditOutcome {
	if s.store == nil {
		return auditOutcome{OK: false, Error: "state_not_configured"}
	}
	if d.CreatedAt == "" {
		d.CreatedAt = state.Now()
	}
	d.RequestJSON = marshalAudit(request)
	d.ResponseJSON = marshalAudit(response)
	// The Komodo call may already have happened; a client disconnect or an
	// exhausted request budget must not silently drop the audit row. Keep the
	// values but detach from cancellation, bounded to 5s.
	auditCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	id, err := s.store.AppendDeployment(auditCtx, d)
	if err != nil {
		s.metrics.Inc("cloudif_komodo_agent_state_operations_total", map[string]string{"op": "append_deployment", "result": "error"})
		s.log.Error("audit_write_failed", "project", d.Project, "action", d.Action, "error", redactError(err))
		return auditOutcome{OK: false, Error: redactError(err)}
	}
	s.metrics.Inc("cloudif_komodo_agent_state_operations_total", map[string]string{"op": "append_deployment", "result": "ok"})
	return auditOutcome{OK: true, ID: id}
}

type lookupFailure struct {
	Status int
	Code   string
	Extra  map[string]any
}

// integrationFor returns the project binding. A missing row is returned as an
// empty Integration (the legacy "not integrated" case); a backend that cannot
// answer is an explicit 503, never a fake "not integrated".
func (s *Server) integrationFor(ctx context.Context, project string) (state.Integration, *lookupFailure) {
	if s.store == nil {
		return state.Integration{}, &lookupFailure{Status: http.StatusServiceUnavailable, Code: "state_unavailable", Extra: map[string]any{"mode": "none"}}
	}
	integration, err := s.store.GetIntegration(ctx, project)
	switch {
	case err == nil:
		return integration, nil
	case errors.Is(err, state.ErrNotFound):
		return state.Integration{}, nil
	case errors.Is(err, state.ErrUnsupported):
		return state.Integration{}, &lookupFailure{
			Status: http.StatusServiceUnavailable,
			Code:   "integration_store_unavailable",
			Extra: map[string]any{
				"mode":   s.store.Mode(),
				"detail": "this state backend cannot serve integrations; configure KOMODO_AGENT_STATE=postgres",
			},
		}
	default:
		return state.Integration{}, &lookupFailure{
			Status: http.StatusServiceUnavailable,
			Code:   "state_unavailable",
			Extra: map[string]any{
				"mode":   s.store.Mode(),
				"class":  state.Classify(err),
				"detail": redactError(err),
			},
		}
	}
}

// pyTruthy reproduces Python bool() for decoded JSON values. It matters:
// bool("false") is True in Python, and the legacy handlers used bool(...).
func pyTruthy(v any) bool {
	switch t := v.(type) {
	case nil:
		return false
	case bool:
		return t
	case string:
		return t != ""
	case json.Number:
		f, err := t.Float64()
		return err != nil || f != 0
	case float64:
		return t != 0
	case []any:
		return len(t) > 0
	case map[string]any:
		return len(t) > 0
	}
	return true
}

// pyBoolKey applies the legacy `bool(payload.get(key, default))` rule.
func pyBoolKey(payload map[string]any, key string, def bool) bool {
	v, ok := payload[key]
	if !ok {
		return def
	}
	return pyTruthy(v)
}

func intField(payload map[string]any, key string, def int) int {
	v, ok := payload[key]
	if !ok {
		return def
	}
	switch t := v.(type) {
	case json.Number:
		if n, err := t.Int64(); err == nil {
			return int(n)
		}
	case float64:
		return int(t)
	case string:
		if n, err := strconv.Atoi(strings.TrimSpace(t)); err == nil {
			return n
		}
	}
	return def
}

func floatField(payload map[string]any, key string, def float64) float64 {
	v, ok := payload[key]
	if !ok {
		return def
	}
	switch t := v.(type) {
	case json.Number:
		if f, err := t.Float64(); err == nil {
			return f
		}
	case float64:
		return t
	case string:
		if f, err := strconv.ParseFloat(strings.TrimSpace(t), 64); err == nil {
			return f
		}
	}
	return def
}

// normalizeResourceID ports normalize_resource_id: a plain string, a Mongo
// {$oid} object or a JSON-encoded object all collapse to one id string.
func normalizeResourceID(value string) string {
	text := strings.TrimSpace(value)
	if strings.HasPrefix(text, "{") {
		var m map[string]any
		if err := json.Unmarshal([]byte(text), &m); err == nil {
			for _, key := range []string{"$oid", "oid", "id"} {
				if v := strVal(m[key]); v != "" {
					return strings.TrimSpace(v)
				}
			}
		}
	}
	return text
}

func writeBodyError(w http.ResponseWriter, err error) {
	code := http.StatusBadRequest
	if errors.Is(err, errBodyTooLarge) {
		code = http.StatusRequestEntityTooLarge
	}
	writeJSON(w, code, errorEnvelope(err.Error(), nil))
}

func (s *Server) komodoReady(w http.ResponseWriter) bool {
	if s.komodo == nil {
		writeJSON(w, http.StatusBadGateway, errorEnvelope("komodo_not_configured", nil))
		return false
	}
	if s.komodo.AuthMethod() == "none" {
		writeJSON(w, http.StatusBadGateway, errorEnvelope("komodo_auth_not_configured", nil))
		return false
	}
	return true
}

// sleepSeconds ports _cloudif_v131_wait: a missing/invalid value uses the
// default, and the wait is cancelled with the request context.
func sleepSeconds(ctx context.Context, payload map[string]any, key string, def float64) bool {
	secs := floatField(payload, key, def)
	if secs <= 0 {
		return true
	}
	timer := time.NewTimer(time.Duration(secs * float64(time.Second)))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// ---------------------------------------------------------------------------
// /komodo/stack/{start,stop,restart,deploy-if-changed,rollback}
// Legacy: stack_action() at cloudif-komodo-agent.py:946
// ---------------------------------------------------------------------------

var stackActionOperations = map[string]string{
	"deploy-if-changed": "DeployStackIfChanged",
	"start":             "StartStack",
	"stop":              "StopStack",
	"restart":           "RestartStack",
}

func (s *Server) handleStackAction(action string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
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
		if integration.Project == "" {
			result := map[string]any{
				"ok":      false,
				"stage":   "integration",
				"message": "Projeto não integrado no Komodo.",
				"project": project,
			}
			audit := s.writeAudit(ctx, state.Deployment{
				Project: project, Tenant: tenant, Actor: actor, Action: action,
				Status: "failed", Message: "Projeto não integrado no Komodo.",
			}, payload, result)
			result["audit"] = audit
			writeJSON(w, http.StatusUnprocessableEntity, result)
			return
		}

		stackID := normalizeResourceID(integration.StackID)
		stackName := strings.TrimSpace(integration.StackName)

		// Komodo 2.2.0 has no RollbackStack; the legacy handler answers 422
		// with this message instead of pretending to roll back.
		if action == "rollback" {
			result := map[string]any{
				"ok":         false,
				"project":    project,
				"tenant":     tenant,
				"actor":      actor,
				"action":     action,
				"stack_id":   stackID,
				"stack_name": stackName,
				"attempts":   []any{},
				"message":    "Rollback direto ainda não existe na API Komodo 2.2.0. Será implementado por commit específico.",
			}
			result["audit"] = s.writeAudit(ctx, state.Deployment{
				Project: project, Tenant: tenant, Actor: actor, Action: action,
				Status: "failed", Message: "Rollback direto ainda não existe na API Komodo 2.2.0. Será implementado por commit específico.",
				StackID: stackID, StackName: stackName,
				RepoID: integration.RepoID, RepoName: integration.RepoName,
			}, payload, result)
			writeJSON(w, http.StatusUnprocessableEntity, result)
			return
		}

		op := stackActionOperations[action]
		attempts := []any{}
		ok := false
		for _, params := range []map[string]any{
			{"stack": stackID},
			{"id": stackID},
			{"stack_id": stackID},
			{"name": stackName},
		} {
			if op == "" {
				break
			}
			res := s.komodo.Call(ctx, komodo.Execute, op, params)
			attempts = append(attempts, map[string]any{
				"op":       op,
				"params":   params,
				"response": res,
			})
			if res.OK {
				ok = true
				break
			}
		}

		message := "Ação não concluída ou ausência da stack não confirmada."
		if ok {
			message = "Ação executada."
		}
		result := map[string]any{
			"ok":                   ok,
			"project":              project,
			"tenant":               tenant,
			"actor":                actor,
			"action":               action,
			"stack_id":             stackID,
			"stack_name":           stackName,
			"attempts":             attempts,
			"operation_id":         "",
			"operation_final":      map[string]any{},
			"delete_stack":         map[string]any{},
			"verified_absent":      false,
			"absence_check":        map[string]any{},
			"delete_repo":          map[string]any{},
			"repo_verified_absent": false,
			"repo_absence_check":   map[string]any{"ok": false, "checked": false, "reason": "not_checked_for_non_destructive_stack_action"},
			"container_cleanup":    map[string]any{"ok": true, "skipped": true},
			"message":              message,
		}
		status := "failed"
		if ok {
			status = "ok"
		}
		result["audit"] = s.writeAudit(ctx, state.Deployment{
			Project: project, Tenant: tenant, Actor: actor, Action: action,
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
}

// ---------------------------------------------------------------------------
// /komodo/stack/{pull,deploy}
// Legacy dispatcher routes these two to cloudif_v131_stack_action:3007, not to
// stack_action(), so the contract is the smaller v131 one.
// ---------------------------------------------------------------------------

func (s *Server) handleStackActionV131(w http.ResponseWriter, r *http.Request, action string) {
	if !s.komodoReady(w) {
		return
	}
	payload, err := readJSONObject(w, r, s.cfg.Limits.MaxBody)
	if err != nil {
		writeBodyError(w, err)
		return
	}
	ctx := r.Context()
	project := v131Project(payload)
	stackID := strings.TrimSpace(pick(payload, "stack_id", "stack"))
	attempts := []any{}

	if stackID == "" {
		if project == "" {
			writeJSON(w, http.StatusBadRequest, errorEnvelope("Informe stack_id ou project/project_slug/slug.", nil))
			return
		}
		_, resolved, resolvedAttempts := s.v131Stack(ctx, "", project)
		attempts = resolvedAttempts
		if resolved == "" {
			writeJSON(w, http.StatusNotFound, map[string]any{
				"ok":       false,
				"error":    "stack não encontrada.",
				"project":  project,
				"attempts": attempts,
			})
			return
		}
		stackID = resolved
	}

	op := "PullStack"
	if action == "deploy" {
		op = "DeployStack"
	}
	params := map[string]any{"stack": stackID}
	res := s.komodo.Call(ctx, komodo.Execute, op, params)

	projectOut := project
	if projectOut == "" {
		projectOut = "(por stack_id)"
	}
	code := http.StatusOK
	if !res.OK {
		code = http.StatusInternalServerError
	}
	writeJSON(w, code, map[string]any{
		"ok":        res.OK,
		"project":   projectOut,
		"action":    action,
		"operation": op,
		"stack_id":  stackID,
		"result":    v131Envelope(res, komodo.Execute, op, params),
	})
}

// ---------------------------------------------------------------------------
// v131 resolution helpers (cloudif-komodo-agent.py:2734-2895)
// ---------------------------------------------------------------------------

func v131Project(payload map[string]any) string {
	p := strings.ToLower(strings.TrimSpace(pick(payload, "project", "project_slug", "slug", "name")))
	return strings.TrimPrefix(p, "cloudif-")
}

func v131Envelope(res komodo.Result, kind komodo.Kind, typ string, params map[string]any) map[string]any {
	out := map[string]any{
		"ok":     res.OK,
		"status": res.Status,
		"kind":   string(kind),
		"type":   typ,
		"params": params,
	}
	if len(res.Data) > 0 {
		out["data"] = res.Data
	} else {
		out["data"] = map[string]any{}
	}
	if res.Status == 0 {
		out["error"] = res.Error
	}
	return out
}

func (s *Server) v131Repo(ctx context.Context, repoID, project string) (map[string]any, string, []any) {
	name := resourceName(project)
	path := "cloudif/" + name
	attempts := []any{}

	try := func(params map[string]any) (map[string]any, string) {
		res := s.komodo.Call(ctx, komodo.Read, "GetRepo", params)
		attempts = append(attempts, v131Envelope(res, komodo.Read, "GetRepo", params))
		if res.OK {
			if m, ok := decodeMap(res.Data); ok && strVal(m["name"]) != "" {
				return m, oidFromMap(m)
			}
		}
		return nil, ""
	}

	if repoID != "" {
		if m, _ := try(map[string]any{"id": repoID}); m != nil {
			return m, repoID, attempts
		}
	}
	if m, id := try(map[string]any{"name": name}); m != nil {
		return m, id, attempts
	}
	if m, id := try(map[string]any{"repo": path}); m != nil {
		return m, id, attempts
	}

	res := s.komodo.Call(ctx, komodo.Read, "ListRepos", map[string]any{})
	attempts = append(attempts, v131Envelope(res, komodo.Read, "ListRepos", map[string]any{}))
	if res.OK {
		for _, item := range listItems(res.Data) {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			cfg := childMap(m, "config")
			if strVal(m["name"]) == name || strVal(cfg["repo"]) == path {
				return m, oidFromMap(m), attempts
			}
		}
	}
	return map[string]any{}, "", attempts
}

func (s *Server) v131Stack(ctx context.Context, stackID, project string) (map[string]any, string, []any) {
	name := resourceName(project)
	attempts := []any{}

	try := func(params map[string]any) (map[string]any, string) {
		res := s.komodo.Call(ctx, komodo.Read, "GetStack", params)
		attempts = append(attempts, v131Envelope(res, komodo.Read, "GetStack", params))
		if res.OK {
			if m, ok := decodeMap(res.Data); ok && strVal(m["name"]) != "" {
				return m, oidFromMap(m)
			}
		}
		return nil, ""
	}

	if stackID != "" {
		if m, _ := try(map[string]any{"id": stackID}); m != nil {
			return m, stackID, attempts
		}
	}
	if m, id := try(map[string]any{"name": name}); m != nil {
		return m, id, attempts
	}

	res := s.komodo.Call(ctx, komodo.Read, "ListStacks", map[string]any{})
	attempts = append(attempts, v131Envelope(res, komodo.Read, "ListStacks", map[string]any{}))
	if res.OK {
		for _, item := range listItems(res.Data) {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if strVal(m["name"]) == name {
				return m, oidFromMap(m), attempts
			}
		}
	}
	return map[string]any{}, "", attempts
}

func v131Summary(repo, stack map[string]any) map[string]any {
	return map[string]any{
		"repo":  summaryRepo(repo),
		"stack": summaryStack(stack),
	}
}

// updateStackReclone ports _cloudif_v131_update_stack_reclone.
func (s *Server) updateStackReclone(ctx context.Context, stackID string, stack map[string]any, project string, reclone bool) map[string]any {
	if stackID == "" || stack == nil {
		return map[string]any{"ok": false, "message": "stack_id/stack ausente para UpdateStack reclone."}
	}
	cfg := map[string]any{}
	for k, v := range childMap(stack, "config") {
		cfg[k] = v
	}
	cfg["reclone"] = reclone
	if strVal(cfg["git_account"]) == "" {
		cfg["git_account"] = "cloudif-bot"
	}
	if strVal(cfg["git_provider"]) == "" {
		cfg["git_provider"] = "cloudiff.duckdns.org/git"
	}
	cfg["git_https"] = true
	if strVal(cfg["repo"]) == "" {
		cfg["repo"] = "cloudif/" + resourceName(project)
	}
	if strVal(cfg["branch"]) == "" {
		cfg["branch"] = "main"
	}
	if _, ok := cfg["file_paths"].([]any); !ok {
		cfg["file_paths"] = []any{"docker-compose.yml"}
	}
	params := map[string]any{"id": stackID, "config": cfg}
	res := s.komodo.Call(ctx, komodo.Write, "UpdateStack", params)
	return v131Envelope(res, komodo.Write, "UpdateStack", params)
}

// ---------------------------------------------------------------------------
// v51 rollback-commit (cloudif-komodo-agent.py:1499)
// ---------------------------------------------------------------------------

const komodoGitProvider = "cloudiff.duckdns.org/git"
const komodoGitAccount = "cloudif-bot"

func stackConfig(serverID, repoPath, branch, commit string) map[string]any {
	return map[string]any{
		"server_id":       serverID,
		"repo":            repoPath,
		"branch":          branch,
		"commit":          commit,
		"git_provider":    komodoGitProvider,
		"git_https":       true,
		"git_account":     komodoGitAccount,
		"file_paths":      []any{"docker-compose.yml"},
		"run_directory":   ".",
		"webhook_enabled": true,
		"reclone":         true,
	}
}

func (s *Server) listStackByName(ctx context.Context, name string) (map[string]any, komodo.Result) {
	res := s.komodo.Call(ctx, komodo.Read, "ListStacks", map[string]any{})
	if !res.OK {
		return nil, res
	}
	for _, item := range listItems(res.Data) {
		m, ok := item.(map[string]any)
		if ok && strVal(m["name"]) == name {
			return m, res
		}
	}
	return nil, res
}

func (s *Server) listRepoByName(ctx context.Context, name string) (map[string]any, komodo.Result) {
	res := s.komodo.Call(ctx, komodo.Read, "ListRepos", map[string]any{})
	if !res.OK {
		return nil, res
	}
	for _, item := range listItems(res.Data) {
		m, ok := item.(map[string]any)
		if ok && strVal(m["name"]) == name {
			return m, res
		}
	}
	return nil, res
}

func repoParts(project string) (owner, repoName, repoPath string) {
	name := resourceName(state.NormalizeProject(project))
	return "cloudif", name, "cloudif/" + name
}

func (s *Server) handleRollbackCommit(w http.ResponseWriter, r *http.Request) {
	if !s.komodoReady(w) {
		return
	}
	payload, err := readJSONObject(w, r, s.cfg.Limits.MaxBody)
	if err != nil {
		writeBodyError(w, err)
		return
	}
	ctx := r.Context()
	project := strings.TrimSpace(strVal(payload["project"]))
	tenant := strVal(payload["tenant"])
	actor := strVal(payload["actor"])
	if actor == "" {
		actor = "portal"
	}
	commit := strings.TrimSpace(pick(payload, "commit", "sha"))

	if project == "" {
		writeJSON(w, http.StatusBadRequest, errorEnvelope("project obrigatório", nil))
		return
	}
	if len(commit) < 7 {
		writeJSON(w, http.StatusBadRequest, errorEnvelope("commit obrigatório", nil))
		return
	}

	stackName := resourceName(state.NormalizeProject(project))
	stack, listRes := s.listStackByName(ctx, stackName)
	if stack == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{
			"ok":            false,
			"error":         "stack_not_found",
			"stack_name":    stackName,
			"stacks_status": listRes.Status,
		})
		return
	}
	stackID := oidFromMap(stack)
	info := childMap(stack, "info")
	serverID := strVal(info["server_id"])
	if serverID == "" {
		serverID = strings.TrimSpace(strVal(payload["server_id"]))
	}
	if serverID == "" {
		writeJSON(w, http.StatusUnprocessableEntity, errorEnvelope("server_id não localizado na stack", nil))
		return
	}
	_, _, repoPath := repoParts(project)

	updateParams := map[string]any{"id": stackID, "config": stackConfig(serverID, repoPath, "main", commit)}
	update := s.komodo.Call(ctx, komodo.Write, "UpdateStack", updateParams)
	pull := s.komodo.Call(ctx, komodo.Execute, "PullStack", map[string]any{"stack": stackID})
	deploy := s.komodo.Call(ctx, komodo.Execute, "DeployStack", map[string]any{"stack": stackID})

	ok := update.OK && pull.OK && deploy.OK
	message := "Rollback por commit enviado ao Komodo."
	result := map[string]any{
		"ok":         ok,
		"project":    project,
		"tenant":     tenant,
		"actor":      actor,
		"action":     "rollback-commit",
		"commit":     commit,
		"stack_id":   stackID,
		"stack_name": stackName,
		"update":     v131Envelope(update, komodo.Write, "UpdateStack", updateParams),
		"pull":       v131Envelope(pull, komodo.Execute, "PullStack", map[string]any{"stack": stackID}),
		"deploy":     v131Envelope(deploy, komodo.Execute, "DeployStack", map[string]any{"stack": stackID}),
		"message":    message,
	}
	status := "failed"
	if ok {
		status = "ok"
	}
	result["audit"] = s.writeAudit(ctx, state.Deployment{
		Project: project, Tenant: tenant, Actor: actor, Action: "rollback-commit",
		Status: status, Message: message, StackID: stackID, StackName: stackName,
	}, payload, result)

	code := http.StatusOK
	if !ok {
		code = http.StatusUnprocessableEntity
	}
	writeJSON(w, code, result)
}

// ---------------------------------------------------------------------------
// v52 rollback-branch / return-main (cloudif-komodo-agent.py:1719-1883)
// ---------------------------------------------------------------------------

func (s *Server) ensureRollbackBranch(ctx context.Context, project, commit string) map[string]any {
	_, repoName, _ := repoParts(project)
	branch := "cloudif-rollback/" + state.NormalizeProject(project)
	if s.forgejo == nil || !s.cfg.Forgejo.Token.Configured() {
		return map[string]any{
			"ok":     false,
			"branch": branch,
			"mode":   "not_attempted",
			"error":  "forgejo_token_not_configured",
		}
	}
	get := s.forgejo.Branch(ctx, "cloudif", repoName, branch)
	if get.OK {
		patch := s.forgejo.PatchRef(ctx, "cloudif", repoName, branch, commit)
		if !patch.OK {
			del := s.forgejo.DeleteBranch(ctx, "cloudif", repoName, branch)
			create := s.forgejo.CreateBranch(ctx, "cloudif", repoName, branch, commit)
			return map[string]any{
				"ok":     create.OK,
				"branch": branch,
				"mode":   "delete_create",
				"get":    get,
				"patch":  patch,
				"delete": del,
				"create": create,
			}
		}
		return map[string]any{
			"ok":     true,
			"branch": branch,
			"mode":   "patch_ref",
			"get":    get,
			"patch":  patch,
		}
	}
	create := s.forgejo.CreateBranch(ctx, "cloudif", repoName, branch, commit)
	return map[string]any{
		"ok":     create.OK,
		"branch": branch,
		"mode":   "create",
		"get":    get,
		"create": create,
	}
}

// stackUpdateAndDeploy ports v52_stack_update_and_deploy.
func (s *Server) stackUpdateAndDeploy(ctx context.Context, project, branch, actor, tenant, action string) map[string]any {
	stackName := resourceName(state.NormalizeProject(project))
	_, _, repoPath := repoParts(project)

	stack, _ := s.listStackByName(ctx, stackName)
	if stack == nil {
		return map[string]any{"ok": false, "error": "stack_not_found", "stack_name": stackName}
	}
	stackID := oidFromMap(stack)
	serverID := strVal(childMap(stack, "info")["server_id"])
	if serverID == "" {
		return map[string]any{"ok": false, "error": "server_id_not_found", "stack_name": stackName}
	}

	updateParams := map[string]any{"id": stackID, "config": stackConfig(serverID, repoPath, branch, "")}
	update := s.komodo.Call(ctx, komodo.Write, "UpdateStack", updateParams)
	pull := s.komodo.Call(ctx, komodo.Execute, "PullStack", map[string]any{"stack": stackID})
	deploy := s.komodo.Call(ctx, komodo.Execute, "DeployStack", map[string]any{"stack": stackID})

	ok := update.OK && pull.OK && deploy.OK
	message := "Stack atualizada para branch e deploy enviado."
	result := map[string]any{
		"ok":         ok,
		"project":    project,
		"tenant":     tenant,
		"actor":      actor,
		"action":     action,
		"branch":     branch,
		"stack_id":   stackID,
		"stack_name": stackName,
		"update":     v131Envelope(update, komodo.Write, "UpdateStack", updateParams),
		"pull":       v131Envelope(pull, komodo.Execute, "PullStack", map[string]any{"stack": stackID}),
		"deploy":     v131Envelope(deploy, komodo.Execute, "DeployStack", map[string]any{"stack": stackID}),
		"message":    message,
	}
	status := "failed"
	if ok {
		status = "ok"
	}
	result["audit"] = s.writeAudit(ctx, state.Deployment{
		Project: project, Tenant: tenant, Actor: actor, Action: action,
		Status: status, Message: message, StackID: stackID, StackName: stackName,
	}, map[string]any{"project": project, "tenant": tenant, "actor": actor, "branch": branch}, result)
	return result
}

func (s *Server) handleRollbackBranch(w http.ResponseWriter, r *http.Request) {
	if !s.komodoReady(w) {
		return
	}
	payload, err := readJSONObject(w, r, s.cfg.Limits.MaxBody)
	if err != nil {
		writeBodyError(w, err)
		return
	}
	ctx := r.Context()
	project := strings.TrimSpace(strVal(payload["project"]))
	tenant := strVal(payload["tenant"])
	actor := strVal(payload["actor"])
	if actor == "" {
		actor = "portal"
	}
	commit := strings.TrimSpace(pick(payload, "commit", "sha"))

	if project == "" {
		writeJSON(w, http.StatusBadRequest, errorEnvelope("project obrigatório", nil))
		return
	}
	if len(commit) < 7 {
		writeJSON(w, http.StatusBadRequest, errorEnvelope("commit obrigatório", nil))
		return
	}

	branchResult := s.ensureRollbackBranch(ctx, project, commit)
	if branchResult["ok"] != true {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
			"ok":            false,
			"error":         "rollback_branch_failed",
			"branch_result": branchResult,
		})
		return
	}
	branch, _ := branchResult["branch"].(string)
	result := s.stackUpdateAndDeploy(ctx, project, branch, actor, tenant, "rollback-branch")
	result["commit"] = commit
	result["branch_result"] = branchResult
	code := http.StatusOK
	if result["ok"] != true {
		code = http.StatusUnprocessableEntity
	}
	writeJSON(w, code, result)
}

func (s *Server) handleReturnMain(w http.ResponseWriter, r *http.Request) {
	if !s.komodoReady(w) {
		return
	}
	payload, err := readJSONObject(w, r, s.cfg.Limits.MaxBody)
	if err != nil {
		writeBodyError(w, err)
		return
	}
	ctx := r.Context()
	project := strings.TrimSpace(strVal(payload["project"]))
	if project == "" {
		writeJSON(w, http.StatusBadRequest, errorEnvelope("project obrigatório", nil))
		return
	}
	actor := strVal(payload["actor"])
	if actor == "" {
		actor = "portal"
	}
	result := s.stackUpdateAndDeploy(ctx, project, "main", actor, strVal(payload["tenant"]), "return-main")
	code := http.StatusOK
	if result["ok"] != true {
		code = http.StatusUnprocessableEntity
	}
	writeJSON(w, code, result)
}

// ---------------------------------------------------------------------------
// v53c return-git-main (cloudif-komodo-agent.py:2177)
// ---------------------------------------------------------------------------

func (s *Server) handleReturnGitMain(w http.ResponseWriter, r *http.Request) {
	if !s.komodoReady(w) {
		return
	}
	payload, err := readJSONObject(w, r, s.cfg.Limits.MaxBody)
	if err != nil {
		writeBodyError(w, err)
		return
	}
	ctx := r.Context()
	project := strings.TrimSpace(strVal(payload["project"]))
	tenant := strVal(payload["tenant"])
	actor := strVal(payload["actor"])
	if actor == "" {
		actor = "portal"
	}
	if project == "" {
		writeJSON(w, http.StatusBadRequest, errorEnvelope("project obrigatório", nil))
		return
	}

	stackName := resourceName(state.NormalizeProject(project))
	_, _, repoPath := repoParts(project)

	stack, listRes := s.listStackByName(ctx, stackName)
	if stack == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{
			"ok":      false,
			"project": project,
			"locate": map[string]any{
				"ok":         false,
				"error":      "stack_not_found",
				"stack_name": stackName,
				"stacks":     v131Envelope(listRes, komodo.Read, "ListStacks", map[string]any{}),
			},
		})
		return
	}
	stackID := oidFromMap(stack)
	serverID := strVal(childMap(stack, "info")["server_id"])
	if stackID == "" || serverID == "" {
		writeJSON(w, http.StatusNotFound, map[string]any{
			"ok":      false,
			"project": project,
			"locate": map[string]any{
				"ok":    false,
				"error": "stack_id_or_server_id_empty",
				"stack": stack,
			},
		})
		return
	}

	repo, _ := s.listRepoByName(ctx, stackName)
	repoID := ""
	if repo != nil {
		repoID = oidFromMap(repo)
	}
	var pullRepo map[string]any
	if repoID != "" {
		res := s.komodo.Call(ctx, komodo.Execute, "PullRepo", map[string]any{"repo": repoID})
		pullRepo = v131Envelope(res, komodo.Execute, "PullRepo", map[string]any{"repo": repoID})
	}

	cfg := stackConfig(serverID, repoPath, "main", "")
	cfg["files_on_host"] = false
	cfg["file_contents"] = ""
	updateParams := map[string]any{"id": stackID, "config": cfg}
	update := s.komodo.Call(ctx, komodo.Write, "UpdateStack", updateParams)
	pull := s.komodo.Call(ctx, komodo.Execute, "PullStack", map[string]any{"stack": stackID})
	deploy := s.komodo.Call(ctx, komodo.Execute, "DeployStack", map[string]any{"stack": stackID})

	ok := update.OK && pull.OK && deploy.OK
	message := "Stack restaurada para Git main e deploy enviado."
	result := map[string]any{
		"ok":         ok,
		"project":    project,
		"tenant":     tenant,
		"actor":      actor,
		"action":     "return-git-main",
		"stack_id":   stackID,
		"stack_name": stackName,
		"repo_id":    repoID,
		"pull_repo":  pullRepo,
		"update":     v131Envelope(update, komodo.Write, "UpdateStack", updateParams),
		"pull_stack": v131Envelope(pull, komodo.Execute, "PullStack", map[string]any{"stack": stackID}),
		"deploy":     v131Envelope(deploy, komodo.Execute, "DeployStack", map[string]any{"stack": stackID}),
		"message":    message,
	}
	status := "failed"
	if ok {
		status = "ok"
	}
	result["audit"] = s.writeAudit(ctx, state.Deployment{
		Project: project, Tenant: tenant, Actor: actor, Action: "return-git-main",
		Status: status, Message: message, StackID: stackID, StackName: stackName, RepoID: repoID,
	}, payload, result)

	code := http.StatusOK
	if !ok {
		code = http.StatusUnprocessableEntity
	}
	writeJSON(w, code, result)
}

// ---------------------------------------------------------------------------
// /komodo/stack/http-smoke (cloudif-komodo-agent.py:3519)
// ---------------------------------------------------------------------------

const smokeMaxBody = 2 * 1024 * 1024

func (s *Server) smokeTarget(project string) (string, bool) {
	target, ok := s.smokeTargets[project]
	return target, ok
}

func (s *Server) handleStackHTTPSmoke(w http.ResponseWriter, r *http.Request) {
	payload, err := readJSONObject(w, r, s.cfg.Limits.MaxBody)
	if err != nil {
		writeBodyError(w, err)
		return
	}
	if len(payload) != 1 {
		writeJSON(w, http.StatusBadRequest, errorEnvelope("invalid_request", nil))
		return
	}
	project, ok := payload["project"]
	if !ok {
		writeJSON(w, http.StatusBadRequest, errorEnvelope("invalid_request", nil))
		return
	}
	projectName := strings.TrimSpace(strVal(project))
	target, allowed := s.smokeTarget(projectName)
	if !allowed {
		writeJSON(w, http.StatusNotFound, errorEnvelope("project_not_allowed", nil))
		return
	}

	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, target, nil)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, errorEnvelope("http_smoke_failed", map[string]any{"error_type": "invalid_target"}))
		return
	}
	req.Header.Set("User-Agent", "CloudIF-Komodo-Local-Smoke/1.0")
	req.Header.Set("Accept", "text/html")

	client := s.smokeClient
	if client == nil {
		client = &http.Client{Timeout: 8 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, errorEnvelope("http_smoke_failed", map[string]any{
			"error_type": classifySmokeError(err),
		}))
		return
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, smokeMaxBody+1))
	if err != nil {
		writeJSON(w, http.StatusBadGateway, errorEnvelope("http_smoke_failed", map[string]any{"error_type": "read_failed"}))
		return
	}
	if len(raw) > smokeMaxBody {
		writeJSON(w, http.StatusBadGateway, errorEnvelope("body_too_large", nil))
		return
	}
	// urllib raises HTTPError for >=400, so the legacy handler never produced a
	// result body for those statuses. Preserve that failure mode.
	if resp.StatusCode >= 400 {
		writeJSON(w, http.StatusBadGateway, errorEnvelope("http_smoke_failed", map[string]any{
			"error_type":      "http_error",
			"upstream_status": resp.StatusCode,
		}))
		return
	}
	ctype := resp.Header.Get("Content-Type")
	body := strings.ToLower(string(raw))
	sum := sha256.Sum256(raw)
	html := strings.Contains(body, "<html")
	ok = resp.StatusCode == http.StatusOK &&
		strings.HasPrefix(strings.ToLower(ctype), "text/html") &&
		len(raw) >= 32 && html

	result := map[string]any{
		"ok":           ok,
		"project":      projectName,
		"status":       resp.StatusCode,
		"content_type": ctype,
		"size":         len(raw),
		"sha256":       hex.EncodeToString(sum[:]),
		"html":         html,
		"target":       "fixed-local",
		"checked_at":   state.Now(),
	}
	code := http.StatusOK
	if !ok {
		code = http.StatusBadGateway
	}
	writeJSON(w, code, result)
}

func classifySmokeError(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}
	if errors.Is(err, context.Canceled) {
		return "canceled"
	}
	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "connection refused"):
		return "connection_refused"
	case strings.Contains(msg, "no such host"):
		return "dns_failure"
	case strings.Contains(msg, "redirect"):
		return "redirect_refused"
	case strings.Contains(msg, "tls"), strings.Contains(msg, "certificate"):
		return "tls_failure"
	default:
		return "transport_error"
	}
}
