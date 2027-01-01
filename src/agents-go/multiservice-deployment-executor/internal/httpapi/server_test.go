package httpapi

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"cloudiff.local/agents/multiservice-deployment-executor/internal/config"
	"cloudiff.local/agents/multiservice-deployment-executor/internal/contract"
	"cloudiff.local/agents/multiservice-deployment-executor/internal/dockercmd"
	"cloudiff.local/agents/multiservice-deployment-executor/internal/executor"
	"cloudiff.local/agents/multiservice-deployment-executor/internal/jsonx"
	"cloudiff.local/agents/multiservice-deployment-executor/internal/metrics"
	"cloudiff.local/agents/multiservice-deployment-executor/internal/state"
	"cloudiff.local/agents/multiservice-deployment-executor/internal/testkit"
)

const (
	imageID      = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	digestA      = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	digestB      = "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
	deploymentID = "dep_0123456789abcdef01234567"
	token        = "test-token"
)

type fixture struct {
	server *Server
	runner *testkit.Runner
}

func testConfig(t *testing.T) config.Config {
	t.Helper()
	root := t.TempDir()
	return config.Config{
		Host: "127.0.0.1", Port: 18230, Token: token,
		StatePath: root + "/state.json", RunDir: root + "/run",
		BridgeRoot: root + "/bridges", SnapshotRoot: root + "/snapshots",
		RuntimeRoot: root + "/runtime", PreviewDataRoot: root + "/preview-data",
		SnapshotMaxBytes: 1 << 20, ArchiveAttempts: 1,
		HealthTimeout: 2_000_000_000, HealthPollInterval: 1,
		ReconfigureTimeout: 2_000_000_000, MaxConcurrentDeploys: 2,
	}
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	cfg := testConfig(t)
	store := state.NewMemory()
	runner := &testkit.Runner{}
	engine := executor.New(cfg, store, runner, metrics.New())
	server := New(cfg, engine, metrics.New(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	return &fixture{server: server, runner: runner}
}

func deployPayload(t *testing.T) map[string]any {
	t.Helper()
	variables := map[string]any{"web": map[string]any{"PORT": "3000"}}
	return map[string]any{
		"deployment_id":          deploymentID,
		"project_slug":           "demo",
		"environment":            "homologation",
		"build_job_id":           "build_0123456789abcdef01234567",
		"deployment_plan_digest": digestA,
		"build_plan_digest":      digestB,
		"config_revision":        7,
		"config_digest":          digestA,
		"toolchain_digest":       digestB,
		"archive_sha256":         digestA,
		"variables":              variables,
		"variables_digest":       contract.DigestOf(variables),
		"applications": []any{map[string]any{
			"service": "web", "image_id": imageID, "application_digest": digestA,
			"port": 3000, "healthcheck": "/health",
		}},
		"routes": []any{map[string]any{"pathPrefix": "/", "service": "web", "stripPrefix": false}},
	}
}

func imageDocument() string {
	labels := map[string]any{
		"org.cloudiff.kind":               "application",
		"org.cloudiff.project":            "demo",
		"org.cloudiff.service":            "web",
		"org.cloudiff.config-revision":    "7",
		"org.cloudiff.config-digest":      digestA,
		"org.cloudiff.toolchain-digest":   digestB,
		"org.cloudiff.archive-sha256":     digestA,
		"org.cloudiff.application-digest": digestA,
	}
	document := []any{map[string]any{
		"Id":     imageID,
		"Config": map[string]any{"User": "65532:65532", "Labels": labels},
	}}
	raw, _ := json.Marshal(document)
	return string(raw)
}

func containerDocument(name, hostPort string) string {
	labels := map[string]any{
		"org.cloudiff.deployment":  deploymentID,
		"org.cloudiff.environment": "homologation",
		"org.cloudiff.project":     "demo",
		"org.cloudiff.service":     "web",
	}
	document := []any{map[string]any{
		"Id":     "cid-app-1",
		"Name":   "/" + name,
		"Image":  imageID,
		"State":  map[string]any{"Running": true, "Status": "running"},
		"Config": map[string]any{"User": "65532:65532", "Labels": labels},
		"NetworkSettings": map[string]any{
			"Ports":    map[string]any{"3000/tcp": []any{map[string]any{"HostIp": "127.0.0.1", "HostPort": hostPort}}},
			"Networks": map[string]any{},
		},
	}}
	raw, _ := json.Marshal(document)
	return string(raw)
}

func probeServer(t *testing.T) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.WriteHeader(http.StatusOK)
		_, _ = writer.Write([]byte("ok"))
	}))
	t.Cleanup(server.Close)
	return server
}

func probePort(t *testing.T, server *httptest.Server) string {
	t.Helper()
	address := server.URL
	index := strings.LastIndex(address, ":")
	if index < 0 {
		t.Fatalf("unexpected url %s", address)
	}
	return address[index+1:]
}

func (f *fixture) do(t *testing.T, method, target string, body []byte, withAuth bool) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	request := httptest.NewRequest(method, target, reader)
	if withAuth {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	recorder := httptest.NewRecorder()
	f.server.Handler().ServeHTTP(recorder, request)
	response := recorder.Result()
	defer response.Body.Close()
	raw, _ := io.ReadAll(response.Body)
	var parsed map[string]any
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &parsed)
	}
	return recorder, parsed
}

func (f *fixture) wireHappyPath(t *testing.T, hostPort string) {
	t.Helper()
	name := "cloudif-dep-0123456789abcdef01234567-web"
	f.runner.
		OnPrefix("docker", []string{"network", "create"}, testkit.OK("")).
		OnPrefix("docker", []string{"image", "inspect"}, testkit.OK(imageDocument())).
		OnPrefix("docker", []string{"run"}, testkit.OK("cid-app-1\n")).
		OnPrefix("docker", []string{"inspect"}, testkit.OK(containerDocument(name, hostPort))).
		OnPrefix("docker", []string{"ps"}, testkit.OK(name+"\n")).
		OnPrefix("docker", []string{"stop"}, testkit.OK("")).
		OnPrefix("docker", []string{"version"}, testkit.OK("29.5.2\n"))
}

func TestHealthIsPublicAndExact(t *testing.T) {
	fixture := newFixture(t)
	recorder, body := fixture.do(t, http.MethodGet, "/health", nil, false)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d", recorder.Code)
	}
	if recorder.Header().Get("Cache-Control") != "no-store" || recorder.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("security headers missing: %v", recorder.Header())
	}
	if recorder.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("content type = %s", recorder.Header().Get("Content-Type"))
	}
	if body["service"] != "cloudif-multiservice-deployment-executor" || body["ok"] != true {
		t.Fatalf("unexpected health body: %v", body)
	}
	if body["portsLoopbackOnly"] != true || body["persistent"] != true || body["variableValuesReturned"] != false {
		t.Fatalf("health contract fields missing: %v", body)
	}
}

func TestLivenessReadinessAndMetrics(t *testing.T) {
	fixture := newFixture(t)
	fixture.runner.OnPrefix("docker", []string{"version"}, testkit.OK("29.5.2\n"))
	if code, _ := fixture.do(t, http.MethodGet, "/healthz", nil, false); code.Code != http.StatusOK {
		t.Fatalf("healthz = %d", code.Code)
	}
	if code, _ := fixture.do(t, http.MethodGet, "/readyz", nil, false); code.Code != http.StatusOK {
		t.Fatalf("readyz = %d", code.Code)
	}
	metricsRecorder, _ := fixture.do(t, http.MethodGet, "/metrics", nil, false)
	if metricsRecorder.Code != http.StatusOK || !strings.Contains(metricsRecorder.Body.String(), "cloudiff_executor_requests_total") {
		t.Fatalf("metrics missing: %d %s", metricsRecorder.Code, metricsRecorder.Body.String())
	}
}

func TestUnauthorizedShape(t *testing.T) {
	fixture := newFixture(t)
	recorder, body := fixture.do(t, http.MethodGet, "/v1/deployments/"+deploymentID, nil, false)
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d", recorder.Code)
	}
	errorBody, _ := body["error"].(map[string]any)
	if errorBody["code"] != "unauthorized" || errorBody["message"] != "Credencial interna inválida." || errorBody["documentation"] != "multiservice-deployment-v1" {
		t.Fatalf("unexpected error body: %v", body)
	}
	if _, hasDetail := errorBody["detail"]; hasDetail {
		t.Fatalf("unauthorized must not carry detail: %v", errorBody)
	}
}

func TestUnknownRouteAndQuerySemantics(t *testing.T) {
	fixture := newFixture(t)
	if recorder, _ := fixture.do(t, http.MethodGet, "/v1/nope", nil, true); recorder.Code != http.StatusNotFound {
		t.Fatalf("unknown GET = %d", recorder.Code)
	}
	payload, _ := jsonx.Marshal(deployPayload(t))
	if recorder, _ := fixture.do(t, http.MethodPost, "/v1/deployments?x=1", payload, true); recorder.Code != http.StatusNotFound {
		t.Fatalf("POST with query must be 404, got %d", recorder.Code)
	}
	if recorder, _ := fixture.do(t, http.MethodDelete, "/v1/deployments/"+deploymentID+"?x=1", nil, true); recorder.Code != http.StatusNotFound {
		t.Fatalf("DELETE with query must be 404, got %d", recorder.Code)
	}
}

func TestBodyLengthAndInvalidJSON(t *testing.T) {
	fixture := newFixture(t)
	recorder, body := fixture.do(t, http.MethodPost, "/v1/deployments", []byte("{"), true)
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("short body = %d", recorder.Code)
	}
	errorBody := body["error"].(map[string]any)
	if errorBody["code"] != "invalid_length" {
		t.Fatalf("unexpected code: %v", errorBody)
	}
	recorder, body = fixture.do(t, http.MethodPost, "/v1/deployments", []byte("{bad"), true)
	if recorder.Code != http.StatusInternalServerError {
		t.Fatalf("invalid json must be the generic 500, got %d", recorder.Code)
	}
	if body["error"].(map[string]any)["code"] != "deployment_executor_failed" {
		t.Fatalf("unexpected code: %v", body)
	}
}

func TestDeployHappyPathAndIdempotentReplay(t *testing.T) {
	fixture := newFixture(t)
	probe := probeServer(t)
	port := probePort(t, probe)
	fixture.wireHappyPath(t, port)
	payload, _ := jsonx.Marshal(deployPayload(t))

	recorder, body := fixture.do(t, http.MethodPost, "/v1/deployments", payload, true)
	if recorder.Code != http.StatusCreated {
		t.Fatalf("create = %d body=%v", recorder.Code, body)
	}
	if body["ok"] != true || body["deployment_id"] != deploymentID || body["status"] != "running" {
		t.Fatalf("unexpected response: %v", body)
	}
	if body["network_internal"] != false || body["ports_loopback_only"] != true || body["read_only"] != true || body["idempotent"] != false {
		t.Fatalf("security flags missing: %v", body)
	}
	services := body["services"].([]any)
	service := services[0].(map[string]any)
	if service["container_name"] != "cloudif-dep-0123456789abcdef01234567-web" {
		t.Fatalf("container name = %v", service["container_name"])
	}
	if _, leaked := service["host_port"]; leaked {
		t.Fatalf("host_port must not be returned: %v", service)
	}
	health := body["health"].(map[string]any)
	if health["cloudif-dep-0123456789abcdef01234567-web"].(map[string]any)["ok"] != true {
		t.Fatalf("probe failed: %v", health)
	}

	// The same deployment_id + plan must replay from state without a second run.
	recorder, body = fixture.do(t, http.MethodPost, "/v1/deployments", payload, true)
	if recorder.Code != http.StatusCreated {
		t.Fatalf("replay = %d", recorder.Code)
	}
	if body["idempotent"] != true {
		t.Fatalf("replay must be idempotent: %v", body)
	}
	if runs := fixture.runner.Count("docker", "run"); runs != 1 {
		t.Fatalf("expected one docker run, got %d", runs)
	}

	// GET status and runtime state.
	statusRecorder, status := fixture.do(t, http.MethodGet, "/v1/deployments/"+deploymentID, nil, true)
	if statusRecorder.Code != http.StatusOK || status["status"] != "running" {
		t.Fatalf("status = %d %v", statusRecorder.Code, status)
	}
	stateRecorder, stateBody := fixture.do(t, http.MethodGet, "/v1/projects/demo/runtime-state?environment=homologation", nil, true)
	if stateRecorder.Code != http.StatusOK || stateBody["count"] != float64(1) {
		t.Fatalf("runtime state = %d %v", stateRecorder.Code, stateBody)
	}
	states := stateBody["states"].([]any)
	entry := states[0].(map[string]any)
	if entry["deploymentId"] != deploymentID {
		t.Fatalf("runtime state entry: %v", entry)
	}
	if strings.Contains(fmt.Sprint(entry["variableNames"]), "3000") {
		t.Fatalf("runtime state must expose names, not values: %v", entry)
	}
}

func TestDeployRejectsImageLabelMismatch(t *testing.T) {
	fixture := newFixture(t)
	document := strings.Replace(imageDocument(), `"org.cloudiff.config-revision":"7"`, `"org.cloudiff.config-revision":"8"`, 1)
	fixture.runner.
		OnPrefix("docker", []string{"network", "create"}, testkit.OK("")).
		OnPrefix("docker", []string{"image", "inspect"}, testkit.OK(document))
	payload, _ := jsonx.Marshal(deployPayload(t))
	recorder, body := fixture.do(t, http.MethodPost, "/v1/deployments", payload, true)
	if recorder.Code != http.StatusConflict {
		t.Fatalf("status = %d body=%v", recorder.Code, body)
	}
	errorBody := body["error"].(map[string]any)
	if errorBody["code"] != "image_label_mismatch" {
		t.Fatalf("unexpected code: %v", errorBody)
	}
	if fixture.runner.Count("docker", "run") != 0 {
		t.Fatalf("no container may be created on label mismatch")
	}
}

func TestDeactivateAndRemove(t *testing.T) {
	fixture := newFixture(t)
	probe := probeServer(t)
	fixture.wireHappyPath(t, probePort(t, probe))
	payload, _ := jsonx.Marshal(deployPayload(t))
	if recorder, body := fixture.do(t, http.MethodPost, "/v1/deployments", payload, true); recorder.Code != http.StatusCreated {
		t.Fatalf("create = %d %v", recorder.Code, body)
	}
	deactivation, _ := jsonx.Marshal(map[string]any{
		"project_slug": "demo", "deployment_id": deploymentID, "reason": "maintenance",
	})
	recorder, body := fixture.do(t, http.MethodPost, "/v1/deployments/deactivate", deactivation, true)
	if recorder.Code != http.StatusOK || body["status"] != "inactive" {
		t.Fatalf("deactivate = %d %v", recorder.Code, body)
	}
	recorder, body = fixture.do(t, http.MethodPost, "/v1/deployments/deactivate", deactivation, true)
	if recorder.Code != http.StatusOK || body["idempotent"] != true {
		t.Fatalf("second deactivate must be idempotent: %d %v", recorder.Code, body)
	}
	recorder, body = fixture.do(t, http.MethodDelete, "/v1/deployments/"+deploymentID, nil, true)
	if recorder.Code != http.StatusOK || body["removed"] != true {
		t.Fatalf("delete = %d %v", recorder.Code, body)
	}
	recorder, body = fixture.do(t, http.MethodDelete, "/v1/deployments/"+deploymentID, nil, true)
	if recorder.Code != http.StatusOK || body["idempotent"] != true {
		t.Fatalf("second delete must be idempotent: %d %v", recorder.Code, body)
	}
}

func TestComposeProductionDeployIsBlocked(t *testing.T) {
	fixture := newFixture(t)
	payload, _ := jsonx.Marshal(map[string]any{
		"deployment_id": deploymentID, "project_slug": "demo", "environment": "production",
		"deployment_plan_digest": digestA, "config_revision": 1,
		"config_digest": digestA, "toolchain_digest": digestB,
		"variables": map[string]any{}, "variables_digest": contract.DigestOf(map[string]any{}),
		"routes": []any{},
	})
	recorder, body := fixture.do(t, http.MethodPost, "/v1/compose-snapshots/deploy", payload, true)
	if recorder.Code != http.StatusConflict {
		t.Fatalf("status = %d body=%v", recorder.Code, body)
	}
	if body["error"].(map[string]any)["code"] != "compose_production_requires_homologation_promotion" {
		t.Fatalf("unexpected code: %v", body)
	}
}

func TestDeployWithGlobalVariableScopePreservesReference500(t *testing.T) {
	fixture := newFixture(t)
	payload := deployPayload(t)
	variables := map[string]any{"": map[string]any{"GLOBAL": "1"}, "web": map[string]any{"PORT": "3000"}}
	payload["variables"] = variables
	payload["variables_digest"] = contract.DigestOf(variables)
	raw, _ := jsonx.Marshal(payload)
	recorder, body := fixture.do(t, http.MethodPost, "/v1/deployments", raw, true)
	if recorder.Code != http.StatusInternalServerError {
		t.Fatalf("reference quirk must surface as 500, got %d %v", recorder.Code, body)
	}
	if body["error"].(map[string]any)["code"] != "deployment_executor_failed" {
		t.Fatalf("unexpected code: %v", body)
	}
	if fixture.runner.Count("docker", "run") != 0 {
		t.Fatalf("no effect may run")
	}
}

func TestRuntimeStateValidation(t *testing.T) {
	fixture := newFixture(t)
	recorder, body := fixture.do(t, http.MethodGet, "/v1/projects/demo/runtime-state", nil, true)
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("status = %d", recorder.Code)
	}
	if body["error"].(map[string]any)["code"] != "invalid_environment" {
		t.Fatalf("unexpected code: %v", body)
	}
	recorder, body = fixture.do(t, http.MethodGet, "/v1/projects/demo/runtime-state?environment=production", nil, true)
	if recorder.Code != http.StatusOK || body["count"] != float64(0) {
		t.Fatalf("empty state = %d %v", recorder.Code, body)
	}
	if body["states"] == nil {
		t.Fatalf("states must be an empty array, not null: %v", body)
	}
}

var _ = dockercmd.Response{}
var _ = executor.MongoDBImageID

func TestReadinessFailsClosedWhenDockerUnavailable(t *testing.T) {
	fixture := newFixture(t)
	available := false
	fixture.runner.OnFunc(func(request dockercmd.Request) (dockercmd.Response, bool) {
		if request.Bin != "docker" || len(request.Args) < 1 || request.Args[0] != "version" {
			return dockercmd.Response{}, false
		}
		if available {
			return testkit.OK("29.10.1\n"), true
		}
		return testkit.Fail("Cannot connect to the Docker daemon", 1), true
	})

	recorder, body := fixture.do(t, http.MethodGet, "/readyz", nil, false)
	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("readyz without daemon = %d, want 503", recorder.Code)
	}
	if body["ok"] != false || body["docker"] != "unavailable" {
		t.Fatalf("readyz body = %v", body)
	}
	if recorder.Header().Get("Cache-Control") != "no-store" || recorder.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("readyz security headers missing: %v", recorder.Header())
	}

	// Liveness and the contract /health stay up; readiness must not turn a
	// transient Docker outage into a restart loop.
	if recorder, body = fixture.do(t, http.MethodGet, "/healthz", nil, false); recorder.Code != http.StatusOK || body["ok"] != true {
		t.Fatalf("healthz = %d %v", recorder.Code, body)
	}
	if recorder, body = fixture.do(t, http.MethodGet, "/health", nil, false); recorder.Code != http.StatusOK || body["ok"] != true {
		t.Fatalf("health = %d %v", recorder.Code, body)
	}
	if calls := fixture.runner.Count("docker", "version"); calls != 1 {
		t.Fatalf("expected one bounded docker version probe, got %d", calls)
	}

	// A daemon that recovers flips readiness back without a restart.
	available = true
	if recorder, body = fixture.do(t, http.MethodGet, "/readyz", nil, false); recorder.Code != http.StatusOK || body["docker"] != "ok" {
		t.Fatalf("readyz after recovery = %d %v", recorder.Code, body)
	}
}
