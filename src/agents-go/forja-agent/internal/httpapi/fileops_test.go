package httpapi

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"cloudiff.local/agents/forja-agent/internal/config"
)

func TestFileRoutesRequireToken(t *testing.T) {
	h := newHarness(t, nil)
	for _, route := range []struct{ method, path string }{
		{http.MethodGet, "/project/file/history?project_slug=demo"},
		{http.MethodGet, "/project/file/debug?project_slug=demo"},
		{http.MethodPost, "/project/file/commit"},
		{http.MethodPost, "/project/file/rollback"},
		{http.MethodPost, "/project/import-bundle"},
	} {
		rec := h.request(route.method, route.path, "", nil)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%s %s = %d; want 403", route.method, route.path, rec.Code)
		}
		if body := decode(t, rec); body["error"] != "invalid_token" {
			t.Fatalf("%s %s body = %v", route.method, route.path, body)
		}
	}
}

func TestFileHistoryRouteReturnsEmptyLedger(t *testing.T) {
	h := newHarness(t, nil)
	rec := h.request(http.MethodGet, "/project/file/history?project_slug=demo", "", authHeader())
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s", rec.Code, rec.Body.String())
	}
	body := decode(t, rec)
	if body["ok"] != true || body["project_slug"] != "demo" || body["path"] != "" {
		t.Fatalf("body = %v", body)
	}
	if events, ok := body["events"].([]any); !ok || len(events) != 0 {
		t.Fatalf("events = %v", body["events"])
	}
	if got := rec.Header().Get("Content-Type"); got != "application/json; charset=utf-8" {
		t.Fatalf("content-type = %q", got)
	}
}

func TestFileHistoryRouteValidatesSlug(t *testing.T) {
	h := newHarness(t, nil)
	rec := h.request(http.MethodGet, "/project/file/history", "", authHeader())
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d body = %s", rec.Code, rec.Body.String())
	}
	if decode(t, rec)["error"] != "project_slug inválido" {
		t.Fatalf("body = %s", rec.Body.String())
	}
}

func TestFileDebugRouteShape(t *testing.T) {
	h := newHarness(t, nil)
	rec := h.request(http.MethodGet, "/project/file/debug?project_slug=demo&path=site/index.html", "", authHeader())
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s", rec.Code, rec.Body.String())
	}
	body := decode(t, rec)
	if body["ok"] != true || body["implementation"] != "go" {
		t.Fatalf("body = %v", body)
	}
	functions, ok := body["functions"].(map[string]any)
	if !ok || functions["git_fallback"] != false || functions["put_file"] != true {
		t.Fatalf("functions = %v", body["functions"])
	}
}

func TestFileCommitWithoutForgejoReturns502(t *testing.T) {
	h := newHarness(t, nil)
	payload := `{"project_slug":"demo","owner":"cloudif","repo":"cloudif-demo","path":"a.html","content":"x"}`
	rec := h.request(http.MethodPost, "/project/file/commit", payload, authHeader())
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d body = %s", rec.Code, rec.Body.String())
	}
	if decode(t, rec)["error"] != "erro_lendo_arquivo" {
		t.Fatalf("body = %s", rec.Body.String())
	}
}

func TestFileRollbackWithoutHistoryReturns404(t *testing.T) {
	h := newHarness(t, nil)
	payload := `{"project_slug":"demo","path":"a.html"}`
	rec := h.request(http.MethodPost, "/project/file/rollback", payload, authHeader())
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d body = %s", rec.Code, rec.Body.String())
	}
	if decode(t, rec)["error"] != "histórico válido não encontrado" {
		t.Fatalf("body = %s", rec.Body.String())
	}
}

func TestFileCommitRouteAgainstForgejoStub(t *testing.T) {
	created := false
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, "/contents/") {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.Method {
		case http.MethodGet:
			if !created {
				http.NotFound(w, r)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"sha": "blob1", "encoding": "base64",
				"content": base64.StdEncoding.EncodeToString([]byte("hello")),
			})
		case http.MethodPost:
			created = true
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"commit":{"sha":"c0ffee"}}`))
		case http.MethodPut:
			_, _ = w.Write([]byte(`{"commit":{"sha":"c1"}}`))
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer stub.Close()

	h := newHarness(t, func(cfg *config.Config) {
		cfg.Forgejo.URL = stub.URL
		cfg.Forgejo.Token = "forgejo-token"
		cfg.ArtifactMaxBytes = 4096
	})
	payload := `{"project_slug":"demo","owner":"cloudif","repo":"cloudif-demo","path":"site/index.html","content_b64":"aGVsbG8=","source":"project-template-automation"}`
	rec := h.request(http.MethodPost, "/project/file/commit", payload, authHeader())
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s", rec.Code, rec.Body.String())
	}
	body := decode(t, rec)
	if body["ok"] != true || body["commit_sha"] != "c0ffee" || body["event_id"] != float64(1) {
		t.Fatalf("body = %v", body)
	}

	// Second commit updates through PUT, carrying the blob sha the stub served.
	payload = `{"project_slug":"demo","owner":"cloudif","repo":"cloudif-demo","path":"site/index.html","content_b64":"d29ybGQ=","source":"project-template-automation"}`
	rec = h.request(http.MethodPost, "/project/file/commit", payload, authHeader())
	if rec.Code != http.StatusOK {
		t.Fatalf("update status = %d body = %s", rec.Code, rec.Body.String())
	}
	if body := decode(t, rec); body["commit_sha"] != "c1" || body["event_id"] != float64(2) {
		t.Fatalf("update body = %v", body)
	}

	rec = h.request(http.MethodGet, "/project/file/history?project_slug=demo&path=site/index.html", "", authHeader())
	if rec.Code != http.StatusOK {
		t.Fatalf("history status = %d body = %s", rec.Code, rec.Body.String())
	}
	history := decode(t, rec)
	events := history["events"].([]any)
	if len(events) != 2 {
		t.Fatalf("events = %v", events)
	}
	newest := events[0].(map[string]any)
	if newest["action"] != "update" || newest["status"] != "committed" {
		t.Fatalf("newest = %v", newest)
	}

	// Rollback through the route: it must restore the first content.
	rec = h.request(http.MethodPost, "/project/file/rollback", `{"project_slug":"demo","path":"site/index.html"}`, authHeader())
	if rec.Code != http.StatusOK {
		t.Fatalf("rollback status = %d body = %s", rec.Code, rec.Body.String())
	}
	rollback := decode(t, rec)
	if rollback["ok"] != true || rollback["target_event_id"] != float64(2) || rollback["rollback_event_id"] != float64(3) {
		t.Fatalf("rollback body = %v", rollback)
	}
}

func TestImportBundleRouteIsRawBodyNotJSON(t *testing.T) {
	h := newHarness(t, nil)
	headers := map[string]string{
		"X-CloudIF-Token":             "test-token",
		"X-CloudIF-Project-Slug":      "demo",
		"X-CloudIF-Source-Repository": "origem/repo",
		"X-CloudIF-Source-Branch":     "main",
		"X-CloudIF-Source-Commit":     strings.Repeat("a", 40),
		"X-CloudIF-Source-SHA256":     strings.Repeat("b", 64),
	}
	rec := h.request(http.MethodPost, "/project/import-bundle", "", headers)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("empty body status = %d body = %s", rec.Code, rec.Body.String())
	}
	if decode(t, rec)["error"] != "invalid_bundle_size" {
		t.Fatalf("body = %s", rec.Body.String())
	}

	// A non-JSON body larger than the configured ceiling is rejected before
	// any JSON decoding happens.
	rec = h.request(http.MethodPost, "/project/import-bundle", strings.Repeat("x", 600), headers)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized status = %d body = %s", rec.Code, rec.Body.String())
	}
	if decode(t, rec)["error"] != "invalid_bundle_size" {
		t.Fatalf("oversized body = %s", rec.Body.String())
	}

	// Within the limit the route reaches the service, which reports the
	// missing project (no JSON parse error).
	rec = h.request(http.MethodPost, "/project/import-bundle", strings.Repeat("x", 100), headers)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing project status = %d body = %s", rec.Code, rec.Body.String())
	}
	if decode(t, rec)["error"] != "project_not_found" {
		t.Fatalf("body = %s", rec.Body.String())
	}
}

func TestFileRoutesAppearInMetricsWithBoundedLabels(t *testing.T) {
	h := newHarness(t, nil)
	h.request(http.MethodGet, "/project/file/history?project_slug=demo", "", authHeader())
	h.request(http.MethodGet, "/project/file/history?project_slug=other", "", authHeader())
	rec := h.request(http.MethodGet, "/metrics", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("metrics status = %d", rec.Code)
	}
	rendered := rec.Body.String()
	if !strings.Contains(rendered, `route="GET /project/file/history"`) {
		t.Fatalf("metrics missing the file history route:\n%s", rendered)
	}
	if strings.Contains(rendered, "project_slug") {
		t.Fatalf("metrics must not label by query:\n%s", rendered)
	}
}
