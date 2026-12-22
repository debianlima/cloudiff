package httpapi

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/debianlima/cloudiff/agents/production-public-executor/internal/executor"
)

const testToken = "test-token"

type fakeService struct {
	deployReq  executor.DeployRequest
	deployResp *executor.DeployResponse
	deployErr  error

	rollbackReq  executor.RollbackRequest
	rollbackResp *executor.RollbackResponse
	rollbackErr  error

	statusResp *executor.StatusResponse
	statusErr  error
	readyErr   error

	deployCalls   int
	rollbackCalls int
	statusCalls   int
	panicStatus   bool
}

func (f *fakeService) Deploy(_ context.Context, req executor.DeployRequest) (*executor.DeployResponse, error) {
	f.deployCalls++
	f.deployReq = req
	return f.deployResp, f.deployErr
}

func (f *fakeService) Rollback(_ context.Context, req executor.RollbackRequest) (*executor.RollbackResponse, error) {
	f.rollbackCalls++
	f.rollbackReq = req
	return f.rollbackResp, f.rollbackErr
}

func (f *fakeService) Status(context.Context) (*executor.StatusResponse, error) {
	f.statusCalls++
	if f.panicStatus {
		panic("boom")
	}
	return f.statusResp, f.statusErr
}

func (f *fakeService) Ready() error { return f.readyErr }

func newTestHandler(svc Executor, metrics *Metrics) http.Handler {
	if metrics == nil {
		metrics = NewMetrics("test", "go-test")
	}
	return New(Options{
		Service:     svc,
		Token:       testToken,
		ProjectSlug: "atalhos-cloudif-iff1860746",
		Logger:      slog.New(slog.NewTextHandler(io.Discard, nil)),
		MaxBody:     1024,
		Metrics:     metrics,
		Version:     "test",
	})
}

func do(t *testing.T, h http.Handler, method, target, body string, auth bool) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	if auth {
		req.Header.Set("Authorization", "Bearer "+testToken)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestHealthDoesNotRequireAuth(t *testing.T) {
	h := newTestHandler(&fakeService{}, nil)
	for _, path := range []string{"/health", "/healthz"} {
		rec := do(t, h, http.MethodGet, path, "", false)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s status = %d", path, rec.Code)
		}
		if got, want := rec.Body.String(), `{"ok":true,"service":"production-public-executor"}`; got != want {
			t.Fatalf("%s body = %s", path, got)
		}
		if rec.Header().Get("Content-Type") != "application/json" {
			t.Fatalf("%s content-type = %s", path, rec.Header().Get("Content-Type"))
		}
		if rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s cache-control = %s", path, rec.Header().Get("Cache-Control"))
		}
	}
}

func TestReadyz(t *testing.T) {
	svc := &fakeService{readyErr: errors.New("docker down")}
	h := newTestHandler(svc, nil)
	rec := do(t, h, http.MethodGet, "/readyz", "", false)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d", rec.Code)
	}
	if got, want := rec.Body.String(), `{"ok":false,"ready":false,"error":"not_ready"}`; got != want {
		t.Fatalf("body = %s", got)
	}

	svc.readyErr = nil
	rec = do(t, h, http.MethodGet, "/readyz", "", false)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if got, want := rec.Body.String(), `{"ok":true,"ready":true,"service":"production-public-executor"}`; got != want {
		t.Fatalf("body = %s", got)
	}
}

func TestMetricsEndpoint(t *testing.T) {
	metrics := NewMetrics("v1", "go-test")
	h := newTestHandler(&fakeService{
		statusResp: &executor.StatusResponse{OK: true, History: []executor.HistoryView{}},
	}, metrics)
	do(t, h, http.MethodGet, "/health", "", false)
	do(t, h, http.MethodGet, "/v1/status", "", true)
	rec := do(t, h, http.MethodGet, "/metrics", "", false)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Fatalf("content-type = %s", ct)
	}
	body := rec.Body.String()
	for _, want := range []string{
		"cloudiff_production_public_requests_total",
		`route="/health"`,
		`route="/v1/status"`,
		"cloudiff_production_public_ready 1",
		"cloudiff_production_public_build_info",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("metrics missing %q:\n%s", want, body)
		}
	}
}

func TestAuthIsRequiredBeforeRouting(t *testing.T) {
	h := newTestHandler(&fakeService{}, nil)
	for _, path := range []string{"/v1/status", "/v1/deploy", "/v1/rollback", "/unknown"} {
		rec := do(t, h, http.MethodGet, path, "", false)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s status = %d", path, rec.Code)
		}
		if got, want := rec.Body.String(), `{"ok":false,"error":"unauthorized"}`; got != want {
			t.Fatalf("%s body = %s", path, got)
		}
	}
	// A wrong token is also unauthorized.
	req := httptest.NewRequest(http.MethodGet, "/v1/status", nil)
	req.Header.Set("Authorization", "Bearer wrong")
	out := httptest.NewRecorder()
	h.ServeHTTP(out, req)
	if out.Code != http.StatusUnauthorized {
		t.Fatalf("wrong token status = %d", out.Code)
	}
}

func TestStatusAndUnknownGet(t *testing.T) {
	metrics := NewMetrics("test", "go")
	svc := &fakeService{statusResp: &executor.StatusResponse{
		OK:             true,
		ProjectSlug:    "atalhos-cloudif-iff1860746",
		History:        []executor.HistoryView{},
		PublicURL:      "https://example.test/p/",
		PublicTraffic:  false,
		SecretsExposed: false,
	}}
	h := newTestHandler(svc, metrics)
	rec := do(t, h, http.MethodGet, "/v1/status", "", true)
	if rec.Code != http.StatusOK || svc.statusCalls != 1 {
		t.Fatalf("status = %d calls = %d", rec.Code, svc.statusCalls)
	}
	if !strings.Contains(rec.Body.String(), `"current":null`) {
		t.Fatalf("body = %s", rec.Body.String())
	}

	rec = do(t, h, http.MethodGet, "/nope", "", true)
	if rec.Code != http.StatusNotFound || rec.Body.String() != `{"ok":false,"error":"not_found"}` {
		t.Fatalf("unknown: %d %s", rec.Code, rec.Body.String())
	}
	// Python compares self.path including the query string.
	rec = do(t, h, http.MethodGet, "/v1/status?x=1", "", true)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("query status = %d", rec.Code)
	}
}

func TestDeploySuccessAndMetrics(t *testing.T) {
	releaseID := int64(7)
	svc := &fakeService{deployResp: &executor.DeployResponse{
		DeployCore: executor.DeployCore{OK: true, Status: "active", ContainerName: "c"},
		ReleaseID:  &releaseID,
	}}
	metrics := NewMetrics("test", "go")
	h := newTestHandler(svc, metrics)
	body := `{"project_slug":"atalhos-cloudif-iff1860746","artifact_image_id":"sha256:` + strings.Repeat("a", 64) + `","execution_id":"prd_` + strings.Repeat("b", 24) + `"}`
	rec := do(t, h, http.MethodPost, "/v1/deploy", body, true)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s", rec.Code, rec.Body.String())
	}
	if svc.deployCalls != 1 {
		t.Fatalf("calls = %d", svc.deployCalls)
	}
	if svc.deployReq.ExecutionID != "prd_"+strings.Repeat("b", 24) {
		t.Fatalf("request not decoded: %+v", svc.deployReq)
	}
	if !strings.Contains(rec.Body.String(), `"release_id":7`) || !strings.Contains(rec.Body.String(), `"idempotent":false`) {
		t.Fatalf("body = %s", rec.Body.String())
	}
	if !strings.Contains(metrics.Render(), `cloudiff_production_public_deploy_total{result="active"} 1`) {
		t.Fatalf("metrics:\n%s", metrics.Render())
	}

	svc.deployResp.Idempotent = true
	rec = do(t, h, http.MethodPost, "/v1/deploy", body, true)
	if rec.Code != http.StatusOK {
		t.Fatalf("replay status = %d", rec.Code)
	}
	if !strings.Contains(metrics.Render(), `cloudiff_production_public_deploy_total{result="idempotent"} 1`) {
		t.Fatalf("metrics:\n%s", metrics.Render())
	}
}

func TestDeployValidationIsHandledBeforeService(t *testing.T) {
	svc := &fakeService{}
	h := newTestHandler(svc, nil)
	cases := []string{
		`{}`,
		`{"project_slug":"wrong","artifact_image_id":"sha256:` + strings.Repeat("a", 64) + `","execution_id":"prd_` + strings.Repeat("b", 24) + `"}`,
		`{"project_slug":"atalhos-cloudif-iff1860746","artifact_image_id":"bad","execution_id":"prd_` + strings.Repeat("b", 24) + `"}`,
	}
	for _, body := range cases {
		rec := do(t, h, http.MethodPost, "/v1/deploy", body, true)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("body %s status = %d", body, rec.Code)
		}
	}
	if svc.deployCalls != 0 {
		t.Fatalf("service called %d times for invalid input", svc.deployCalls)
	}
}

func TestMalformedJSONAndOversizedBody(t *testing.T) {
	h := newTestHandler(&fakeService{}, nil)
	rec := do(t, h, http.MethodPost, "/v1/deploy", `{not-json`, true)
	if rec.Code != http.StatusBadRequest || rec.Body.String() != `{"ok":false,"error":"invalid_json"}` {
		t.Fatalf("malformed: %d %s", rec.Code, rec.Body.String())
	}
	// The body limit is 1024 bytes in the test handler.
	rec = do(t, h, http.MethodPost, "/v1/deploy", `{"x":"`+strings.Repeat("y", 2000)+`"}`, true)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized: %d %s", rec.Code, rec.Body.String())
	}
}

func TestUnknownPostStillParsesBody(t *testing.T) {
	h := newTestHandler(&fakeService{}, nil)
	validEmpty := `{}`
	rec := do(t, h, http.MethodPost, "/nope", validEmpty, true)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d", rec.Code)
	}
	rec = do(t, h, http.MethodPost, "/nope", `{bad`, true)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("malformed unknown status = %d", rec.Code)
	}
}

func TestErrorMapping(t *testing.T) {
	svc := &fakeService{deployErr: &executor.ValidationError{Code: "image_not_rootless"}}
	h := newTestHandler(svc, nil)
	body := `{"project_slug":"atalhos-cloudif-iff1860746","artifact_image_id":"sha256:` + strings.Repeat("a", 64) + `","execution_id":"prd_` + strings.Repeat("b", 24) + `"}`
	rec := do(t, h, http.MethodPost, "/v1/deploy", body, true)
	if rec.Code != http.StatusBadRequest || rec.Body.String() != `{"ok":false,"error":"image_not_rootless"}` {
		t.Fatalf("validation: %d %s", rec.Code, rec.Body.String())
	}

	svc.deployErr = &executor.ExecutionError{Class: "RuntimeError", Detail: "external_health_mismatch"}
	rec = do(t, h, http.MethodPost, "/v1/deploy", body, true)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("execution status = %d", rec.Code)
	}
	if got, want := rec.Body.String(), `{"ok":false,"error":"RuntimeError","secrets_exposed":false}`; got != want {
		t.Fatalf("execution body = %s", got)
	}

	svc.deployErr = errors.New("unexpected")
	rec = do(t, h, http.MethodPost, "/v1/deploy", body, true)
	if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), `"error":"RuntimeError"`) {
		t.Fatalf("unknown error: %d %s", rec.Code, rec.Body.String())
	}
}

func TestMethodNotAllowed(t *testing.T) {
	h := newTestHandler(&fakeService{}, nil)
	for _, method := range []string{http.MethodPut, http.MethodDelete, http.MethodPatch} {
		rec := do(t, h, method, "/health", "", false)
		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("%s status = %d", method, rec.Code)
		}
		if got, want := rec.Body.String(), `{"ok":false,"error":"method_not_allowed"}`; got != want {
			t.Fatalf("%s body = %s", method, got)
		}
	}
}

func TestPanicIsContained(t *testing.T) {
	h := newTestHandler(&fakeService{panicStatus: true}, nil)
	rec := do(t, h, http.MethodGet, "/v1/status", "", true)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d", rec.Code)
	}
	if got, want := rec.Body.String(), `{"ok":false,"error":"RuntimeError","secrets_exposed":false}`; got != want {
		t.Fatalf("body = %s", got)
	}
}

func TestResponseIncludesRequestID(t *testing.T) {
	h := newTestHandler(&fakeService{}, nil)
	rec := do(t, h, http.MethodGet, "/health", "", false)
	if rec.Header().Get("X-Request-Id") == "" {
		t.Fatal("missing request id")
	}
}
