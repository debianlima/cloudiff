package artifact

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func doRequest(t *testing.T, handler http.Handler, method, uri, token string, body []byte) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(method, "http://executor"+uri, bytes.NewReader(body))
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	request.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	return recorder
}

func decodeResponse(t *testing.T, recorder *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var payload map[string]any
	if err := decodeJSONBytes(recorder.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode response %q: %v", recorder.Body.String(), err)
	}
	return payload
}

func newHTTPEngine(t *testing.T, runner Runner, fetcher Fetcher) (*Engine, Options) {
	t.Helper()
	options := testOptions(t)
	options.Sites[testSlug] = writeSite(t, t.TempDir(), testSlug)
	if fetcher == nil {
		fetcher = &fakeFetcher{}
	}
	engine, err := NewEngine(options, Dependencies{
		Runner: runner, Fetcher: fetcher, Store: NewMemoryStore(),
		Clock: fixedClock(), Sleep: noSleep,
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	return engine, options
}

func assertJSONBody(t *testing.T, recorder *httptest.ResponseRecorder, expected map[string]any) {
	t.Helper()
	assertSameJSON(t, "response body", expected, decodeResponse(t, recorder))
}

func TestHealthContract(t *testing.T) {
	engine, _ := newHTTPEngine(t, dockerRunner(cleanSBOM, cleanScan), nil)
	recorder := doRequest(t, engine.Handler(), http.MethodGet, "/health", "", nil)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status: %d", recorder.Code)
	}
	if contentType := recorder.Header().Get("Content-Type"); contentType != "application/json" {
		t.Fatalf("Content-Type: %q", contentType)
	}
	if cache := recorder.Header().Get("Cache-Control"); cache != "no-store" {
		t.Fatalf("Cache-Control: %q", cache)
	}
	if options := recorder.Header().Get("X-Content-Type-Options"); options != "nosniff" {
		t.Fatalf("X-Content-Type-Options: %q", options)
	}
	assertJSONBody(t, recorder, map[string]any{
		"ok": true, "service": "artifact-executor",
		"base_image": BaseImage, "secrets_exposed": false,
	})
}

func TestUnauthorizedIsUniform(t *testing.T) {
	engine, _ := newHTTPEngine(t, dockerRunner(cleanSBOM, cleanScan), nil)
	cases := []struct {
		method string
		uri    string
	}{
		{http.MethodPost, "/v1/artifacts"},
		{http.MethodGet, "/v1/artifacts/01234567-89ab-cdef-0123-456789abcdef"},
		{http.MethodPost, "/v1/build"},
		{http.MethodGet, "/unknown"},
	}
	for _, testCase := range cases {
		recorder := doRequest(t, engine.Handler(), testCase.method, testCase.uri, "", nil)
		if recorder.Code != http.StatusUnauthorized {
			t.Fatalf("%s %s status: %d", testCase.method, testCase.uri, recorder.Code)
		}
		assertJSONBody(t, recorder, map[string]any{"ok": false, "error": "unauthorized"})
	}
	bad := doRequest(t, engine.Handler(), http.MethodGet, "/health", "wrong", nil)
	if bad.Code != http.StatusOK {
		t.Fatalf("/health must not require auth: %d", bad.Code)
	}
}

func TestInvalidJSONAndUnknownRoute(t *testing.T) {
	engine, _ := newHTTPEngine(t, dockerRunner(cleanSBOM, cleanScan), nil)
	recorder := doRequest(t, engine.Handler(), http.MethodPost, "/v1/artifacts", "test-token", []byte("{not json"))
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("status: %d", recorder.Code)
	}
	assertJSONBody(t, recorder, map[string]any{"ok": false, "error": "invalid_json"})

	recorder = doRequest(t, engine.Handler(), http.MethodPost, "/v1/elsewhere", "test-token", []byte("{}"))
	if recorder.Code != http.StatusNotFound {
		t.Fatalf("status: %d", recorder.Code)
	}
	assertJSONBody(t, recorder, map[string]any{"ok": false, "error": "not_found"})
}

func TestLegacyArtifactRoutes(t *testing.T) {
	buildID := "01234567-89ab-cdef-0123-456789abcdef"
	engine, _ := newHTTPEngine(t, dockerRunner(cleanSBOM, cleanScan), nil)
	handler := engine.Handler()

	recorder := doRequest(t, handler, http.MethodPost, "/v1/artifacts", "test-token",
		[]byte(`{"project_slug":"`+testSlug+`","build_id":"`+buildID+`"}`))
	if recorder.Code != http.StatusOK {
		t.Fatalf("build status: %d body=%s", recorder.Code, recorder.Body.String())
	}
	built := decodeResponse(t, recorder)
	if ok := boolValue(built["ok"]); !ok {
		t.Fatalf("build not ok: %v", built)
	}
	if textValue(built["build_id"]) != buildID {
		t.Fatalf("build_id: %v", built["build_id"])
	}

	recorder = doRequest(t, handler, http.MethodGet, "/v1/artifacts/"+buildID, "test-token", nil)
	if recorder.Code != http.StatusOK {
		t.Fatalf("get status: %d", recorder.Code)
	}
	fetched := decodeResponse(t, recorder)
	if textValue(fetched["status"]) != "succeeded" {
		t.Fatalf("status: %v", fetched["status"])
	}
	assertSameJSON(t, "artifact", built, fetched["artifact"])

	recorder = doRequest(t, handler, http.MethodGet, "/v1/artifacts/00000000-0000-0000-0000-000000000000", "test-token", nil)
	if recorder.Code != http.StatusNotFound {
		t.Fatalf("missing artifact status: %d", recorder.Code)
	}
	assertJSONBody(t, recorder, map[string]any{"ok": false, "error": "artifact_not_found"})

	recorder = doRequest(t, handler, http.MethodGet, "/v1/artifacts/not-a-uuid", "test-token", nil)
	if recorder.Code != http.StatusNotFound {
		t.Fatalf("invalid path status: %d", recorder.Code)
	}
	assertJSONBody(t, recorder, map[string]any{"ok": false, "error": "not_found"})
}

func TestProjectNotAllowedAndInvalidProfile(t *testing.T) {
	engine, _ := newHTTPEngine(t, dockerRunner(cleanSBOM, cleanScan), nil)
	handler := engine.Handler()

	recorder := doRequest(t, handler, http.MethodPost, "/v1/artifacts", "test-token",
		[]byte(`{"project_slug":"other-project","build_id":"01234567-89ab-cdef-0123-456789abcdef"}`))
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("status: %d", recorder.Code)
	}
	assertJSONBody(t, recorder, map[string]any{"ok": false, "error": "project_not_allowed"})

	recorder = doRequest(t, handler, http.MethodPost, "/v1/build", "test-token", []byte(`{"profile":"nope"}`))
	if recorder.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status: %d", recorder.Code)
	}
	body := decodeResponse(t, recorder)
	if _, present := body["secrets_exposed"]; present {
		t.Fatalf("invalid_profile body must not carry secrets_exposed: %v", body)
	}
	assertSameJSON(t, "invalid_profile", map[string]any{
		"ok": false,
		"error": map[string]any{
			"code": "invalid_profile", "message": "profile deve ser static-v1 ou multiservice-v1.",
		},
	}, body)

	// /v1/multiservice/build defaults the profile to multiservice-v1 and then
	// fails request validation instead of profile validation.
	recorder = doRequest(t, handler, http.MethodPost, "/v1/multiservice/build", "test-token", []byte(`{}`))
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("multiservice status: %d body=%s", recorder.Code, recorder.Body.String())
	}
	assertJSONBody(t, recorder, map[string]any{
		"ok": false,
		"error": map[string]any{
			"code": "required_field_missing", "message": "Campos obrigatórios estão ausentes.",
			"field": "", "documentation": "multiservice-build-v1",
			"detail": map[string]any{"missing": []any{
				"archive_sha256", "config_digest", "config_revision", "job_id",
				"plan_digest", "project_slug", "ref", "services", "toolchain_digest", "trace_id",
			}},
		},
		"secrets_exposed": false,
	})
}

func TestBodyTooLarge(t *testing.T) {
	options := testOptions(t)
	options.Sites[testSlug] = writeSite(t, t.TempDir(), testSlug)
	options.MaxBodyBytes = 16
	engine, err := NewEngine(options, Dependencies{Runner: dockerRunner(cleanSBOM, cleanScan), Store: NewMemoryStore(), Clock: fixedClock(), Sleep: noSleep})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	recorder := doRequest(t, engine.Handler(), http.MethodPost, "/v1/artifacts", "test-token",
		[]byte(`{"project_slug":"`+testSlug+`","build_id":"01234567-89ab-cdef-0123-456789abcdef"}`))
	if recorder.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status: %d", recorder.Code)
	}
	assertJSONBody(t, recorder, map[string]any{"ok": false, "error": "body_too_large"})
}

func TestClassicTokenScoping(t *testing.T) {
	buildID := "55555555-6666-7777-8888-999999999999"
	archive := tarGz(t, map[string]string{"repo-main/site/index.html": "<h1>ok</h1>"})
	engine, _ := newHTTPEngine(t, dockerRunner(cleanSBOM, cleanScan), &fakeFetcher{raw: archive})
	engine.opts.ClassicToken = "classic-token"
	handler := engine.Handler()

	body := []byte(`{"project_slug":"` + testSlug + `","build_id":"` + buildID + `","ref":"main","archive_sha256":"` + sha256Hex(archive) + `","profile":"classic-static-v2"}`)

	recorder := doRequest(t, handler, http.MethodPost, "/v1/build", "test-token", body)
	if recorder.Code != http.StatusForbidden {
		t.Fatalf("standard token on classic: %d", recorder.Code)
	}
	assertJSONBody(t, recorder, map[string]any{"ok": false, "error": "classic_token_required"})

	recorder = doRequest(t, handler, http.MethodPost, "/v1/artifacts", "classic-token",
		[]byte(`{"project_slug":"`+testSlug+`","build_id":"`+buildID+`"}`))
	if recorder.Code != http.StatusForbidden {
		t.Fatalf("classic token on standard route: %d", recorder.Code)
	}
	assertJSONBody(t, recorder, map[string]any{"ok": false, "error": "artifact_token_scope"})

	recorder = doRequest(t, handler, http.MethodGet, "/v1/artifacts/"+buildID, "classic-token", nil)
	if recorder.Code != http.StatusForbidden {
		t.Fatalf("classic token on GET: %d", recorder.Code)
	}

	recorder = doRequest(t, handler, http.MethodPost, "/v1/build", "classic-token", body)
	if recorder.Code != http.StatusOK {
		t.Fatalf("classic build status: %d body=%s", recorder.Code, recorder.Body.String())
	}
	result := decodeResponse(t, recorder)
	if textValue(result["source_mode"]) != "forja-archive" {
		t.Fatalf("source_mode: %v", result["source_mode"])
	}
}

func TestObservabilityEndpoints(t *testing.T) {
	engine, options := newHTTPEngine(t, dockerRunner(cleanSBOM, cleanScan), nil)
	handler := engine.Handler()

	recorder := doRequest(t, handler, http.MethodGet, "/healthz", "", nil)
	if recorder.Code != http.StatusOK {
		t.Fatalf("healthz: %d", recorder.Code)
	}
	recorder = doRequest(t, handler, http.MethodGet, "/readyz", "", nil)
	if recorder.Code != http.StatusOK {
		t.Fatalf("readyz: %d body=%s", recorder.Code, recorder.Body.String())
	}
	ready := decodeResponse(t, recorder)
	checks := ready["checks"].(map[string]any)
	if !boolValue(checks["state_writable"]) {
		t.Fatalf("state root must be writable: %v", checks)
	}
	if _, err := os.Stat(options.StateRoot); err != nil {
		t.Fatalf("state root: %v", err)
	}

	doRequest(t, handler, http.MethodGet, "/health", "", nil)
	doRequest(t, handler, http.MethodGet, "/v1/artifacts/00000000-0000-0000-0000-000000000000", "test-token", nil)
	recorder = doRequest(t, handler, http.MethodGet, "/metrics", "", nil)
	if recorder.Code != http.StatusOK {
		t.Fatalf("metrics: %d", recorder.Code)
	}
	text := recorder.Body.String()
	for _, marker := range []string{
		"cloudiff_artifact_executor_requests_total{method=\"GET\",route=\"health\",code=\"200\"} 1",
		"cloudiff_artifact_executor_requests_total{method=\"GET\",route=\"artifact_get\",code=\"404\"} 1",
		"cloudiff_artifact_executor_builds_total",
		"cloudiff_artifact_executor_builds_inflight",
	} {
		if !strings.Contains(text, marker) {
			t.Fatalf("metrics missing %q:\n%s", marker, text)
		}
	}
}

func TestMethodNotAllowed(t *testing.T) {
	engine, _ := newHTTPEngine(t, dockerRunner(cleanSBOM, cleanScan), nil)
	recorder := doRequest(t, engine.Handler(), http.MethodPut, "/health", "", nil)
	if recorder.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status: %d", recorder.Code)
	}
	assertJSONBody(t, recorder, map[string]any{"ok": false, "error": "method_not_allowed"})
}

func TestBuildProfileRouting(t *testing.T) {
	engine, _ := newHTTPEngine(t, dockerRunner(cleanSBOM, cleanScan), nil)
	handler := engine.Handler()
	payload := `{"profile":"static-v1","project_slug":"other-project","build_id":"01234567-89ab-cdef-0123-456789abcdef"}`

	for _, uri := range []string{"/v1/build", "/v1/multiservice/build"} {
		recorder := doRequest(t, handler, http.MethodPost, uri, "test-token", []byte(payload))
		if recorder.Code != http.StatusBadRequest {
			t.Fatalf("%s status: %d body=%s", uri, recorder.Code, recorder.Body.String())
		}
		assertJSONBody(t, recorder, map[string]any{"ok": false, "error": "project_not_allowed"})
	}

	recorder := doRequest(t, handler, http.MethodPost, "/v1/multiservice/build", "test-token", []byte(`{"profile":"nope"}`))
	if recorder.Code != http.StatusUnprocessableEntity {
		t.Fatalf("invalid profile status: %d", recorder.Code)
	}
}

func TestGetArtifactRunningAndBlocked(t *testing.T) {
	engine, _ := newHTTPEngine(t, dockerRunner(cleanSBOM, blockedScan), nil)
	buildID := "77777777-8888-9999-aaaa-bbbbbbbbbbbb"
	ctx := context.Background()
	if err := engine.store.Reserve(ctx, buildID, testSlug, engine.now()); err != nil {
		t.Fatalf("reserve: %v", err)
	}
	recorder := doRequest(t, engine.Handler(), http.MethodGet, "/v1/artifacts/"+buildID, "test-token", nil)
	if recorder.Code != http.StatusOK {
		t.Fatalf("running status: %d", recorder.Code)
	}
	running := decodeResponse(t, recorder)
	if textValue(running["status"]) != "running" || running["artifact"] != nil {
		t.Fatalf("running artifact: %v", running)
	}
	if err := engine.store.Finish(ctx, buildID, "blocked", map[string]any{"ok": false, "scanner_blocked": true}, "log", engine.now()); err != nil {
		t.Fatalf("finish: %v", err)
	}
	recorder = doRequest(t, engine.Handler(), http.MethodGet, "/v1/artifacts/"+buildID, "test-token", nil)
	blocked := decodeResponse(t, recorder)
	if textValue(blocked["status"]) != "blocked" {
		t.Fatalf("blocked status: %v", blocked["status"])
	}
	artifact := blocked["artifact"].(map[string]any)
	if !boolValue(artifact["scanner_blocked"]) {
		t.Fatalf("artifact: %v", artifact)
	}
}

func TestReadyzReflectsBrokenStateAndMissingToken(t *testing.T) {
	options := testOptions(t)
	brokenRoot := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(brokenRoot, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	options.StateRoot = brokenRoot
	engine, err := NewEngine(options, Dependencies{Runner: &fakeRunner{}, Store: NewMemoryStore()})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	recorder := doRequest(t, engine.Handler(), http.MethodGet, "/readyz", "", nil)
	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("readyz with unusable state root: %d body=%s", recorder.Code, recorder.Body.String())
	}
	body := decodeResponse(t, recorder)
	checks := body["checks"].(map[string]any)
	if boolValue(checks["state_writable"]) || !boolValue(checks["token_configured"]) {
		t.Fatalf("readyz checks: %v", checks)
	}

	options = testOptions(t)
	options.Token = ""
	engine, err = NewEngine(options, Dependencies{Runner: &fakeRunner{}, Store: NewMemoryStore()})
	if err != nil {
		t.Fatalf("NewEngine without token: %v", err)
	}
	recorder = doRequest(t, engine.Handler(), http.MethodGet, "/readyz", "", nil)
	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("readyz without token: %d body=%s", recorder.Code, recorder.Body.String())
	}
	body = decodeResponse(t, recorder)
	checks = body["checks"].(map[string]any)
	if !boolValue(checks["state_writable"]) || boolValue(checks["token_configured"]) {
		t.Fatalf("readyz checks without token: %v", checks)
	}
}
