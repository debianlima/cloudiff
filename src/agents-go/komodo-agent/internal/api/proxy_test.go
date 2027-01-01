package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"cloudiff.local/agents/komodo-agent/internal/config"
)

func execAuth() map[string]string { return map[string]string{"X-CloudIF-Executor-Token": "exec-token"} }

func depPath(suffix string) string {
	return "/cloudif/executor/v1/deployments/dep_" + suffix
}

func TestProxyKnownRouteRequiresExecutorToken(t *testing.T) {
	env := newTestEnv(t, nil)
	path := depPath(strings.Repeat("a", 24))
	if rec := env.do(http.MethodGet, path, "", nil); rec.Code != http.StatusForbidden {
		t.Fatalf("missing token = %d body=%s", rec.Code, rec.Body)
	}
	rec := env.do(http.MethodGet, path, "", map[string]string{"X-CloudIF-Executor-Token": "wrong"})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("wrong token = %d", rec.Code)
	}
	if rec := env.do(http.MethodGet, path, "", execAuth()); rec.Code != http.StatusOK {
		t.Fatalf("valid token = %d body=%s", rec.Code, rec.Body)
	}
}

func TestProxyUnknownPathIs404BeforeAuth(t *testing.T) {
	env := newTestEnv(t, nil)
	rec := env.do(http.MethodGet, "/cloudif/executor/v1/nope", "", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body)
	}
	body := decodeBody(t, rec)
	if body["error"] != "not_found" {
		t.Fatalf("body = %#v", body)
	}
}

func TestProxyGETDeploymentForwards(t *testing.T) {
	env := newTestEnv(t, nil)
	path := depPath(strings.Repeat("b", 24))
	rec := env.do(http.MethodGet, path, "", map[string]string{
		"X-CloudIF-Executor-Token": "exec-token",
		"X-Request-Id":             "trace-1",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body)
	}
	method, upath, query, auth, _, calls := env.upstream.snapshot()
	if calls != 1 || method != http.MethodGet || upath != "/v1/deployments/dep_"+strings.Repeat("b", 24) || query != "" {
		t.Fatalf("upstream = %s %s %q calls=%d", method, upath, query, calls)
	}
	if auth != "Bearer exec-token" {
		t.Fatalf("upstream auth = %q", auth)
	}
}

func TestProxyRuntimeStateQueryValidation(t *testing.T) {
	env := newTestEnv(t, nil)
	base := "/cloudif/executor/v1/projects/demo/runtime-state"
	// Invalid or expanded query is rejected before auth, like the legacy code.
	for _, q := range []string{"", "?environment=staging", "?environment=production&x=1", "?environment=production&environment=production"} {
		rec := env.do(http.MethodGet, base+q, "", nil)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("query %q = %d body=%s", q, rec.Code, rec.Body)
		}
	}
	rec := env.do(http.MethodGet, base+"?environment=production", "", execAuth())
	if rec.Code != http.StatusOK {
		t.Fatalf("valid = %d body=%s", rec.Code, rec.Body)
	}
	_, _, query, _, _, _ := env.upstream.snapshot()
	if query != "environment=production" {
		t.Fatalf("upstream query = %q", query)
	}
}

func TestProxyPOSTForwardsJSONObject(t *testing.T) {
	env := newTestEnv(t, nil)
	rec := env.do(http.MethodPost, "/cloudif/executor/v1/deployments",
		`{"project":"demo","nested":{"a":1}}`, execAuth())
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body)
	}
	method, path, _, auth, body, _ := env.upstream.snapshot()
	if method != http.MethodPost || path != "/v1/deployments" || auth != "Bearer exec-token" {
		t.Fatalf("upstream = %s %s %s", method, path, auth)
	}
	var sent map[string]any
	if err := json.Unmarshal([]byte(body), &sent); err != nil {
		t.Fatalf("body = %q", body)
	}
	if sent["project"] != "demo" {
		t.Fatalf("body = %#v", sent)
	}
}

func TestProxyPOSTValidation(t *testing.T) {
	env := newTestEnv(t, nil)
	if rec := env.do(http.MethodPost, "/cloudif/executor/v1/deployments", `{`, execAuth()); rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid json = %d", rec.Code)
	}
	if rec := env.do(http.MethodPost, "/cloudif/executor/v1/deployments", `[]`, execAuth()); rec.Code != http.StatusBadRequest {
		t.Fatalf("array = %d body=%s", rec.Code, rec.Body)
	}
	if rec := env.do(http.MethodPost, "/cloudif/executor/v1/deployments", `{"a":1} {"b":2}`, execAuth()); rec.Code != http.StatusBadRequest {
		t.Fatalf("trailing json = %d body=%s", rec.Code, rec.Body)
	}
	env.cfg.ExecutorProxy.MaxBody = 32
	big := `{"x":"` + strings.Repeat("a", 100) + `"}`
	if rec := env.do(http.MethodPost, "/cloudif/executor/v1/deployments", big, execAuth()); rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("too large = %d body=%s", rec.Code, rec.Body)
	}
}

func TestProxySecretContract(t *testing.T) {
	env := newTestEnv(t, nil)
	env.upstream.respond = func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"secretValuesIncluded":true}`))
	}
	rec := env.do(http.MethodGet, depPath(strings.Repeat("c", 24)), "", execAuth())
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body)
	}
	body := decodeBody(t, rec)
	if body["error"] != "executor_proxy_secret_contract_invalid" {
		t.Fatalf("body = %#v", body)
	}
}

func TestProxyUpstreamErrorPassthrough(t *testing.T) {
	env := newTestEnv(t, nil)
	env.upstream.respond = func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = w.Write([]byte(`{"ok":false,"error":"bad_request"}`))
	}
	rec := env.do(http.MethodPost, "/cloudif/executor/v1/compose-deployments/promote", `{}`, execAuth())
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body)
	}
	body := decodeBody(t, rec)
	if body["error"] != "bad_request" {
		t.Fatalf("body = %#v", body)
	}

	env.upstream.respond = func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`oops`))
	}
	rec = env.do(http.MethodPost, "/cloudif/executor/v1/compose-deployments/promote", `{}`, execAuth())
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("non-json status = %d", rec.Code)
	}
	body = decodeBody(t, rec)
	if body["error"] != "executor_request_failed" {
		t.Fatalf("body = %#v", body)
	}
}

func TestProxyUpstreamUnavailable(t *testing.T) {
	env := newTestEnv(t, nil)
	env.cfg.ExecutorProxy.Target = "http://127.0.0.1:1"
	rec := env.do(http.MethodGet, depPath(strings.Repeat("d", 24)), "", execAuth())
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body)
	}
	body := decodeBody(t, rec)
	if body["error"] != "executor_proxy_unavailable" {
		t.Fatalf("body = %#v", body)
	}
}

func TestProxyDELETE(t *testing.T) {
	env := newTestEnv(t, nil)
	rec := env.do(http.MethodDelete, "/cloudif/executor/v1/compose-snapshots/snap_"+strings.Repeat("e", 24), "", execAuth())
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body)
	}
	method, path, _, _, _, _ := env.upstream.snapshot()
	if method != http.MethodDelete || path != "/v1/compose-snapshots/snap_"+strings.Repeat("e", 24) {
		t.Fatalf("upstream = %s %s", method, path)
	}
}

func TestProxyRejectsQueryOnDeployment(t *testing.T) {
	env := newTestEnv(t, nil)
	rec := env.do(http.MethodGet, depPath(strings.Repeat("f", 24))+"?x=1", "", execAuth())
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body)
	}
}

func TestProxyMaxBodyConfigZeroFallsBack(t *testing.T) {
	// A zero MaxBody is a configuration error, but the handler must not panic.
	env := newTestEnv(t, func(c *config.Config) { c.ExecutorProxy.MaxBody = 0 })
	rec := env.do(http.MethodPost, "/cloudif/executor/v1/deployments", `{}`, execAuth())
	if rec.Code != http.StatusRequestEntityTooLarge && rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body)
	}
}

// TestProxyAllowlistIsFrozen pins the legacy executor allowlist. The map and the
// regexes are the only gate between the agent and the executor, so a path that
// silently disappears would only show up in production. The expectations are
// written out instead of derived from proxyPostRoutes on purpose.
func TestProxyAllowlistIsFrozen(t *testing.T) {
	postPaths := []string{
		"/v1/deployments",
		"/v1/preview-runtime-snapshots",
		"/v1/compose-snapshots/deploy",
		"/v1/compose-deployments/reconfigure",
		"/v1/compose-deployments/promote",
		"/v1/deployments/deactivate",
		"/v1/publication-bridges/deactivate",
		"/v1/compose-snapshots/rehydrate-historical",
		"/v1/compose-source-preview-bridge",
		"/v1/publication-bridges",
		"/v1/publication-bridges/activate",
	}
	if len(proxyPostRoutes) != len(postPaths) {
		t.Fatalf("proxyPostRoutes = %d entries, want %d", len(proxyPostRoutes), len(postPaths))
	}
	env := newTestEnv(t, nil)
	for _, p := range postPaths {
		if _, ok := proxyPostRoutes[p]; !ok {
			t.Fatalf("allowlist lost POST %s", p)
		}
		rec := env.do(http.MethodPost, "/cloudif/executor"+p, `{}`, execAuth())
		if rec.Code != http.StatusOK {
			t.Fatalf("POST %s = %d body=%s", p, rec.Code, rec.Body)
		}
		method, upath, _, _, _, _ := env.upstream.snapshot()
		if method != http.MethodPost || upath != p {
			t.Fatalf("POST %s forwarded as %s %s", p, method, upath)
		}
	}

	dep := "dep_" + strings.Repeat("a", 24)
	snap := "snap_" + strings.Repeat("b", 24)
	gets := []struct{ path, upstream string }{
		{"/cloudif/executor/v1/deployments/" + dep, "/v1/deployments/" + dep},
		{"/cloudif/executor/v1/projects/demo/runtime-state?environment=production", "/v1/projects/demo/runtime-state"},
		{"/cloudif/executor/v1/compose-sources/demo", "/v1/compose-sources/demo"},
		{"/cloudif/executor/v1/compose-snapshots/" + snap, "/v1/compose-snapshots/" + snap},
	}
	for _, g := range gets {
		rec := env.do(http.MethodGet, g.path, "", execAuth())
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d body=%s", g.path, rec.Code, rec.Body)
		}
		_, upath, _, _, _, _ := env.upstream.snapshot()
		if upath != g.upstream {
			t.Fatalf("GET %s forwarded to %s", g.path, upath)
		}
	}

	for _, p := range []string{
		"/cloudif/executor/v1/deployments/" + dep,
		"/cloudif/executor/v1/compose-snapshots/" + snap,
	} {
		rec := env.do(http.MethodDelete, p, "", execAuth())
		if rec.Code != http.StatusOK {
			t.Fatalf("DELETE %s = %d body=%s", p, rec.Code, rec.Body)
		}
		method, _, _, _, _, _ := env.upstream.snapshot()
		if method != http.MethodDelete {
			t.Fatalf("DELETE %s forwarded as %s", p, method)
		}
	}

	// Anything outside the catalog stays a 404 even with a valid token.
	for _, p := range []string{
		"/cloudif/executor/v1/deployments/deactivate-all",
		"/cloudif/executor/v1/publication-bridges/retire",
	} {
		if rec := env.do(http.MethodPost, p, `{}`, execAuth()); rec.Code != http.StatusNotFound {
			t.Fatalf("POST %s = %d, want 404", p, rec.Code)
		}
	}
}
