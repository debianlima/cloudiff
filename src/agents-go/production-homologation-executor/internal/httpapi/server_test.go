package httpapi_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"cloudiff.dev/agents/production-homologation-executor/internal/domain"
	"cloudiff.dev/agents/production-homologation-executor/internal/homologation"
	"cloudiff.dev/agents/production-homologation-executor/internal/httpapi"
	"cloudiff.dev/agents/production-homologation-executor/internal/metrics"
	"cloudiff.dev/agents/production-homologation-executor/internal/testkit"
)

const (
	testToken = "s3cret-token"
	testImage = "sha256:" + "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
)

type harness struct {
	server *httptest.Server
	rt     *testkit.FakeRuntime
	store  *testkit.FakeStore
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	return newHarnessWith(t, httpapi.Options{})
}

func newHarnessWith(t *testing.T, overrides httpapi.Options) *harness {
	t.Helper()
	rt := testkit.NewFakeRuntime()
	store := testkit.NewFakeStore()
	registry := metrics.New("test")
	svc, err := homologation.New(store, rt, homologation.Options{
		Now:     func() time.Time { return time.Unix(1700000000, 0) },
		Sleep:   func(context.Context, time.Duration) error { return nil },
		Metrics: registry,
	})
	if err != nil {
		t.Fatalf("homologation.New: %v", err)
	}
	opts := httpapi.Options{
		Service:      svc,
		Token:        testToken,
		ProjectSlug:  domain.DefaultProjectSlug,
		MaxBodyBytes: 64 << 10,
		Metrics:      registry,
	}
	// Honour every override the caller set; the previous version silently
	// dropped all but MaxBodyBytes.
	if overrides.Service != nil {
		opts.Service = overrides.Service
	}
	if overrides.Token != "" {
		opts.Token = overrides.Token
	}
	if overrides.ProjectSlug != "" {
		opts.ProjectSlug = overrides.ProjectSlug
	}
	if overrides.Metrics != nil {
		opts.Metrics = overrides.Metrics
	}
	if overrides.MaxBodyBytes > 0 {
		opts.MaxBodyBytes = overrides.MaxBodyBytes
	}
	opts.Logger = overrides.Logger
	opts.ReadyTimeout = overrides.ReadyTimeout
	srv, err := httpapi.New(opts)
	if err != nil {
		t.Fatalf("httpapi.New: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return &harness{server: ts, rt: rt, store: store}
}

func (h *harness) do(t *testing.T, method, path, token, body string) (*http.Response, []byte) {
	t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, h.server.URL+path, reader)
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := h.server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, raw
}

func deployBody(id string) string {
	return fmt.Sprintf(`{"project_slug":%q,"artifact_image_id":%q,"execution_id":%q}`,
		domain.DefaultProjectSlug, testImage, id)
}

func rollbackBody(id string) string {
	return fmt.Sprintf(`{"project_slug":%q,"execution_id":%q}`, domain.DefaultProjectSlug, id)
}

func decode(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
	return m
}

func assertJSONHeaders(t *testing.T, resp *http.Response) {
	t.Helper()
	if got := resp.Header.Get("Content-Type"); got != "application/json" {
		t.Fatalf("Content-Type = %q", got)
	}
	if got := resp.Header.Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control = %q", got)
	}
	if got := resp.Header.Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("X-Content-Type-Options = %q", got)
	}
	if resp.Header.Get("Content-Length") == "" {
		t.Fatal("missing Content-Length")
	}
}

func TestHealthIsPublicAndMatchesPythonBody(t *testing.T) {
	h := newHarness(t)
	for _, path := range []string{"/health", "/healthz"} {
		resp, raw := h.do(t, http.MethodGet, path, "", "")
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s status = %d", path, resp.StatusCode)
		}
		assertJSONHeaders(t, resp)
		want := `{"ok":true,"service":"production-homologation-executor","project_slug":"atalhos-cloudif-iff1860746","atomic_switch":true,"secrets_exposed":false}`
		if string(raw) != want {
			t.Fatalf("%s body\n got: %s\nwant: %s", path, raw, want)
		}
	}
}

func TestProtectedRoutesRequireBearer(t *testing.T) {
	h := newHarness(t)
	cases := []struct {
		method, path, token, body string
	}{
		{http.MethodGet, "/v1/status", "", ""},
		{http.MethodGet, "/v1/status", "wrong", ""},
		{http.MethodPost, "/v1/deploy", "", deployBody(testkit.ExecID(1))},
		{http.MethodPost, "/v1/rollback", "", rollbackBody(testkit.RollbackID(1))},
	}
	for _, tc := range cases {
		resp, raw := h.do(t, tc.method, tc.path, tc.token, tc.body)
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("%s %s status = %d, body %s", tc.method, tc.path, resp.StatusCode, raw)
		}
		if got := decode(t, raw)["error"]; got != "unauthorized" {
			t.Fatalf("error = %v", got)
		}
	}
}

func TestEmptyConfiguredTokenFailsClosed(t *testing.T) {
	rt := testkit.NewFakeRuntime()
	svc, err := homologation.New(testkit.NewFakeStore(), rt, homologation.Options{})
	if err != nil {
		t.Fatal(err)
	}
	srv, err := httpapi.New(httpapi.Options{Service: svc, Token: "", Metrics: metrics.New("test")})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	resp, err := ts.Client().Get(ts.URL + "/v1/status")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", resp.StatusCode)
	}
}

func TestUnknownPathsFollowPythonAuthOrder(t *testing.T) {
	h := newHarness(t)
	resp, raw := h.do(t, http.MethodGet, "/nope", "", "")
	if resp.StatusCode != http.StatusUnauthorized || decode(t, raw)["error"] != "unauthorized" {
		t.Fatalf("unauthenticated unknown GET = %d %s", resp.StatusCode, raw)
	}
	resp, raw = h.do(t, http.MethodGet, "/nope", testToken, "")
	if resp.StatusCode != http.StatusNotFound || decode(t, raw)["error"] != "not_found" {
		t.Fatalf("authenticated unknown GET = %d %s", resp.StatusCode, raw)
	}
	// Python parses the body before routing a POST; malformed JSON wins.
	resp, raw = h.do(t, http.MethodPost, "/nope", testToken, "{")
	if resp.StatusCode != http.StatusBadRequest || decode(t, raw)["error"] != "invalid_json" {
		t.Fatalf("malformed unknown POST = %d %s", resp.StatusCode, raw)
	}
	resp, raw = h.do(t, http.MethodPost, "/nope", testToken, "{}")
	if resp.StatusCode != http.StatusNotFound || decode(t, raw)["error"] != "not_found" {
		t.Fatalf("valid unknown POST = %d %s", resp.StatusCode, raw)
	}
}

func TestInvalidJSON(t *testing.T) {
	h := newHarness(t)
	for _, body := range []string{"{", "not json", ""} {
		resp, raw := h.do(t, http.MethodPost, "/v1/deploy", testToken, body)
		want := http.StatusBadRequest
		wantCode := "invalid_json"
		if body == "" {
			// Python reads an empty body as {} and fails the key-set check.
			wantCode = "invalid_request"
		}
		if resp.StatusCode != want || decode(t, raw)["error"] != wantCode {
			t.Fatalf("body %q: %d %s, want %d %s", body, resp.StatusCode, raw, want, wantCode)
		}
	}
}

func TestDeployValidationCodes(t *testing.T) {
	h := newHarness(t)
	cases := []struct {
		name string
		body string
		code string
	}{
		{"extra key", `{"project_slug":"atalhos-cloudif-iff1860746","artifact_image_id":"` + testImage + `","execution_id":"` + testkit.ExecID(1) + `","x":1}`, "invalid_request"},
		{"missing key", `{"project_slug":"atalhos-cloudif-iff1860746"}`, "invalid_request"},
		{"non object", `["x"]`, "invalid_request"},
		{"wrong project", deployBodyFor("other", testImage, testkit.ExecID(1)), "project_not_allowed"},
		{"bad execution", deployBodyFor(domain.DefaultProjectSlug, testImage, "exe_1"), "invalid_execution_id"},
		{"bad image", deployBodyFor(domain.DefaultProjectSlug, "nginx:latest", testkit.ExecID(1)), "invalid_image_id"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp, raw := h.do(t, http.MethodPost, "/v1/deploy", testToken, tc.body)
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("status = %d, body %s", resp.StatusCode, raw)
			}
			if got := decode(t, raw)["error"]; got != tc.code {
				t.Fatalf("error = %v, want %s", got, tc.code)
			}
		})
	}
}

func deployBodyFor(slug, image, id string) string {
	return fmt.Sprintf(`{"project_slug":%q,"artifact_image_id":%q,"execution_id":%q}`, slug, image, id)
}

func TestDeployStatusRollbackContract(t *testing.T) {
	h := newHarness(t)
	id1 := testkit.ExecID(0x31)
	resp, raw := h.do(t, http.MethodPost, "/v1/deploy", testToken, deployBody(id1))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("deploy status = %d, body %s", resp.StatusCode, raw)
	}
	assertJSONHeaders(t, resp)
	if strings.Contains(string(raw), "\n") {
		t.Fatal("response is not compact JSON")
	}
	first := decode(t, raw)
	if first["ok"] != true || first["status"] != "active" || first["idempotent"] != false {
		t.Fatalf("first deploy = %v", first)
	}
	if first["release_id"] != float64(1) {
		t.Fatalf("release_id = %v", first["release_id"])
	}
	if first["container_name"] != domain.ContainerName(id1) {
		t.Fatalf("container_name = %v", first["container_name"])
	}
	if first["previous_release_id"] != nil {
		t.Fatalf("previous_release_id = %v", first["previous_release_id"])
	}
	runtimePolicy, ok := first["runtime"].(map[string]any)
	if !ok || runtimePolicy["user"] != domain.ContainerUser || runtimePolicy["read_only"] != true {
		t.Fatalf("runtime = %v", first["runtime"])
	}
	if _, ok := runtimePolicy["published_ports"].([]any); !ok {
		t.Fatalf("published_ports = %v", runtimePolicy["published_ports"])
	}

	// Idempotent replay returns the stored row shape.
	resp, raw = h.do(t, http.MethodPost, "/v1/deploy", testToken, deployBody(id1))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("replay status = %d", resp.StatusCode)
	}
	replay := decode(t, raw)
	if replay["idempotent"] != true || replay["secrets_exposed"] != false {
		t.Fatalf("replay = %v", replay)
	}
	for _, key := range []string{"id", "execution_id", "project_slug", "image_id", "container_name", "status", "created_at", "activated_at", "removed_at", "previous_release_id", "health_sha256", "result"} {
		if _, ok := replay[key]; !ok {
			t.Fatalf("replay missing %q: %v", key, replay)
		}
	}
	if _, ok := replay["result"].(map[string]any); !ok {
		t.Fatalf("result = %v", replay["result"])
	}

	// Second release, then rollback to the first.
	id2 := testkit.ExecID(0x32)
	resp, raw = h.do(t, http.MethodPost, "/v1/deploy", testToken, deployBody(id2))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("second deploy = %d %s", resp.StatusCode, raw)
	}
	second := decode(t, raw)
	if second["previous_release_id"] != float64(1) || second["rollback_ready"] != true {
		t.Fatalf("second deploy = %v", second)
	}

	resp, raw = h.do(t, http.MethodGet, "/v1/status", testToken, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	status := decode(t, raw)
	cur, ok := status["current"].(map[string]any)
	if !ok {
		t.Fatalf("current = %v", status["current"])
	}
	if cur["id"] != float64(2) || cur["container_name"] != domain.ContainerName(id2) {
		t.Fatalf("current = %v", cur)
	}
	if _, ok := cur["result_json"].(string); !ok {
		t.Fatalf("result_json = %v", cur["result_json"])
	}
	history, ok := status["history"].([]any)
	if !ok || len(history) != 2 {
		t.Fatalf("history = %v", status["history"])
	}
	if status["public_path"] != "/production-homologation/"+domain.DefaultProjectSlug+"/" {
		t.Fatalf("public_path = %v", status["public_path"])
	}
	if status["secrets_exposed"] != false {
		t.Fatalf("secrets_exposed = %v", status["secrets_exposed"])
	}

	resp, raw = h.do(t, http.MethodPost, "/v1/rollback", testToken, rollbackBody(testkit.RollbackID(0x41)))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("rollback = %d %s", resp.StatusCode, raw)
	}
	rolled := decode(t, raw)
	if rolled["status"] != "rolled_back" || rolled["from_release_id"] != float64(2) || rolled["to_release_id"] != float64(1) {
		t.Fatalf("rollback = %v", rolled)
	}
	if rolled["atomic_switch"] != true || rolled["secrets_exposed"] != false {
		t.Fatalf("rollback flags = %v", rolled)
	}
}

func TestOperationalErrorIs502WithoutDetail(t *testing.T) {
	h := newHarness(t)
	h.rt.CreateErr = fmt.Errorf("docker: permission denied on /var/run/docker.sock")
	resp, raw := h.do(t, http.MethodPost, "/v1/deploy", testToken, deployBody(testkit.ExecID(0x51)))
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d, body %s", resp.StatusCode, raw)
	}
	body := decode(t, raw)
	if body["error"] != "operation_failed" || body["secrets_exposed"] != false {
		t.Fatalf("body = %v", body)
	}
	if strings.Contains(string(raw), "permission denied") {
		t.Fatal("internal docker error leaked to the client")
	}
}

func TestRollbackValidationOverHTTP(t *testing.T) {
	h := newHarness(t)
	resp, raw := h.do(t, http.MethodPost, "/v1/rollback", testToken, rollbackBody(testkit.RollbackID(1)))
	if resp.StatusCode != http.StatusBadRequest || decode(t, raw)["error"] != "current_release_missing" {
		t.Fatalf("rollback = %d %s", resp.StatusCode, raw)
	}
}

func TestMethodNotAllowed(t *testing.T) {
	h := newHarness(t)
	req, err := http.NewRequest(http.MethodPut, h.server.URL+"/health", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := h.server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	if got := resp.Header.Get("Allow"); got != "GET, POST" {
		t.Fatalf("Allow = %q", got)
	}
}

func TestPayloadTooLarge(t *testing.T) {
	h := newHarnessWith(t, httpapi.Options{MaxBodyBytes: 16})
	resp, raw := h.do(t, http.MethodPost, "/v1/deploy", testToken, deployBody(testkit.ExecID(1)))
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, body %s", resp.StatusCode, raw)
	}
	if decode(t, raw)["error"] != "payload_too_large" {
		t.Fatalf("body = %s", raw)
	}
}

func TestReadiness(t *testing.T) {
	h := newHarness(t)
	resp, raw := h.do(t, http.MethodGet, "/readyz", "", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("ready = %d %s", resp.StatusCode, raw)
	}
	if decode(t, raw)["ok"] != true {
		t.Fatalf("body = %s", raw)
	}
	h.rt.PingErr = fmt.Errorf("daemon down")
	resp, raw = h.do(t, http.MethodGet, "/readyz", "", "")
	if resp.StatusCode != http.StatusServiceUnavailable || decode(t, raw)["error"] != "not_ready" {
		t.Fatalf("not ready = %d %s", resp.StatusCode, raw)
	}
}

func TestMetricsEndpoint(t *testing.T) {
	h := newHarness(t)
	h.do(t, http.MethodGet, "/health", "", "")
	h.do(t, http.MethodGet, "/v1/status", "", "")
	h.do(t, http.MethodPost, "/v1/deploy", testToken, deployBody(testkit.ExecID(0x61)))
	resp, raw := h.do(t, http.MethodGet, "/metrics", "", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("metrics = %d", resp.StatusCode)
	}
	if got := resp.Header.Get("Content-Type"); !strings.HasPrefix(got, "text/plain") {
		t.Fatalf("Content-Type = %q", got)
	}
	body := string(raw)
	for _, want := range []string{
		`cloudif_build_info{service="production-homologation-executor",version="test"} 1`,
		`cloudif_http_requests_total{route="/health",code="200"}`,
		`cloudif_http_requests_total{route="/v1/status",code="401"}`,
		`cloudif_http_requests_total{route="/v1/deploy",code="200"}`,
		`cloudif_jobs_total{role="homologation",job="deploy",result="succeeded"} 1`,
		`cloudif_job_duration_seconds_count{role="homologation",job="deploy"} 1`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("metrics missing %q\n%s", want, body)
		}
	}
}

func TestDeployRequestMustBeObject(t *testing.T) {
	h := newHarness(t)
	resp, raw := h.do(t, http.MethodPost, "/v1/deploy", testToken, `"string"`)
	if resp.StatusCode != http.StatusBadRequest || decode(t, raw)["error"] != "invalid_request" {
		t.Fatalf("string body = %d %s", resp.StatusCode, raw)
	}
	resp, raw = h.do(t, http.MethodPost, "/v1/deploy", testToken, `null`)
	if resp.StatusCode != http.StatusBadRequest || decode(t, raw)["error"] != "invalid_request" {
		t.Fatalf("null body = %d %s", resp.StatusCode, raw)
	}
}

// ctxProbeService records whether the mutating handlers detached the request
// context: a client disconnect must not abort an in-flight alias switch.
type ctxProbeService struct {
	deployCanceled   atomic.Bool
	rollbackCanceled atomic.Bool
}

func (s *ctxProbeService) Deploy(ctx context.Context, req domain.DeployRequest) (domain.DeployOutcome, error) {
	s.deployCanceled.Store(ctx.Err() != nil)
	return domain.DeployOutcome{Created: &domain.DeployResponse{}}, nil
}

func (s *ctxProbeService) Rollback(ctx context.Context, req domain.RollbackRequest) (domain.RollbackResponse, error) {
	s.rollbackCanceled.Store(ctx.Err() != nil)
	return domain.RollbackResponse{}, nil
}

func (s *ctxProbeService) Status(ctx context.Context) (domain.StatusResponse, error) {
	return domain.StatusResponse{}, nil
}

func (s *ctxProbeService) Ready(ctx context.Context) error { return nil }

func TestMutatingOperationsIgnoreClientDisconnect(t *testing.T) {
	probe := &ctxProbeService{}
	srv, err := httpapi.New(httpapi.Options{Service: probe, Token: testToken, Metrics: metrics.New("test")})
	if err != nil {
		t.Fatalf("httpapi.New: %v", err)
	}
	cases := []struct {
		path string
		body string
	}{
		{"/v1/deploy", deployBody(testkit.ExecID(1))},
		{"/v1/rollback", rollbackBody(testkit.RollbackID(1))},
	}
	for _, tc := range cases {
		ctx, cancel := context.WithCancel(context.Background())
		cancel() // the client is already gone
		req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body)).WithContext(ctx)
		req.Header.Set("Authorization", "Bearer "+testToken)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s status = %d, body %s", tc.path, rec.Code, rec.Body.String())
		}
	}
	if probe.deployCanceled.Load() {
		t.Fatal("deploy saw a canceled context: a disconnect would abort the alias switch")
	}
	if probe.rollbackCanceled.Load() {
		t.Fatal("rollback saw a canceled context: a disconnect would abort the alias switch")
	}
}

// TestWrongJSONTypesFollowDocumentedDifference pins the deliberate divergence
// from the Python executor for payloads the broker never sends: Python raises
// TypeError inside set()/re.fullmatch and answers 502 operation_failed, while
// the Go service answers the validation envelope (CONTRACT.md §9, item 6).
// These cases are pinned so a future refactor cannot silently flip them.
func TestWrongJSONTypesFollowDocumentedDifference(t *testing.T) {
	h := newHarness(t)
	cases := []struct {
		name string
		body string
		code string
	}{
		{"numeric project_slug", `{"project_slug":7,"artifact_image_id":"` + testImage + `","execution_id":"` + testkit.ExecID(1) + `"}`, "project_not_allowed"},
		{"numeric execution_id", `{"project_slug":"` + domain.DefaultProjectSlug + `","artifact_image_id":"` + testImage + `","execution_id":123}`, "invalid_execution_id"},
		{"boolean execution_id", `{"project_slug":"` + domain.DefaultProjectSlug + `","artifact_image_id":"` + testImage + `","execution_id":true}`, "invalid_execution_id"},
		{"numeric artifact_image_id", `{"project_slug":"` + domain.DefaultProjectSlug + `","artifact_image_id":4242,"execution_id":"` + testkit.ExecID(1) + `"}`, "invalid_image_id"},
		{"array carrying the exact keys", `["project_slug","artifact_image_id","execution_id"]`, "invalid_request"},
		{"null body", `null`, "invalid_request"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp, raw := h.do(t, http.MethodPost, "/v1/deploy", testToken, tc.body)
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400 (Python answers 502 for some of these)", resp.StatusCode)
			}
			if got := decode(t, raw)["error"]; got != tc.code {
				t.Fatalf("error = %v, want %s", got, tc.code)
			}
		})
	}
}

// TestQueryStringIsIgnoredInRouting pins CONTRACT.md §9 item 8: Python
// compared the raw self.path, the Go router matches on the path component.
func TestQueryStringIsIgnoredInRouting(t *testing.T) {
	h := newHarness(t)
	resp, raw := h.do(t, http.MethodGet, "/v1/status?probe=1", testToken, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status with query = %d %s", resp.StatusCode, raw)
	}
	resp, raw = h.do(t, http.MethodGet, "/health?probe=1", "", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("health with query = %d %s", resp.StatusCode, raw)
	}
}
