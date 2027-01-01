package httpapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"cloudiff.local/agents/multiservice-preview-executor/internal/contract"
	"cloudiff.local/agents/multiservice-preview-executor/internal/engine"
	"cloudiff.local/agents/multiservice-preview-executor/internal/engine/enginetest"
	"cloudiff.local/agents/multiservice-preview-executor/internal/httpapi"
	"cloudiff.local/agents/multiservice-preview-executor/internal/metrics"
	"cloudiff.local/agents/multiservice-preview-executor/internal/preview"
	"cloudiff.local/agents/multiservice-preview-executor/internal/state"
)

const testToken = "test-token"

func repeat(char string, count int) string { return strings.Repeat(char, count) }

func testPayload() map[string]any {
	return map[string]any{
		"preview_id":      "pv_" + repeat("1", 24),
		"project_slug":    "project-a",
		"build_job_id":    "build_" + repeat("2", 24),
		"plan_digest":     repeat("3", 64),
		"config_revision": 1,
		"archive_sha256":  repeat("4", 64),
		"applications": []any{
			map[string]any{
				"service":            "web",
				"image_id":           "sha256:" + repeat("5", 64),
				"application_digest": repeat("6", 64),
				"port":               8080,
				"healthcheck":        "/",
			},
			map[string]any{
				"service":            "api",
				"image_id":           "sha256:" + repeat("7", 64),
				"application_digest": repeat("8", 64),
				"port":               3000,
				"healthcheck":        "/health",
			},
		},
		"routes": []any{
			map[string]any{"pathPrefix": "/api", "service": "api", "stripPrefix": true},
			map[string]any{"pathPrefix": "/", "service": "web", "stripPrefix": false},
		},
		"ttl_seconds": 900,
	}
}

func registerImages(fake *enginetest.Fake, payload map[string]any) {
	slug := payload["project_slug"].(string)
	revision := fmt.Sprintf("%d", payload["config_revision"])
	archive := payload["archive_sha256"].(string)
	for _, raw := range payload["applications"].([]any) {
		app := raw.(map[string]any)
		fake.RegisterImage(app["image_id"].(string), "65532:65532", map[string]string{
			"org.cloudiff.kind":               "application",
			"org.cloudiff.project":            slug,
			"org.cloudiff.service":            app["service"].(string),
			"org.cloudiff.config-revision":    revision,
			"org.cloudiff.archive-sha256":     archive,
			"org.cloudiff.application-digest": app["application_digest"].(string),
		})
	}
}

func newAPI(t *testing.T, configure func(*enginetest.Fake), maxConcurrent int) (*httpapi.Server, *enginetest.Fake, *state.Memory) {
	t.Helper()
	fake := enginetest.New()
	fake.HostPorts["web"] = 18101
	fake.HostPorts["api"] = 18102
	if configure != nil {
		configure(fake)
	}
	store := state.NewMemory()
	service := preview.New(fake, store, preview.Options{
		ProbeTimeout: 50 * time.Millisecond,
		Probe: func(context.Context, int, string) preview.Health {
			return preview.Health{OK: true, Status: 200, Path: "/"}
		},
		Logger:               slog.New(slog.NewTextHandler(io.Discard, nil)),
		BridgeRoot:           t.TempDir(),
		BridgeHealthTimeout:  20 * time.Millisecond,
		BridgeHealthInterval: time.Millisecond,
	})
	registry := metrics.New("test", func() map[string]int {
		counts, err := store.Counts(context.Background())
		if err != nil {
			return nil
		}
		return counts
	})
	api := httpapi.New(httpapi.Options{
		Service:              service,
		Store:                store,
		Engine:               fake,
		Token:                testToken,
		Metrics:              registry,
		Logger:               slog.New(slog.NewTextHandler(io.Discard, nil)),
		Version:              "test",
		MaxConcurrentCreates: maxConcurrent,
	})
	return api, fake, store
}

type httpResult struct {
	status int
	header http.Header
	body   []byte
}

func doRequest(t *testing.T, client *http.Client, method, target, token string, body []byte, headers map[string]string) httpResult {
	t.Helper()
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	request, err := http.NewRequest(method, target, reader)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	for key, value := range headers {
		request.Header.Set(key, value)
	}
	response, err := client.Do(request)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return httpResult{status: response.StatusCode, header: response.Header.Clone(), body: raw}
}

func decodeBody(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode body %q: %v", string(raw), err)
	}
	return out
}

func errorCode(t *testing.T, body map[string]any) string {
	t.Helper()
	errorObject, ok := body["error"].(map[string]any)
	if !ok {
		t.Fatalf("missing error object: %#v", body)
	}
	code, _ := errorObject["code"].(string)
	return code
}

func createRequest(t *testing.T, client *http.Client, base string, payload map[string]any, token string) httpResult {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	return doRequest(t, client, http.MethodPost, base+"/v1/previews", token, raw, nil)
}

func TestProtectedEndpointsRequireBearer(t *testing.T) {
	api, _, _ := newAPI(t, nil, 0)
	server := httptest.NewServer(api.Handler())
	defer server.Close()
	client := server.Client()

	unauthorized := doRequest(t, client, http.MethodGet, server.URL+"/v1/previews/pv_"+repeat("a", 24), "", nil, nil)
	if unauthorized.status != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", unauthorized.status)
	}
	body := decodeBody(t, unauthorized.body)
	if errorCode(t, body) != "unauthorized" {
		t.Fatalf("unexpected error: %#v", body)
	}
	errorObject := body["error"].(map[string]any)
	if errorObject["documentation"] != "multiservice-preview-v1" {
		t.Fatalf("missing documentation field: %#v", errorObject)
	}

	wrong := doRequest(t, client, http.MethodGet, server.URL+"/v1/previews/pv_"+repeat("a", 24), "wrong", nil, nil)
	if wrong.status != http.StatusUnauthorized {
		t.Fatalf("wrong token status = %d, want 401", wrong.status)
	}

	authorized := doRequest(t, client, http.MethodGet, server.URL+"/v1/previews/pv_"+repeat("a", 24), testToken, nil, nil)
	if authorized.status != http.StatusNotFound {
		t.Fatalf("authorized status = %d, want 404", authorized.status)
	}
	if errorCode(t, decodeBody(t, authorized.body)) != "preview_not_found" {
		t.Fatalf("unexpected error body: %s", authorized.body)
	}

	create := createRequest(t, client, server.URL, testPayload(), "")
	if create.status != http.StatusUnauthorized {
		t.Fatalf("unauthenticated create status = %d, want 401", create.status)
	}
}

func TestResponseHeadersMatchLegacy(t *testing.T) {
	api, fake, _ := newAPI(t, nil, 0)
	server := httptest.NewServer(api.Handler())
	defer server.Close()
	client := server.Client()
	payload := testPayload()
	registerImages(fake, payload)

	result := createRequest(t, client, server.URL, payload, testToken)
	if result.status != http.StatusCreated {
		t.Fatalf("status = %d body=%s", result.status, result.body)
	}
	if got := result.header.Get("Content-Type"); got != "application/json" {
		t.Fatalf("Content-Type = %q", got)
	}
	if got := result.header.Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control = %q", got)
	}
	if got := result.header.Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("X-Content-Type-Options = %q", got)
	}
	if got := result.header.Get("Server"); got != "CloudIFFPreviewExecutor/1" {
		t.Fatalf("Server = %q", got)
	}
}

func TestHealthIsUnauthenticatedAndLeakFree(t *testing.T) {
	api, _, _ := newAPI(t, nil, 0)
	server := httptest.NewServer(api.Handler())
	defer server.Close()
	result := doRequest(t, server.Client(), http.MethodGet, server.URL+"/health", "", nil, nil)
	if result.status != http.StatusOK {
		t.Fatalf("status = %d", result.status)
	}
	body := decodeBody(t, result.body)
	if body["ok"] != true || body["service"] != "cloudif-multiservice-preview-executor" {
		t.Fatalf("unexpected health body: %#v", body)
	}
	if _, ok := body["previews"].(map[string]any); !ok {
		t.Fatalf("previews counts missing: %#v", body)
	}
	if strings.Contains(string(result.body), testToken) {
		t.Fatalf("health body leaked the token")
	}
}

func TestHealthzReadyzMetrics(t *testing.T) {
	api, fake, _ := newAPI(t, nil, 0)
	server := httptest.NewServer(api.Handler())
	defer server.Close()
	client := server.Client()

	healthz := doRequest(t, client, http.MethodGet, server.URL+"/healthz", "", nil, nil)
	if healthz.status != http.StatusOK || decodeBody(t, healthz.body)["ok"] != true {
		t.Fatalf("healthz: %d %s", healthz.status, healthz.body)
	}
	ready := doRequest(t, client, http.MethodGet, server.URL+"/readyz", "", nil, nil)
	if ready.status != http.StatusOK {
		t.Fatalf("readyz: %d %s", ready.status, ready.body)
	}
	readyBody := decodeBody(t, ready.body)
	checks := readyBody["checks"].(map[string]any)
	if checks["docker"] != "ok" || checks["state"] != "ok" {
		t.Fatalf("unexpected checks: %#v", checks)
	}
	metricsResult := doRequest(t, client, http.MethodGet, server.URL+"/metrics", "", nil, nil)
	if metricsResult.status != http.StatusOK {
		t.Fatalf("metrics status = %d", metricsResult.status)
	}
	if !strings.HasPrefix(metricsResult.header.Get("Content-Type"), "text/plain") {
		t.Fatalf("metrics content type = %q", metricsResult.header.Get("Content-Type"))
	}
	for _, marker := range []string{"cloudiff_build_info", "cloudiff_executor_requests_total", "cloudiff_executor_previews"} {
		if !strings.Contains(string(metricsResult.body), marker) {
			t.Fatalf("metrics missing %q:\n%s", marker, metricsResult.body)
		}
	}

	fake.PingErr = errors.New("docker unavailable")
	ready = doRequest(t, client, http.MethodGet, server.URL+"/readyz", "", nil, nil)
	if ready.status != http.StatusServiceUnavailable {
		t.Fatalf("readyz with docker down = %d", ready.status)
	}
	if decodeBody(t, ready.body)["ok"] != false {
		t.Fatalf("readyz ok must be false")
	}
}

func TestCreateStatusDeleteFlow(t *testing.T) {
	api, fake, _ := newAPI(t, nil, 0)
	server := httptest.NewServer(api.Handler())
	defer server.Close()
	client := server.Client()
	payload := testPayload()
	registerImages(fake, payload)
	previewID := payload["preview_id"].(string)

	created := createRequest(t, client, server.URL, payload, testToken)
	if created.status != http.StatusCreated {
		t.Fatalf("create: %d %s", created.status, created.body)
	}
	createdBody := decodeBody(t, created.body)
	if createdBody["ok"] != true || createdBody["preview_id"] != previewID || createdBody["status"] != "running" {
		t.Fatalf("unexpected create body: %#v", createdBody)
	}

	status := doRequest(t, client, http.MethodGet, server.URL+"/v1/previews/"+previewID, testToken, nil, nil)
	if status.status != http.StatusOK {
		t.Fatalf("status: %d %s", status.status, status.body)
	}
	statusBody := decodeBody(t, status.body)
	if statusBody["plan_digest"] != payload["plan_digest"] || statusBody["archive_sha256"] != payload["archive_sha256"] {
		t.Fatalf("status lost plan fields: %#v", statusBody)
	}
	if len(statusBody["services"].([]any)) != 2 {
		t.Fatalf("unexpected services: %#v", statusBody["services"])
	}

	deleted := doRequest(t, client, http.MethodDelete, server.URL+"/v1/previews/"+previewID, testToken, nil, nil)
	if deleted.status != http.StatusOK || decodeBody(t, deleted.body)["status"] != "deleted" {
		t.Fatalf("delete: %d %s", deleted.status, deleted.body)
	}
	after := doRequest(t, client, http.MethodGet, server.URL+"/v1/previews/"+previewID, testToken, nil, nil)
	if after.status != http.StatusOK || decodeBody(t, after.body)["status"] != "deleted" {
		t.Fatalf("status after delete: %d %s", after.status, after.body)
	}
}

func TestCreateRejectsInvalidJSON(t *testing.T) {
	api, _, _ := newAPI(t, nil, 0)
	server := httptest.NewServer(api.Handler())
	defer server.Close()
	result := doRequest(t, server.Client(), http.MethodPost, server.URL+"/v1/previews", testToken, []byte("{"), nil)
	if result.status != http.StatusBadRequest {
		t.Fatalf("status = %d body=%s", result.status, result.body)
	}
	if errorCode(t, decodeBody(t, result.body)) != "invalid_json" {
		t.Fatalf("unexpected body: %s", result.body)
	}
}

func TestCreateRejectsTrailingJSON(t *testing.T) {
	api, _, _ := newAPI(t, nil, 0)
	server := httptest.NewServer(api.Handler())
	defer server.Close()
	result := doRequest(t, server.Client(), http.MethodPost, server.URL+"/v1/previews", testToken, []byte(`{} {}`), nil)
	if result.status != http.StatusBadRequest {
		t.Fatalf("status = %d body=%s", result.status, result.body)
	}
}

func TestCreateReportsMissingFields(t *testing.T) {
	api, _, _ := newAPI(t, nil, 0)
	server := httptest.NewServer(api.Handler())
	defer server.Close()
	payload := testPayload()
	delete(payload, "routes")
	result := createRequest(t, server.Client(), server.URL, payload, testToken)
	if result.status != http.StatusBadRequest {
		t.Fatalf("status = %d body=%s", result.status, result.body)
	}
	body := decodeBody(t, result.body)
	if errorCode(t, body) != "required_field_missing" {
		t.Fatalf("unexpected body: %s", result.body)
	}
	detail := body["error"].(map[string]any)["detail"].(map[string]any)
	missing := detail["missing"].([]any)
	if len(missing) != 1 || missing[0] != "routes" {
		t.Fatalf("unexpected missing detail: %#v", detail)
	}
}

func TestCreateRejectsOversizedBody(t *testing.T) {
	api, _, _ := newAPI(t, nil, 0)
	server := httptest.NewServer(api.Handler())
	defer server.Close()
	request, err := http.NewRequest(http.MethodPost, server.URL+"/v1/previews", bytes.NewReader(make([]byte, contract.MaxBody+1)))
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	request.Header.Set("Authorization", "Bearer "+testToken)
	response, err := server.Client().Do(request)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	defer response.Body.Close()
	raw, _ := io.ReadAll(response.Body)
	if response.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d body=%s", response.StatusCode, raw)
	}
	if errorCode(t, decodeBody(t, raw)) != "request_too_large" {
		t.Fatalf("unexpected body: %s", raw)
	}
}

func TestUnsupportedMethodIsNotFound(t *testing.T) {
	api, _, _ := newAPI(t, nil, 0)
	server := httptest.NewServer(api.Handler())
	defer server.Close()
	result := doRequest(t, server.Client(), http.MethodOptions, server.URL+"/v1/previews", testToken, nil, nil)
	if result.status != http.StatusNotFound {
		t.Fatalf("status = %d", result.status)
	}
	if errorCode(t, decodeBody(t, result.body)) != "not_found" {
		t.Fatalf("unexpected body: %s", result.body)
	}
}

func backendPort(t *testing.T, rawURL string) int {
	t.Helper()
	parsed, err := url.Parse(rawURL)
	if err != nil {
		t.Fatalf("parse url: %v", err)
	}
	port, err := strconv.Atoi(parsed.Port())
	if err != nil {
		t.Fatalf("parse port: %v", err)
	}
	return port
}

func TestProxyEndToEndFiltersHeaders(t *testing.T) {
	var captured http.Header
	var capturedURI string
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		captured = r.Header.Clone()
		capturedURI = r.URL.RequestURI()
		w.Header().Set("Content-Type", "text/plain")
		w.Header().Set("Set-Cookie", "leak=1")
		_, _ = w.Write([]byte("proxied"))
	}))
	defer backend.Close()

	api, fake, _ := newAPI(t, nil, 0)
	fake.HostPorts["web"] = backendPort(t, backend.URL)
	fake.HostPorts["api"] = backendPort(t, backend.URL)
	server := httptest.NewServer(api.Handler())
	defer server.Close()
	payload := testPayload()
	registerImages(fake, payload)
	previewID := payload["preview_id"].(string)
	if created := createRequest(t, server.Client(), server.URL, payload, testToken); created.status != http.StatusCreated {
		t.Fatalf("create: %d %s", created.status, created.body)
	}

	result := doRequest(t, server.Client(), http.MethodGet, server.URL+"/v1/proxy/"+previewID+"/api/health?x=1", testToken, nil, map[string]string{
		"Cookie": "cloudif-app-session=abc",
		"Accept": "text/plain",
	})
	if result.status != http.StatusOK || string(result.body) != "proxied" {
		t.Fatalf("proxy: %d %q", result.status, result.body)
	}
	if capturedURI != "/health?x=1" {
		t.Fatalf("upstream uri = %q", capturedURI)
	}
	if captured.Get("Authorization") != "" || captured.Get("Cookie") != "" {
		t.Fatalf("unsafe headers leaked upstream: %#v", captured)
	}
	if captured.Get("Accept") != "text/plain" {
		t.Fatalf("allowlisted header dropped: %#v", captured)
	}
	if got := captured.Get("X-Forwarded-Prefix"); got != "/cloudiff/portal/preview/"+previewID {
		t.Fatalf("X-Forwarded-Prefix = %q", got)
	}
	if result.header.Get("Set-Cookie") != "" {
		t.Fatalf("set-cookie leaked downstream")
	}
}

func TestCreateCapacityRejectsAndRecovers(t *testing.T) {
	api, fake, _ := newAPI(t, nil, 1)
	fake.BlockCreate = make(chan struct{})
	fake.CreateStarted = make(chan struct{})
	server := httptest.NewServer(api.Handler())
	defer server.Close()
	client := server.Client()
	payload := testPayload()
	registerImages(fake, payload)
	second := testPayload()
	second["preview_id"] = "pv_" + repeat("9", 24)

	firstDone := make(chan httpResult, 1)
	go func() {
		firstDone <- createRequest(t, client, server.URL, payload, testToken)
	}()
	select {
	case <-fake.CreateStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("first create never reached the engine")
	}

	rejected := createRequest(t, client, server.URL, second, testToken)
	if rejected.status != http.StatusServiceUnavailable {
		t.Fatalf("capacity status = %d body=%s", rejected.status, rejected.body)
	}
	if rejected.header.Get("Retry-After") != "5" {
		t.Fatalf("Retry-After = %q", rejected.header.Get("Retry-After"))
	}
	if errorCode(t, decodeBody(t, rejected.body)) != "preview_capacity_exhausted" {
		t.Fatalf("unexpected body: %s", rejected.body)
	}

	close(fake.BlockCreate)
	select {
	case first := <-firstDone:
		if first.status != http.StatusCreated {
			t.Fatalf("first create: %d %s", first.status, first.body)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("first create did not finish")
	}
}

func TestMetricsCountCreateAndReplay(t *testing.T) {
	api, fake, _ := newAPI(t, nil, 0)
	server := httptest.NewServer(api.Handler())
	defer server.Close()
	client := server.Client()
	payload := testPayload()
	registerImages(fake, payload)

	if created := createRequest(t, client, server.URL, payload, testToken); created.status != http.StatusCreated {
		t.Fatalf("create: %d %s", created.status, created.body)
	}
	replay := createRequest(t, client, server.URL, payload, testToken)
	if replay.status != http.StatusCreated || decodeBody(t, replay.body)["idempotent"] != true {
		t.Fatalf("replay: %d %s", replay.status, replay.body)
	}
	scrape := doRequest(t, client, http.MethodGet, server.URL+"/metrics", "", nil, nil)
	text := string(scrape.body)
	for _, marker := range []string{
		`cloudiff_executor_requests_total{code="201",op="preview_create"} 2`,
		`cloudiff_executor_idempotent_replays_total 1`,
		`cloudiff_executor_previews{status="running"} 1`,
	} {
		if !strings.Contains(text, marker) {
			t.Fatalf("metrics missing %q:\n%s", marker, text)
		}
	}
}

func TestRequestIDIsPropagated(t *testing.T) {
	api, _, _ := newAPI(t, nil, 0)
	server := httptest.NewServer(api.Handler())
	defer server.Close()
	result := doRequest(t, server.Client(), http.MethodGet, server.URL+"/health", "", nil, map[string]string{"X-Request-Id": "trace-123"})
	if result.header.Get("X-Request-Id") != "trace-123" {
		t.Fatalf("X-Request-Id = %q", result.header.Get("X-Request-Id"))
	}
	generated := doRequest(t, server.Client(), http.MethodGet, server.URL+"/health", "", nil, nil)
	if generated.header.Get("X-Request-Id") == "" {
		t.Fatalf("generated request id missing")
	}
}

// failingStore breaks the state layer so the generic 500 path can be tested.
type failingStore struct {
	*state.Memory
}

func (failingStore) Counts(context.Context) (map[string]int, error) {
	return nil, errors.New("state unavailable")
}

func TestHealthReturnsGenericErrorWhenStateFails(t *testing.T) {
	fake := enginetest.New()
	service := preview.New(fake, state.NewMemory(), preview.Options{
		ProbeTimeout: 50 * time.Millisecond,
		Probe: func(context.Context, int, string) preview.Health {
			return preview.Health{OK: true, Status: 200, Path: "/"}
		},
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	api := httpapi.New(httpapi.Options{
		Service: service,
		Store:   failingStore{Memory: state.NewMemory()},
		Engine:  fake,
		Token:   testToken,
		Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
		Version: "test",
	})
	server := httptest.NewServer(api.Handler())
	defer server.Close()

	result := doRequest(t, server.Client(), http.MethodGet, server.URL+"/health", "", nil, nil)
	if result.status != http.StatusInternalServerError {
		t.Fatalf("status = %d body=%s", result.status, result.body)
	}
	body := decodeBody(t, result.body)
	if errorCode(t, body) != "preview_executor_failed" {
		t.Fatalf("unexpected error: %#v", body)
	}
	errorObject, _ := body["error"].(map[string]any)
	if _, leaked := errorObject["documentation"]; leaked {
		t.Fatalf("generic error must not carry documentation: %#v", errorObject)
	}
	if result.header.Get("Cache-Control") != "no-store" {
		t.Fatalf("missing cache headers: %#v", result.header)
	}
}

func TestProxyHeadHasNoBodyAndNoStoreDefault(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte("body-must-not-reach-head"))
	}))
	defer backend.Close()

	api, fake, _ := newAPI(t, nil, 0)
	fake.HostPorts["web"] = backendPort(t, backend.URL)
	fake.HostPorts["api"] = backendPort(t, backend.URL)
	server := httptest.NewServer(api.Handler())
	defer server.Close()

	payload := testPayload()
	registerImages(fake, payload)
	created := createRequest(t, server.Client(), server.URL, payload, testToken)
	if created.status != http.StatusCreated {
		t.Fatalf("create: %d %s", created.status, created.body)
	}
	previewID := "pv_" + repeat("1", 24)
	head := doRequest(t, server.Client(), http.MethodHead, server.URL+"/v1/proxy/"+previewID, testToken, nil, nil)
	if head.status != http.StatusOK {
		t.Fatalf("head: %d %s", head.status, head.body)
	}
	if len(head.body) != 0 {
		t.Fatalf("HEAD returned a body: %q", head.body)
	}
	if value := head.header.Get("Content-Length"); value != "" && value != "0" {
		t.Fatalf("HEAD Content-Length = %q", value)
	}
	if head.header.Get("Cache-Control") != "no-store" {
		t.Fatalf("upstream without Cache-Control must default to no-store: %#v", head.header)
	}
}

func TestHealthAcceptsQueryString(t *testing.T) {
	api, _, _ := newAPI(t, nil, 0)
	server := httptest.NewServer(api.Handler())
	defer server.Close()

	result := doRequest(t, server.Client(), http.MethodGet, server.URL+"/health?probe=1", "", nil, nil)
	if result.status != http.StatusOK {
		t.Fatalf("status = %d body=%s", result.status, result.body)
	}
	body := decodeBody(t, result.body)
	if body["ok"] != true || body["service"] != "cloudif-multiservice-preview-executor" {
		t.Fatalf("unexpected health body: %#v", body)
	}
}

// POST /v1/workspace-bridges is the u47 route that provisions the public W1
// bridge. This build implements it now; auth still runs before routing, and the
// call is classified as its own operation (no longer as contract drift).
func TestWorkspaceBridgeRouteRequiresAuth(t *testing.T) {
	api, _, _ := newAPI(t, nil, 0)
	server := httptest.NewServer(api.Handler())
	defer server.Close()

	result := doRequest(t, server.Client(), http.MethodPost, server.URL+"/v1/workspace-bridges", "", []byte(`{}`), nil)
	if result.status != http.StatusUnauthorized {
		t.Fatalf("unauthenticated bridge: %d %s", result.status, result.body)
	}
	if code := errorCode(t, decodeBody(t, result.body)); code != "unauthorized" {
		t.Fatalf("unexpected error code %q", code)
	}
	scrape := doRequest(t, server.Client(), http.MethodGet, server.URL+"/metrics", "", nil, nil)
	text := string(scrape.body)
	if strings.Contains(text, "unsupported_route_requests_total{") || strings.Contains(text, `op="unsupported_route"`) {
		t.Fatalf("bridge route is still counted as drift:\n%s", text)
	}
	if !strings.Contains(text, `cloudiff_executor_requests_total{code="401",op="workspace_bridge"} 1`) {
		t.Fatalf("bridge auth attempt not classified:\n%s", text)
	}
}

func TestWorkspaceBridgeRouteCreatesAndReplays(t *testing.T) {
	api, fake, _ := newAPI(t, nil, 0)
	fake.RegisterImageInfo(preview.WorkspaceBridgeImageRef, engine.ImageInfo{
		ID:          preview.WorkspaceBridgeImageDigest,
		RepoDigests: []string{preview.WorkspaceBridgeImageRef},
	})
	server := httptest.NewServer(api.Handler())
	defer server.Close()
	client := server.Client()

	payload := testPayload()
	registerImages(fake, payload)
	created := createRequest(t, client, server.URL, payload, testToken)
	if created.status != http.StatusCreated {
		t.Fatalf("create preview: %d %s", created.status, created.body)
	}

	request := map[string]any{
		"preview_id":       payload["preview_id"],
		"project_slug":     payload["project_slug"],
		"public_number":    1026,
		"workspace_number": 1,
	}
	raw, err := json.Marshal(request)
	if err != nil {
		t.Fatalf("marshal bridge request: %v", err)
	}
	first := doRequest(t, client, http.MethodPost, server.URL+"/v1/workspace-bridges", testToken, raw, nil)
	if first.status != http.StatusCreated {
		t.Fatalf("bridge create: %d %s", first.status, first.body)
	}
	body := decodeBody(t, first.body)
	if body["ok"] != true || body["bridge"] != "cloudif-p1026-w1-preview-web" {
		t.Fatalf("unexpected bridge body: %#v", body)
	}
	if body["preview_id"] != payload["preview_id"] || body["idempotent"] != false || body["previous_preview_id"] != "" {
		t.Fatalf("first bridge call is not a create: %#v", body)
	}

	replay := doRequest(t, client, http.MethodPost, server.URL+"/v1/workspace-bridges", testToken, raw, nil)
	if replay.status != http.StatusCreated {
		t.Fatalf("bridge replay: %d %s", replay.status, replay.body)
	}
	body = decodeBody(t, replay.body)
	if body["idempotent"] != true || body["previous_preview_id"] != payload["preview_id"] {
		t.Fatalf("replay is not idempotent: %#v", body)
	}
	if specs := fake.BridgeSpecs(); len(specs) != 1 {
		t.Fatalf("replay recreated the bridge container: %d specs", len(specs))
	}

	scrape := doRequest(t, client, http.MethodGet, server.URL+"/metrics", "", nil, nil)
	text := string(scrape.body)
	if !strings.Contains(text, `cloudiff_executor_requests_total{code="201",op="workspace_bridge"} 2`) {
		t.Fatalf("bridge calls not classified:\n%s", text)
	}
	if strings.Contains(text, "unsupported_route_requests_total{") {
		t.Fatalf("bridge route is still counted as drift:\n%s", text)
	}
}

func TestWorkspaceBridgeRouteValidationAndNotFound(t *testing.T) {
	api, _, _ := newAPI(t, nil, 0)
	server := httptest.NewServer(api.Handler())
	defer server.Close()
	client := server.Client()

	empty := doRequest(t, client, http.MethodPost, server.URL+"/v1/workspace-bridges", testToken, []byte(`{}`), nil)
	if empty.status != http.StatusBadRequest {
		t.Fatalf("empty bridge payload: %d %s", empty.status, empty.body)
	}
	if code := errorCode(t, decodeBody(t, empty.body)); code != "invalid_workspace_bridge_request" {
		t.Fatalf("unexpected code %q", code)
	}

	unknown := map[string]any{
		"preview_id":       "pv_" + repeat("a", 24),
		"project_slug":     "project-a",
		"public_number":    1026,
		"workspace_number": 1,
	}
	raw, err := json.Marshal(unknown)
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	missing := doRequest(t, client, http.MethodPost, server.URL+"/v1/workspace-bridges", testToken, raw, nil)
	if missing.status != http.StatusNotFound {
		t.Fatalf("unknown preview: %d %s", missing.status, missing.body)
	}
	if code := errorCode(t, decodeBody(t, missing.body)); code != "preview_not_found" {
		t.Fatalf("unexpected code %q", code)
	}

	// The u47 route is POST-only and exact; lookalikes stay the legacy 404.
	for _, call := range []struct {
		method string
		target string
		body   []byte
	}{
		{http.MethodGet, server.URL + "/v1/workspace-bridges", nil},
		{http.MethodPost, server.URL + "/v1/workspace-bridges/bridge-1", []byte(`{}`)},
		{http.MethodPost, server.URL + "/v1/workspace-bridges-obsolete", []byte(`{}`)},
	} {
		result := doRequest(t, client, call.method, call.target, testToken, call.body, nil)
		if result.status != http.StatusNotFound {
			t.Fatalf("%s %s: %d %s", call.method, call.target, result.status, result.body)
		}
		if code := errorCode(t, decodeBody(t, result.body)); code != "not_found" {
			t.Fatalf("%s %s: code %q", call.method, call.target, code)
		}
	}
}
