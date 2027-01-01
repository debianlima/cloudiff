package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"cloudiff.local/agents/komodo-agent/internal/config"
	"cloudiff.local/agents/komodo-agent/internal/forgejo"
	"cloudiff.local/agents/komodo-agent/internal/state"
)

// noIntegrationStore simulates a backend that can hold audit rows but cannot
// serve project bindings (the JSONL fallback).
type noIntegrationStore struct {
	state.Store
}

func (n noIntegrationStore) Mode() string { return "jsonl" }

func (n noIntegrationStore) GetIntegration(context.Context, string) (state.Integration, error) {
	return state.Integration{}, state.ErrUnsupported
}

func seedDemoIntegration(env *testEnv) {
	env.store.SeedIntegration(state.Integration{
		Project: "demo", Tenant: "t1", StackID: testStackID, StackName: "cloudif-demo",
		RepoID: testRepoID, RepoName: "cloudif-demo", Status: "ready",
	})
}

func TestStackActionsExecuteKomodoAndAudit(t *testing.T) {
	env := newTestEnv(t, nil)
	seedDemoIntegration(env)

	cases := []struct{ action, op string }{
		{"start", "StartStack"},
		{"stop", "StopStack"},
		{"restart", "RestartStack"},
		{"deploy-if-changed", "DeployStackIfChanged"},
	}
	for _, tc := range cases {
		t.Run(tc.action, func(t *testing.T) {
			rec := env.do(http.MethodPost, "/komodo/stack/"+tc.action,
				`{"project":"demo","tenant":"t1","actor":"ops","public_number":7}`, agentAuth())
			if rec.Code != http.StatusOK {
				t.Fatalf("%s = %d body=%s", tc.action, rec.Code, rec.Body)
			}
			body := decodeBody(t, rec)
			if body["ok"] != true || body["action"] != tc.action || body["stack_id"] != testStackID {
				t.Fatalf("body = %#v", body)
			}
			if body["tenant"] != "t1" || body["actor"] != "ops" {
				t.Fatalf("tenant/actor = %#v", body)
			}
			attempts, _ := body["attempts"].([]any)
			if len(attempts) != 1 {
				t.Fatalf("attempts = %#v", attempts)
			}
			first, _ := attempts[0].(map[string]any)
			if first["op"] != tc.op {
				t.Fatalf("op = %v", first["op"])
			}
			params, _ := first["params"].(map[string]any)
			if params["stack"] != testStackID {
				t.Fatalf("params = %#v", params)
			}
			resp, _ := first["response"].(map[string]any)
			if resp["ok"] != true {
				t.Fatalf("response = %#v", resp)
			}
			audit, _ := body["audit"].(map[string]any)
			if audit["ok"] != true || audit["id"] == nil {
				t.Fatalf("audit = %#v", audit)
			}
		})
	}

	rows, err := env.store.ListDeployments(context.Background(), "demo", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != len(cases) {
		t.Fatalf("audit rows = %d, want %d", len(rows), len(cases))
	}
	if rows[0].Action != "deploy-if-changed" || rows[0].Status != "ok" {
		t.Fatalf("newest audit row = %#v", rows[0])
	}
	if rows[0].RequestJSON == "" || rows[0].ResponseJSON == "" {
		t.Fatalf("audit payloads missing: %#v", rows[0])
	}
}

func TestStackActionFailedCallIsExplicit(t *testing.T) {
	env := newTestEnv(t, nil)
	seedDemoIntegration(env)
	env.komodo.mu.Lock()
	env.komodo.override = func(op string, params map[string]any) (int, string) {
		if op == "StartStack" {
			return http.StatusInternalServerError, `{"error":"boom"}`
		}
		return http.StatusOK, defaultKomodoResponse(op)
	}
	env.komodo.mu.Unlock()

	rec := env.do(http.MethodPost, "/komodo/stack/start", `{"project":"demo"}`, agentAuth())
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body)
	}
	body := decodeBody(t, rec)
	if body["ok"] != false {
		t.Fatalf("body = %#v", body)
	}
	attempts, _ := body["attempts"].([]any)
	if len(attempts) != 4 {
		t.Fatalf("attempts = %d, want 4 legacy parameter shapes", len(attempts))
	}
	audit, _ := body["audit"].(map[string]any)
	if audit["ok"] != true {
		t.Fatalf("audit should record the failed action: %#v", audit)
	}
}

func TestStackActionWithoutIntegrationIs422(t *testing.T) {
	env := newTestEnv(t, nil)
	rec := env.do(http.MethodPost, "/komodo/stack/restart", `{"project":"ghost"}`, agentAuth())
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body)
	}
	body := decodeBody(t, rec)
	if body["ok"] != false || body["stage"] != "integration" || body["project"] != "ghost" {
		t.Fatalf("body = %#v", body)
	}
	if !strings.Contains(strVal(body["message"]), "não integrado") {
		t.Fatalf("message = %v", body["message"])
	}
	if env.komodo.callCount() != 0 {
		t.Fatalf("Komodo must not be called for an absent integration: %v", env.komodo.callCount())
	}
}

func TestStackActionBackendWithoutIntegrationsIs503(t *testing.T) {
	env := newTestEnv(t, nil)
	env.api.store = noIntegrationStore{Store: env.store}
	rec := env.do(http.MethodPost, "/komodo/stack/start", `{"project":"demo"}`, agentAuth())
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body)
	}
	body := decodeBody(t, rec)
	if body["error"] != "integration_store_unavailable" || body["mode"] != "jsonl" {
		t.Fatalf("body = %#v", body)
	}
	if env.komodo.callCount() != 0 {
		t.Fatal("Komodo must not be called when the binding store cannot answer")
	}
}

func TestStackRollbackIsExplicitAndAudited(t *testing.T) {
	env := newTestEnv(t, nil)
	seedDemoIntegration(env)
	rec := env.do(http.MethodPost, "/komodo/stack/rollback", `{"project":"demo"}`, agentAuth())
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body)
	}
	body := decodeBody(t, rec)
	if body["ok"] != false || !strings.Contains(strVal(body["message"]), "Rollback direto ainda não existe") {
		t.Fatalf("body = %#v", body)
	}
	attempts, _ := body["attempts"].([]any)
	if len(attempts) != 0 {
		t.Fatalf("attempts = %#v", attempts)
	}
	if env.komodo.called("DeployStack") || env.komodo.called("PullStack") {
		t.Fatal("rollback must not issue a Komodo call")
	}
	rows, _ := env.store.ListDeployments(context.Background(), "demo", 10)
	if len(rows) != 1 || rows[0].Action != "rollback" || rows[0].Status != "failed" {
		t.Fatalf("audit rows = %#v", rows)
	}
}

func TestStackPullDeployV131(t *testing.T) {
	env := newTestEnv(t, nil)

	rec := env.do(http.MethodPost, "/komodo/stack/pull", `{}`, agentAuth())
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("empty pull = %d body=%s", rec.Code, rec.Body)
	}
	if decodeBody(t, rec)["error"] != "Informe stack_id ou project/project_slug/slug." {
		t.Fatalf("body = %s", rec.Body)
	}

	rec = env.do(http.MethodPost, "/komodo/stack/pull", `{"project":"demo"}`, agentAuth())
	if rec.Code != http.StatusOK {
		t.Fatalf("pull = %d body=%s", rec.Code, rec.Body)
	}
	body := decodeBody(t, rec)
	if body["ok"] != true || body["operation"] != "PullStack" || body["project"] != "demo" {
		t.Fatalf("body = %#v", body)
	}
	result, _ := body["result"].(map[string]any)
	params, _ := result["params"].(map[string]any)
	if params["stack"] != testStackID || result["type"] != "PullStack" || result["kind"] != "execute" {
		t.Fatalf("result = %#v", result)
	}

	rec = env.do(http.MethodPost, "/komodo/stack/deploy", `{"stack_id":"`+testStackID+`"}`, agentAuth())
	if rec.Code != http.StatusOK {
		t.Fatalf("deploy = %d body=%s", rec.Code, rec.Body)
	}
	body = decodeBody(t, rec)
	if body["operation"] != "DeployStack" || body["project"] != "(por stack_id)" {
		t.Fatalf("body = %#v", body)
	}

	// Unknown project: the legacy 404 carries the lookup attempts.
	env.komodo.mu.Lock()
	env.komodo.override = func(op string, params map[string]any) (int, string) {
		switch op {
		case "GetStack":
			return http.StatusNotFound, `{"error":"not found"}`
		case "ListStacks":
			return http.StatusOK, `[]`
		default:
			return http.StatusOK, defaultKomodoResponse(op)
		}
	}
	env.komodo.mu.Unlock()
	rec = env.do(http.MethodPost, "/komodo/stack/pull", `{"project":"ghost"}`, agentAuth())
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown stack = %d body=%s", rec.Code, rec.Body)
	}
	body = decodeBody(t, rec)
	attempts, _ := body["attempts"].([]any)
	if body["error"] != "stack não encontrada." || len(attempts) == 0 {
		t.Fatalf("body = %#v", body)
	}

	// Komodo execute failure is a 500 with result.ok=false, never a fake 200.
	env.komodo.mu.Lock()
	env.komodo.override = func(op string, params map[string]any) (int, string) {
		if op == "PullStack" {
			return http.StatusInternalServerError, `{"error":"pull failed"}`
		}
		return http.StatusOK, defaultKomodoResponse(op)
	}
	env.komodo.mu.Unlock()
	rec = env.do(http.MethodPost, "/komodo/stack/pull", `{"project":"demo"}`, agentAuth())
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("pull failure = %d body=%s", rec.Code, rec.Body)
	}
	body = decodeBody(t, rec)
	result, _ = body["result"].(map[string]any)
	if body["ok"] != false || result["ok"] != false {
		t.Fatalf("body = %#v", body)
	}
}

func TestStackActionsRequireTokenInCompatMode(t *testing.T) {
	env := newTestEnv(t, func(c *config.Config) {
		c.AuthMode = config.AuthCompat
		c.AgentToken = ""
	})
	seedDemoIntegration(env)
	rec := env.do(http.MethodPost, "/komodo/stack/start", `{"project":"demo"}`, nil)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("compat mutating start = %d body=%s", rec.Code, rec.Body)
	}
	if decodeBody(t, rec)["error"] != "auth_not_configured" {
		t.Fatalf("body = %s", rec.Body)
	}
}

func TestStackHTTPSmoke(t *testing.T) {
	var htmlSrv *httptest.Server
	htmlSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, "<html><body>cloudif smoke ok</body></html>")
	}))
	defer htmlSrv.Close()

	plainSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = io.WriteString(w, "not html at all, just a long plain text body")
	}))
	defer plainSrv.Close()

	errorSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, "boom")
	}))
	defer errorSrv.Close()

	env := newTestEnv(t, nil)
	env.api.smokeTargets = map[string]string{
		"demo":  htmlSrv.URL + "/",
		"plain": plainSrv.URL + "/",
		"error": errorSrv.URL + "/",
	}
	pubAuth := map[string]string{"X-CloudIF-Token": "pub-token"}

	rec := env.do(http.MethodPost, "/komodo/stack/http-smoke", `{"project":"demo"}`, pubAuth)
	if rec.Code != http.StatusOK {
		t.Fatalf("smoke = %d body=%s", rec.Code, rec.Body)
	}
	body := decodeBody(t, rec)
	if body["ok"] != true || body["html"] != true || body["target"] != "fixed-local" {
		t.Fatalf("body = %#v", body)
	}
	if len(strVal(body["sha256"])) != 64 || body["status"] != float64(200) {
		t.Fatalf("body = %#v", body)
	}

	if rec := env.do(http.MethodPost, "/komodo/stack/http-smoke", `{"project":"demo"}`, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("no token = %d", rec.Code)
	}
	if rec := env.do(http.MethodPost, "/komodo/stack/http-smoke", `{"project":"demo","url":"http://evil"}`, pubAuth); rec.Code != http.StatusBadRequest {
		t.Fatalf("extra key = %d body=%s", rec.Code, rec.Body)
	}
	if rec := env.do(http.MethodPost, "/komodo/stack/http-smoke", `{"project":"nope"}`, pubAuth); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown project = %d body=%s", rec.Code, rec.Body)
	}
	rec = env.do(http.MethodPost, "/komodo/stack/http-smoke", `{"project":"plain"}`, pubAuth)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("plain = %d body=%s", rec.Code, rec.Body)
	}
	if decodeBody(t, rec)["html"] != false {
		t.Fatalf("plain body = %s", rec.Body)
	}
	rec = env.do(http.MethodPost, "/komodo/stack/http-smoke", `{"project":"error"}`, pubAuth)
	if rec.Code != http.StatusBadGateway || decodeBody(t, rec)["error_type"] != "http_error" {
		t.Fatalf("error target = %d body=%s", rec.Code, rec.Body)
	}

	// Cross-host redirects must be refused (SSRF hardening).
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "<html><body>elsewhere</body></html>")
	}))
	defer other.Close()
	redir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/", http.StatusFound)
	}))
	defer redir.Close()
	env.api.smokeTargets["redir"] = redir.URL + "/"
	rec = env.do(http.MethodPost, "/komodo/stack/http-smoke", `{"project":"redir"}`, pubAuth)
	if rec.Code != http.StatusBadGateway || decodeBody(t, rec)["error_type"] != "redirect_refused" {
		t.Fatalf("redirect = %d body=%s", rec.Code, rec.Body)
	}
}

func TestRollbackCommitUpdatesStack(t *testing.T) {
	env := newTestEnv(t, nil)
	rec := env.do(http.MethodPost, "/komodo/stack/rollback-commit",
		`{"project":"demo","commit":"abcdef1","tenant":"t1","actor":"ops"}`, agentAuth())
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body)
	}
	body := decodeBody(t, rec)
	if body["ok"] != true || body["action"] != "rollback-commit" || body["commit"] != "abcdef1" {
		t.Fatalf("body = %#v", body)
	}
	updates := env.komodo.paramsFor("UpdateStack")
	if len(updates) != 1 {
		t.Fatalf("UpdateStack calls = %d", len(updates))
	}
	cfg, _ := updates[0]["config"].(map[string]any)
	if cfg["commit"] != "abcdef1" || cfg["branch"] != "main" || cfg["repo"] != "cloudif/cloudif-demo" {
		t.Fatalf("config = %#v", cfg)
	}
	if cfg["git_account"] != "cloudif-bot" || cfg["reclone"] != true {
		t.Fatalf("config = %#v", cfg)
	}
	if !env.komodo.called("PullStack") || !env.komodo.called("DeployStack") {
		t.Fatal("rollback-commit must pull and deploy the stack")
	}
	rows, _ := env.store.ListDeployments(context.Background(), "demo", 5)
	if len(rows) != 1 || rows[0].Action != "rollback-commit" {
		t.Fatalf("rows = %#v", rows)
	}

	if rec := env.do(http.MethodPost, "/komodo/stack/rollback-commit", `{"commit":"abcdef1"}`, agentAuth()); rec.Code != http.StatusBadRequest {
		t.Fatalf("missing project = %d", rec.Code)
	}
	if rec := env.do(http.MethodPost, "/komodo/stack/rollback-commit", `{"project":"demo","commit":"abc"}`, agentAuth()); rec.Code != http.StatusBadRequest {
		t.Fatalf("short commit = %d", rec.Code)
	}
}

func TestRollbackCommitStackNotFound(t *testing.T) {
	env := newTestEnv(t, nil)
	env.komodo.mu.Lock()
	env.komodo.override = func(op string, params map[string]any) (int, string) {
		if op == "ListStacks" {
			return http.StatusOK, `[]`
		}
		return http.StatusOK, defaultKomodoResponse(op)
	}
	env.komodo.mu.Unlock()
	rec := env.do(http.MethodPost, "/komodo/stack/rollback-commit", `{"project":"demo","commit":"abcdef1"}`, agentAuth())
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body)
	}
	body := decodeBody(t, rec)
	if body["error"] != "stack_not_found" || body["stack_name"] != "cloudif-demo" {
		t.Fatalf("body = %#v", body)
	}
}

func TestReturnMainUpdatesBranch(t *testing.T) {
	env := newTestEnv(t, nil)
	rec := env.do(http.MethodPost, "/komodo/stack/return-main", `{"project":"demo","actor":"ops"}`, agentAuth())
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body)
	}
	body := decodeBody(t, rec)
	if body["ok"] != true || body["action"] != "return-main" || body["branch"] != "main" {
		t.Fatalf("body = %#v", body)
	}
	updates := env.komodo.paramsFor("UpdateStack")
	cfg, _ := updates[0]["config"].(map[string]any)
	if cfg["branch"] != "main" || cfg["commit"] != "" {
		t.Fatalf("config = %#v", cfg)
	}
}

func TestReturnGitMainPullsRepoAndResetsStack(t *testing.T) {
	env := newTestEnv(t, nil)
	rec := env.do(http.MethodPost, "/komodo/stack/return-git-main", `{"project":"demo"}`, agentAuth())
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body)
	}
	body := decodeBody(t, rec)
	if body["ok"] != true || body["repo_id"] != testRepoID || body["action"] != "return-git-main" {
		t.Fatalf("body = %#v", body)
	}
	if !env.komodo.called("PullRepo") || !env.komodo.called("PullStack") || !env.komodo.called("DeployStack") {
		t.Fatalf("calls = %v", env.komodo.calls)
	}
	updates := env.komodo.paramsFor("UpdateStack")
	cfg, _ := updates[0]["config"].(map[string]any)
	if cfg["branch"] != "main" || cfg["files_on_host"] != false || cfg["file_contents"] != "" {
		t.Fatalf("config = %#v", cfg)
	}
	if body["pull_repo"] == nil {
		t.Fatal("pull_repo envelope missing")
	}
}

func TestReturnGitMainStackNotFound(t *testing.T) {
	env := newTestEnv(t, nil)
	env.komodo.mu.Lock()
	env.komodo.override = func(op string, params map[string]any) (int, string) {
		if op == "ListStacks" {
			return http.StatusOK, `[]`
		}
		return http.StatusOK, defaultKomodoResponse(op)
	}
	env.komodo.mu.Unlock()
	rec := env.do(http.MethodPost, "/komodo/stack/return-git-main", `{"project":"demo"}`, agentAuth())
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body)
	}
	locate, _ := decodeBody(t, rec)["locate"].(map[string]any)
	if locate["error"] != "stack_not_found" {
		t.Fatalf("locate = %#v", locate)
	}
}

// forgejoWriteStub records the branch calls made by rollback-branch.
type forgejoWriteStub struct {
	mu      sync.Mutex
	calls   []string
	paths   []string
	bodies  []string
	auth    string
	respond func(method, path string) (int, string)
}

func (f *forgejoWriteStub) handler(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	f.calls = append(f.calls, r.Method)
	f.paths = append(f.paths, r.URL.EscapedPath())
	f.bodies = append(f.bodies, string(raw))
	f.auth = r.Header.Get("Authorization")
	respond := f.respond
	f.mu.Unlock()
	if respond != nil {
		status, body := respond(r.Method, r.URL.EscapedPath())
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, `{}`)
}

func (f *forgejoWriteStub) snapshot() ([]string, []string, []string, string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...), append([]string(nil), f.paths...),
		append([]string(nil), f.bodies...), f.auth
}

func newForgejoWriteEnv(t *testing.T, respond func(method, path string) (int, string)) (*testEnv, *forgejoWriteStub) {
	t.Helper()
	env := newTestEnv(t, nil)
	stub := &forgejoWriteStub{respond: respond}
	srv := httptest.NewServer(http.HandlerFunc(stub.handler))
	t.Cleanup(srv.Close)
	env.cfg.Forgejo.URL = srv.URL
	env.cfg.Forgejo.Token = "forgejo-write-token"
	env.api.forgejo = forgejo.New(env.cfg.Forgejo, nil)
	return env, stub
}

func TestRollbackBranchCreatesBranchAndDeploys(t *testing.T) {
	env, stub := newForgejoWriteEnv(t, func(method, path string) (int, string) {
		if method == http.MethodGet {
			return http.StatusNotFound, `{"message":"not found"}`
		}
		return http.StatusCreated, `{"name":"cloudif-rollback/demo"}`
	})

	rec := env.do(http.MethodPost, "/komodo/stack/rollback-branch",
		`{"project":"demo","commit":"abcdef1","tenant":"t1","actor":"ops"}`, agentAuth())
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body)
	}
	body := decodeBody(t, rec)
	if body["ok"] != true || body["action"] != "rollback-branch" {
		t.Fatalf("body = %#v", body)
	}
	branchResult, _ := body["branch_result"].(map[string]any)
	if branchResult["mode"] != "create" || branchResult["branch"] != "cloudif-rollback/demo" {
		t.Fatalf("branch_result = %#v", branchResult)
	}
	updates := env.komodo.paramsFor("UpdateStack")
	cfg, _ := updates[0]["config"].(map[string]any)
	if cfg["branch"] != "cloudif-rollback/demo" {
		t.Fatalf("config = %#v", cfg)
	}

	methods, paths, bodies, auth := stub.snapshot()
	if len(methods) != 2 || methods[0] != http.MethodGet || methods[1] != http.MethodPost {
		t.Fatalf("forgejo calls = %v", methods)
	}
	if !strings.Contains(paths[1], "/api/v1/repos/cloudif/cloudif-demo/branches") {
		t.Fatalf("path = %s", paths[1])
	}
	var create map[string]any
	if err := json.Unmarshal([]byte(bodies[1]), &create); err != nil {
		t.Fatal(err)
	}
	if create["new_branch_name"] != "cloudif-rollback/demo" || create["old_ref_name"] != "abcdef1" {
		t.Fatalf("body = %#v", create)
	}
	if auth != "token forgejo-write-token" {
		t.Fatalf("auth = %q", auth)
	}
}

func TestRollbackBranchPatchesExistingRef(t *testing.T) {
	env, stub := newForgejoWriteEnv(t, func(method, path string) (int, string) {
		if method == http.MethodGet {
			return http.StatusOK, `{"name":"cloudif-rollback/demo"}`
		}
		return http.StatusOK, `{"ref":"refs/heads/cloudif-rollback/demo"}`
	})
	rec := env.do(http.MethodPost, "/komodo/stack/rollback-branch", `{"project":"demo","commit":"abcdef1"}`, agentAuth())
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body)
	}
	branchResult, _ := decodeBody(t, rec)["branch_result"].(map[string]any)
	if branchResult["mode"] != "patch_ref" {
		t.Fatalf("branch_result = %#v", branchResult)
	}
	methods, paths, bodies, _ := stub.snapshot()
	if len(methods) != 2 || methods[1] != http.MethodPatch {
		t.Fatalf("methods = %v", methods)
	}
	decoded, err := url.PathUnescape(paths[1])
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(decoded, "/git/refs/heads/cloudif-rollback/demo") {
		t.Fatalf("patch path = %s", decoded)
	}
	var patch map[string]any
	if err := json.Unmarshal([]byte(bodies[1]), &patch); err != nil {
		t.Fatal(err)
	}
	if patch["sha"] != "abcdef1" || patch["force"] != true {
		t.Fatalf("patch body = %#v", patch)
	}
}

func TestRollbackBranchWithoutForgejoTokenIsExplicit(t *testing.T) {
	env := newTestEnv(t, func(c *config.Config) {
		c.Forgejo.Token = ""
	})
	env.api.forgejo = forgejo.New(env.cfg.Forgejo, nil)
	rec := env.do(http.MethodPost, "/komodo/stack/rollback-branch", `{"project":"demo","commit":"abcdef1"}`, agentAuth())
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body)
	}
	body := decodeBody(t, rec)
	if body["error"] != "rollback_branch_failed" {
		t.Fatalf("body = %#v", body)
	}
	branchResult, _ := body["branch_result"].(map[string]any)
	if branchResult["error"] != "forgejo_token_not_configured" {
		t.Fatalf("branch_result = %#v", branchResult)
	}
	if env.komodo.callCount() != 0 {
		t.Fatal("Komodo must not be updated when the branch cannot be created")
	}
}
