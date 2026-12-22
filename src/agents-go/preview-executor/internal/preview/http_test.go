package preview

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"
	"time"
)

func newHTTPRig(t *testing.T) (*httptest.Server, *testRig) {
	t.Helper()
	rig := newTestRig(t)
	return startHTTP(t, rig), rig
}

func startHTTP(t *testing.T, rig *testRig) *httptest.Server {
	t.Helper()
	h := newHandler(rig.cfg, rig.svc, rig.metrics, discardLogger())
	ts := httptest.NewServer(h)
	t.Cleanup(ts.Close)
	return ts
}

func createBody() string {
	return `{"preview_id":"prv_0123456789abcdef0123",` +
		`"project_slug":"` + DefaultProjects[0] + `",` +
		`"ttl_seconds":3600,` +
		`"artifact_image_id":"sha256:` + hex64('a') + `",` +
		`"immutable_source_digest":"` + hex64('b') + `"}`
}

func request(t *testing.T, client *http.Client, method, url, token, body string, headers map[string]string) (*http.Response, []byte) {
	t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, url, reader)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer resp.Body.Close()
	payload, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return resp, payload
}

func decodeMap(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("decode %q: %v", string(body), err)
	}
	return out
}

func assertKeys(t *testing.T, m map[string]any, want ...string) {
	t.Helper()
	got := make([]string, 0, len(m))
	for key := range m {
		got = append(got, key)
	}
	sort.Strings(got)
	sortedWant := append([]string(nil), want...)
	sort.Strings(sortedWant)
	if strings.Join(got, ",") != strings.Join(sortedWant, ",") {
		t.Fatalf("keys = %v, want %v (body %v)", got, sortedWant, m)
	}
}

func TestLegacyHealthWire(t *testing.T) {
	ts, _ := newHTTPRig(t)
	resp, body := request(t, ts.Client(), http.MethodGet, ts.URL+"/health", "", "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, body %s", resp.StatusCode, body)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
		t.Errorf("content-type = %q", ct)
	}
	if cc := resp.Header.Get("Cache-Control"); cc != "no-store" {
		t.Errorf("cache-control = %q", cc)
	}
	if xcto := resp.Header.Get("X-Content-Type-Options"); xcto != "nosniff" {
		t.Errorf("x-content-type-options = %q", xcto)
	}
	want := map[string]any{
		"ok":              true,
		"service":         "preview-executor",
		"mode":            "immutable-artifact",
		"listen_port":     float64(8080),
		"secrets_exposed": false,
	}
	got := decodeMap(t, body)
	assertKeys(t, got, "ok", "service", "mode", "listen_port", "secrets_exposed")
	for key, value := range want {
		if got[key] != value {
			t.Errorf("%s = %v, want %v", key, got[key], value)
		}
	}
}

func TestHealthzAndReadyzWire(t *testing.T) {
	ts, rig := newHTTPRig(t)

	resp, body := request(t, ts.Client(), http.MethodGet, ts.URL+"/healthz", "", "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("healthz status = %d body %s", resp.StatusCode, body)
	}
	live := decodeMap(t, body)
	if live["ok"] != true || live["service"] != "preview-executor" || live["version"] == "" {
		t.Errorf("healthz body = %v", live)
	}

	resp, body = request(t, ts.Client(), http.MethodGet, ts.URL+"/readyz", "", "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("readyz status = %d body %s", resp.StatusCode, body)
	}
	ready := decodeMap(t, body)
	checks, ok := ready["checks"].(map[string]any)
	if !ok || checks["docker"] != "ok" {
		t.Errorf("readyz body = %v", ready)
	}

	rig.docker.pingErr = io.ErrUnexpectedEOF
	resp, body = request(t, ts.Client(), http.MethodGet, ts.URL+"/readyz", "", "", nil)
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("readyz failure status = %d body %s", resp.StatusCode, body)
	}
	failure := decodeMap(t, body)
	if failure["dep"] != "docker" || failure["error"] != "docker_unreachable" || failure["ok"] != false {
		t.Errorf("readyz failure body = %v", failure)
	}
}

func TestProtectedRoutesRequireBearer(t *testing.T) {
	ts, _ := newHTTPRig(t)
	paths := []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, "/v1/previews/prv_0123456789abcdef0123", ""},
		{http.MethodPost, "/v1/previews", `{}`},
		{http.MethodPost, "/v1/previews/prv_0123456789abcdef0123/remove", `{}`},
		{http.MethodGet, "/v1/unknown", ""},
		{http.MethodPost, "/v1/unknown", `{}`},
	}
	for _, tc := range paths {
		resp, body := request(t, ts.Client(), tc.method, ts.URL+tc.path, "", tc.body, nil)
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s %s status = %d body %s", tc.method, tc.path, resp.StatusCode, body)
		}
		decoded := decodeMap(t, body)
		if decoded["error"] != "unauthorized" || decoded["ok"] != false {
			t.Errorf("%s %s body = %v", tc.method, tc.path, decoded)
		}
	}
}

func TestCreateGoldenWire(t *testing.T) {
	ts, _ := newHTTPRig(t)
	commit := hex40('c')
	resp, body := request(t, ts.Client(), http.MethodPost, ts.URL+"/v1/previews",
		"test-token-0123456789", createBody(), map[string]string{SourceCommitHeader: strings.ToUpper(commit)})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("status = %d body %s", resp.StatusCode, body)
	}
	if got := resp.Header.Get(SourceCommitHeader); got != commit {
		t.Errorf("response %s = %q, want %q", SourceCommitHeader, got, commit)
	}
	got := decodeMap(t, body)
	assertKeys(t, got,
		"ok", "idempotent", "preview_id", "url", "status", "expires_at",
		"site_digest", "artifact_image_id", "immutable_source_digest",
		"image_user", "published_ports", "network", "secrets_exposed")
	if got["ok"] != true || got["idempotent"] != false {
		t.Errorf("ok/idempotent = %v/%v", got["ok"], got["idempotent"])
	}
	if got["status"] != StatusActive || got["network"] != DefaultNetwork {
		t.Errorf("status/network = %v/%v", got["status"], got["network"])
	}
	if got["secrets_exposed"] != false {
		t.Errorf("secrets_exposed = %v", got["secrets_exposed"])
	}
	ports, ok := got["published_ports"].([]any)
	if !ok || len(ports) != 0 {
		t.Errorf("published_ports = %#v", got["published_ports"])
	}
}

func TestCreateReplayWire(t *testing.T) {
	ts, _ := newHTTPRig(t)
	for i := 0; i < 2; i++ {
		resp, body := request(t, ts.Client(), http.MethodPost, ts.URL+"/v1/previews",
			"test-token-0123456789", createBody(), nil)
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("request %d status = %d body %s", i, resp.StatusCode, body)
		}
		if i == 1 {
			got := decodeMap(t, body)
			assertKeys(t, got,
				"ok", "idempotent", "preview_id", "url", "status", "expires_at",
				"artifact_image_id", "immutable_source_digest", "secrets_exposed")
			if got["idempotent"] != true {
				t.Errorf("idempotent = %v", got["idempotent"])
			}
		}
	}
}

// D4: the replay 201 must echo the commit already stored on the record even
// when the retry arrives without the GitOps header. The body stays the exact
// legacy subset; only the header is echoed.
func TestCreateReplayEchoesStoredCommit(t *testing.T) {
	ts, _ := newHTTPRig(t)
	commit := hex40('c')
	if resp, body := request(t, ts.Client(), http.MethodPost, ts.URL+"/v1/previews",
		"test-token-0123456789", createBody(), map[string]string{SourceCommitHeader: commit}); resp.StatusCode != http.StatusCreated {
		t.Fatalf("seed status = %d body %s", resp.StatusCode, body)
	}

	resp, body := request(t, ts.Client(), http.MethodPost, ts.URL+"/v1/previews",
		"test-token-0123456789", createBody(), nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("replay status = %d body %s", resp.StatusCode, body)
	}
	if got := resp.Header.Get(SourceCommitHeader); got != commit {
		t.Errorf("replay %s = %q, want %q", SourceCommitHeader, got, commit)
	}
	decoded := decodeMap(t, body)
	assertKeys(t, decoded,
		"ok", "idempotent", "preview_id", "url", "status", "expires_at",
		"artifact_image_id", "immutable_source_digest", "secrets_exposed")
	if decoded["idempotent"] != true {
		t.Errorf("idempotent = %v", decoded["idempotent"])
	}
}

func TestCreateReplayWithoutCommitHasNoHeader(t *testing.T) {
	ts, _ := newHTTPRig(t)
	if resp, body := request(t, ts.Client(), http.MethodPost, ts.URL+"/v1/previews",
		"test-token-0123456789", createBody(), nil); resp.StatusCode != http.StatusCreated {
		t.Fatalf("seed status = %d body %s", resp.StatusCode, body)
	}
	resp, body := request(t, ts.Client(), http.MethodPost, ts.URL+"/v1/previews",
		"test-token-0123456789", createBody(), nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("replay status = %d body %s", resp.StatusCode, body)
	}
	if got := resp.Header.Get(SourceCommitHeader); got != "" {
		t.Errorf("unexpected %s = %q", SourceCommitHeader, got)
	}
}

func TestCreateInvalidInputs(t *testing.T) {
	ts, _ := newHTTPRig(t)
	cases := []struct {
		name   string
		body   string
		header map[string]string
		status int
		code   string
	}{
		{"invalid json", `{`, nil, 400, "invalid_json"},
		{"empty body", ``, nil, 400, "invalid_preview_id"},
		{"bad ttl", `{"preview_id":"prv_0123456789abcdef0123","project_slug":"` + DefaultProjects[0] + `","ttl_seconds":10,"artifact_image_id":"sha256:` + hex64('a') + `","immutable_source_digest":"` + hex64('b') + `"}`, nil, 400, "ttl_not_allowed"},
		{"bad commit header", createBody(), map[string]string{SourceCommitHeader: "zzz"}, 400, "invalid_source_commit"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp, body := request(t, ts.Client(), http.MethodPost, ts.URL+"/v1/previews",
				"test-token-0123456789", tc.body, tc.header)
			if resp.StatusCode != tc.status {
				t.Fatalf("status = %d body %s", resp.StatusCode, body)
			}
			decoded := decodeMap(t, body)
			if decoded["error"] != tc.code || decoded["ok"] != false {
				t.Errorf("body = %v, want error %s", decoded, tc.code)
			}
		})
	}
}

func TestGetPreviewWire(t *testing.T) {
	ts, _ := newHTTPRig(t)
	commit := hex40('c')
	if resp, body := request(t, ts.Client(), http.MethodPost, ts.URL+"/v1/previews",
		"test-token-0123456789", createBody(), map[string]string{SourceCommitHeader: commit}); resp.StatusCode != http.StatusCreated {
		t.Fatalf("seed create status = %d body %s", resp.StatusCode, body)
	}

	resp, body := request(t, ts.Client(), http.MethodGet,
		ts.URL+"/v1/previews/prv_0123456789abcdef0123", "test-token-0123456789", "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d body %s", resp.StatusCode, body)
	}
	if got := resp.Header.Get(SourceCommitHeader); got != commit {
		t.Errorf("response %s = %q", SourceCommitHeader, got)
	}
	decoded := decodeMap(t, body)
	if decoded["ok"] != true {
		t.Errorf("ok = %v", decoded["ok"])
	}
	preview, ok := decoded["preview"].(map[string]any)
	if !ok {
		t.Fatalf("preview = %#v", decoded["preview"])
	}
	assertKeys(t, preview,
		"id", "project_slug", "container_name", "url", "created_at", "expires_at",
		"status", "site_digest", "artifact_image_id", "immutable_source_digest",
		"source_commit", "container_running", "secrets_exposed")
	if preview["container_running"] != true {
		t.Errorf("container_running = %v", preview["container_running"])
	}
	if preview["source_commit"] != commit {
		t.Errorf("source_commit = %v", preview["source_commit"])
	}
}

func TestGetPreviewNotFound(t *testing.T) {
	ts, _ := newHTTPRig(t)
	resp, body := request(t, ts.Client(), http.MethodGet,
		ts.URL+"/v1/previews/prv_aaaaaaaaaaaaaaaaaaaa", "test-token-0123456789", "", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %d body %s", resp.StatusCode, body)
	}
	if decodeMap(t, body)["error"] != "preview_not_found" {
		t.Errorf("body = %s", body)
	}

	resp, body = request(t, ts.Client(), http.MethodGet,
		ts.URL+"/v1/previews/nope", "test-token-0123456789", "", nil)
	if resp.StatusCode != http.StatusNotFound || decodeMap(t, body)["error"] != "not_found" {
		t.Errorf("malformed id: status=%d body=%s", resp.StatusCode, body)
	}
}

func TestRemoveWire(t *testing.T) {
	ts, _ := newHTTPRig(t)
	if resp, body := request(t, ts.Client(), http.MethodPost, ts.URL+"/v1/previews",
		"test-token-0123456789", createBody(), nil); resp.StatusCode != http.StatusCreated {
		t.Fatalf("seed create status = %d body %s", resp.StatusCode, body)
	}

	resp, body := request(t, ts.Client(), http.MethodPost,
		ts.URL+"/v1/previews/prv_0123456789abcdef0123/remove",
		"test-token-0123456789", `{}`, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d body %s", resp.StatusCode, body)
	}
	got := decodeMap(t, body)
	assertKeys(t, got, "ok", "removed", "preview_id", "secrets_exposed")
	if got["removed"] != true || got["preview_id"] != "prv_0123456789abcdef0123" {
		t.Errorf("body = %v", got)
	}

	resp, body = request(t, ts.Client(), http.MethodPost,
		ts.URL+"/v1/previews/prv_aaaaaaaaaaaaaaaaaaaa/remove",
		"test-token-0123456789", `{}`, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("idempotent status = %d body %s", resp.StatusCode, body)
	}
	got = decodeMap(t, body)
	assertKeys(t, got, "ok", "removed", "idempotent", "secrets_exposed")
	if got["removed"] != false || got["idempotent"] != true {
		t.Errorf("idempotent body = %v", got)
	}
}

func TestUnknownRouteAuthOrder(t *testing.T) {
	ts, _ := newHTTPRig(t)

	resp, body := request(t, ts.Client(), http.MethodGet, ts.URL+"/nope", "test-token-0123456789", "", nil)
	if resp.StatusCode != http.StatusNotFound || decodeMap(t, body)["error"] != "not_found" {
		t.Errorf("authorized unknown: status=%d body=%s", resp.StatusCode, body)
	}

	resp, body = request(t, ts.Client(), http.MethodPost, ts.URL+"/nope", "test-token-0123456789", `{`, nil)
	if resp.StatusCode != http.StatusBadRequest || decodeMap(t, body)["error"] != "invalid_json" {
		t.Errorf("invalid json unknown: status=%d body=%s", resp.StatusCode, body)
	}
}

func TestMethodNotAllowed(t *testing.T) {
	ts, _ := newHTTPRig(t)
	// The legacy BaseHTTPRequestHandler answered 501 HTML for undefined
	// methods; the Go router answers the same JSON 404 as any unknown route.
	resp, body := request(t, ts.Client(), http.MethodPut, ts.URL+"/health", "", "", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("status = %d, want 404", resp.StatusCode)
	}
	if decodeMap(t, body)["error"] != "not_found" {
		t.Errorf("body = %s", body)
	}
}

func TestBodyTooLarge(t *testing.T) {
	rig := newTestRig(t)
	rig.cfg.MaxBodyBytes = 1024
	ts := startHTTP(t, rig)

	body := `{"preview_id":"prv_0123456789abcdef0123","pad":"` + strings.Repeat("x", 2048) + `"}`
	resp, payload := request(t, ts.Client(), http.MethodPost, ts.URL+"/v1/previews",
		"test-token-0123456789", body, nil)
	if resp.StatusCode != http.StatusBadRequest || decodeMap(t, payload)["error"] != "request_too_large" {
		t.Errorf("status=%d body=%s", resp.StatusCode, payload)
	}
}

func TestBusyWire(t *testing.T) {
	rig := newTestRig(t)
	rig.cfg.MaxConcurrentPreviews = 1
	rig.svc.sem = make(chan struct{}, 1)
	rig.docker.createStarted = make(chan struct{}, 1)
	rig.docker.createBlock = make(chan struct{})
	ts := startHTTP(t, rig)

	first := make(chan struct{})
	go func() {
		defer close(first)
		request(t, ts.Client(), http.MethodPost, ts.URL+"/v1/previews",
			"test-token-0123456789", createBody(), nil)
	}()
	select {
	case <-rig.docker.createStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("first create never reached docker")
	}

	second := strings.Replace(createBody(), "prv_0123456789abcdef0123", "prv_bbbbbbbbbbbbbbbbbbbb", 1)
	resp, body := request(t, ts.Client(), http.MethodPost, ts.URL+"/v1/previews",
		"test-token-0123456789", second, nil)
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status = %d body %s", resp.StatusCode, body)
	}
	if got := resp.Header.Get("Retry-After"); got != "1" {
		t.Errorf("Retry-After = %q", got)
	}
	if decodeMap(t, body)["error"] != "busy" {
		t.Errorf("body = %s", body)
	}

	close(rig.docker.createBlock)
	select {
	case <-first:
	case <-time.After(2 * time.Second):
		t.Fatal("first create did not finish")
	}
}

func TestMetricsWire(t *testing.T) {
	ts, _ := newHTTPRig(t)
	resp, body := request(t, ts.Client(), http.MethodGet, ts.URL+"/metrics", "", "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d body %s", resp.StatusCode, body)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Errorf("content-type = %q", ct)
	}
	for _, want := range []string{
		"cloudiff_preview_executor_info",
		"cloudiff_preview_executor_requests_total",
		"cloudiff_preview_executor_request_duration_seconds_bucket",
		"cloudiff_preview_executor_previews{status=\"active\"}",
	} {
		if !bytes.Contains(body, []byte(want)) {
			t.Errorf("metrics missing %q", want)
		}
	}
}
