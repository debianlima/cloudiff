package integration

import (
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"cloudiff.local/agents/multiservice-deployment-executor/internal/config"
	"cloudiff.local/agents/multiservice-deployment-executor/internal/state"
)

// stateOpen keeps the state import local to the rollback rehearsal.
func stateOpen(path string) (*state.Store, error) { return state.Open(path) }

// TestScenario01ContractDeploy drives POST /v1/deployments against the real
// daemon and checks the wire contract: status, security headers, the fields the
// broker consumes, the container labels Docker actually applied, and that the
// published port is loopback-only.
func TestScenario01ContractDeploy(t *testing.T) {
	requireIntegration(t)
	h := newHarness(t, nil)
	req := deployRequest{DeploymentID: newDeploymentID(), ProjectSlug: "demo", Environment: "homologation"}
	req.ImageID = buildAppImage(t, h.box, imageSpecFor(req))
	h.box.trackDeployment(req.DeploymentID)
	h.box.trackProject(req.ProjectSlug)

	status, body, headers := h.do(http.MethodPost, "/v1/deployments", deployPayload(req))
	if status != http.StatusCreated {
		t.Fatalf("create = %d body=%v logs=%s", status, body, h.logs.String())
	}
	if headers.Get("Content-Type") != "application/json" || headers.Get("Cache-Control") != "no-store" || headers.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("security headers: %v", headers)
	}
	if body["ok"] != true || body["deployment_id"] != req.DeploymentID || body["status"] != "running" {
		t.Fatalf("unexpected body: %v", body)
	}
	if body["network_internal"] != false || body["ports_loopback_only"] != true || body["read_only"] != true || body["idempotent"] != false {
		t.Fatalf("security flags: %v", body)
	}
	services := body["services"].([]any)
	service := services[0].(map[string]any)
	name := containerName(req.DeploymentID, "web")
	if service["container_name"] != name {
		t.Fatalf("container name = %v want %s", service["container_name"], name)
	}
	if _, leaked := service["host_port"]; leaked {
		t.Fatalf("host_port must never be returned: %v", service)
	}
	routes := body["routes"].([]any)
	if len(routes) != 1 || routes[0].(map[string]any)["pathPrefix"] != "/" {
		t.Fatalf("routes must be serialised camelCase: %v", routes)
	}
	health := body["health"].(map[string]any)
	entry := health[name].(map[string]any)
	if entry["ok"] != true {
		t.Fatalf("probe failed: %v", health)
	}

	// Docker really applied the identity labels the rollback path relies on.
	raw := mustDocker(t, "inspect", name, "--format", "{{json .Config.Labels}}")
	for _, want := range []string{
		`"org.cloudiff.deployment":"` + req.DeploymentID + `"`,
		`"org.cloudiff.environment":"homologation"`,
		`"org.cloudiff.project":"demo"`,
		`"org.cloudiff.service":"web"`,
	} {
		if !strings.Contains(raw, want) {
			t.Fatalf("container labels missing %q: %s", want, raw)
		}
	}
	// Only the loopback publish the executor asked for exists.
	ports := mustDocker(t, "inspect", name, "--format", "{{json .NetworkSettings.Ports}}")
	if !strings.Contains(ports, "127.0.0.1") {
		t.Fatalf("published port is not loopback-only: %s", ports)
	}

	if ready := h.mustStatus(http.MethodGet, "/readyz", nil, http.StatusOK); ready["docker"] != "ok" {
		t.Fatalf("readyz with a live daemon = %v", ready)
	}
	if status, body, headers := h.raw(http.MethodGet, "/metrics"); status != http.StatusOK || !strings.Contains(body, "cloudiff_executor_requests_total") {
		t.Fatalf("metrics = %d ct=%q body=%q", status, headers.Get("Content-Type"), body)
	}
	if got := h.mustStatus(http.MethodGet, "/v1/deployments/"+req.DeploymentID, nil, http.StatusOK); got["status"] != "running" {
		t.Fatalf("status = %v", got)
	}
	runtimeState := h.mustStatus(http.MethodGet, "/v1/projects/demo/runtime-state?environment=homologation", nil, http.StatusOK)
	if runtimeState["count"] != float64(1) {
		t.Fatalf("runtime state = %v", runtimeState)
	}

	// Remove through the API: network and container must be gone.
	removed := h.mustStatus(http.MethodDelete, "/v1/deployments/"+req.DeploymentID, nil, http.StatusOK)
	if removed["removed"] != true {
		t.Fatalf("remove = %v", removed)
	}
	if _, _, code := dockerRun(t, "inspect", name); code == 0 {
		t.Fatalf("container %s still exists after DELETE", name)
	}
	if _, _, code := dockerRun(t, "network", "inspect", networkName(req.DeploymentID)); code == 0 {
		t.Fatalf("network %s still exists after DELETE", networkName(req.DeploymentID))
	}
}

// TestScenario02IdempotentReplay proves a byte-identical replay is served from
// state without creating a second container or network.
func TestScenario02IdempotentReplay(t *testing.T) {
	requireIntegration(t)
	h := newHarness(t, nil)
	req := deployRequest{DeploymentID: newDeploymentID(), ProjectSlug: "demo", Environment: "homologation"}
	req.ImageID = buildAppImage(t, h.box, imageSpecFor(req))
	h.box.trackDeployment(req.DeploymentID)
	h.box.trackProject(req.ProjectSlug)
	payload := deployPayload(req)

	first := h.mustStatus(http.MethodPost, "/v1/deployments", payload, http.StatusCreated)
	if first["idempotent"] != false {
		t.Fatalf("first deploy must not be idempotent: %v", first)
	}
	second := h.mustStatus(http.MethodPost, "/v1/deployments", payload, http.StatusCreated)
	if second["idempotent"] != true {
		t.Fatalf("replay must be idempotent: %v", second)
	}
	if second["deployment_id"] != req.DeploymentID || second["status"] != "running" {
		t.Fatalf("replay body: %v", second)
	}
	runs := split(dockerList("ps", "-a", "--filter", "label=org.cloudiff.deployment="+req.DeploymentID, "--format", "{{.Names}}"))
	if len(runs) != 1 {
		t.Fatalf("expected exactly one container after replay, got %v", runs)
	}
	// A different plan under the same id is rejected, never silently applied.
	changed := deployPayload(req)
	changed["deployment_plan_digest"] = digestOf("other-plan")
	conflict := h.mustStatus(http.MethodPost, "/v1/deployments", changed, http.StatusConflict)
	if conflict["error"].(map[string]any)["code"] != "deployment_id_conflict" {
		t.Fatalf("conflict = %v", conflict)
	}
}

// TestScenario03DockerUnavailable points the Docker CLI at a dead endpoint. The
// deploy must fail with 502 docker_operation_failed (never a silent success),
// /readyz must report 503 and /health must stay 200.
func TestScenario03DockerUnavailable(t *testing.T) {
	requireIntegration(t)
	t.Setenv("DOCKER_HOST", "tcp://127.0.0.1:1")
	h := newHarness(t, nil)
	req := deployRequest{DeploymentID: newDeploymentID(), ProjectSlug: "demo", Environment: "homologation"}
	req.ImageID = "sha256:" + strings.Repeat("a", 64)

	// With the daemon unreachable the first effect is the image inspection, so
	// the reference-shaped answer is image_not_found; a later failure would be
	// docker_operation_failed. Either way the deploy must fail closed instead of
	// returning a running deployment.
	status, body, _ := h.do(http.MethodPost, "/v1/deployments", deployPayload(req))
	if status != http.StatusNotFound && status != http.StatusBadGateway {
		t.Fatalf("deploy without daemon = %d body=%v", status, body)
	}
	errorBody := body["error"].(map[string]any)
	switch errorBody["code"] {
	case "image_not_found", "docker_operation_failed", "docker_response_invalid":
	default:
		t.Fatalf("unexpected code: %v", errorBody)
	}
	if ready := h.mustStatus(http.MethodGet, "/readyz", nil, http.StatusServiceUnavailable); ready["docker"] != "unavailable" {
		t.Fatalf("readyz = %v", ready)
	}
	if health := h.mustStatus(http.MethodGet, "/health", nil, http.StatusOK); health["ok"] != true {
		t.Fatalf("health = %v", health)
	}
	// The failure happened before the deployment network existed, so the
	// reference (whose try/except starts after network creation) records no
	// deployment row: the broker must treat the 404 as "never started".
	if stored, _, _ := h.do(http.MethodGet, "/v1/deployments/"+req.DeploymentID, nil); stored != http.StatusNotFound {
		t.Fatalf("unexpected status for an unstarted deploy: %d", stored)
	}
}

// TestScenario04HealthTimeout deploys a container that never listens. The
// executor must exhaust the health budget, answer 409 and remove the container.
func TestScenario04HealthTimeout(t *testing.T) {
	requireIntegration(t)
	h := newHarness(t, func(cfg *config.Config) {
		cfg.HealthTimeout = 4 * time.Second
		cfg.HealthPollInterval = 200 * time.Millisecond
	})
	req := deployRequest{DeploymentID: newDeploymentID(), ProjectSlug: "demo", Environment: "homologation"}
	spec := imageSpecFor(req)
	spec.command = `CMD ["sleep","600"]`
	req.ImageID = buildAppImage(t, h.box, spec)
	h.box.trackDeployment(req.DeploymentID)
	h.box.trackProject(req.ProjectSlug)

	started := time.Now()
	status, body, _ := h.do(http.MethodPost, "/v1/deployments", deployPayload(req))
	if status != http.StatusConflict {
		t.Fatalf("unhealthy deploy = %d body=%v", status, body)
	}
	if body["error"].(map[string]any)["code"] != "deployment_healthcheck_failed" {
		t.Fatalf("unexpected code: %v", body)
	}
	// The reference applies a fixed 90 s readiness budget to classic deploys;
	// cfg.HealthTimeout governs compose paths only.
	if elapsed := time.Since(started); elapsed < 85*time.Second || elapsed > 3*time.Minute {
		t.Fatalf("health budget was not the reference 90 s: %s", elapsed)
	}
	name := containerName(req.DeploymentID, "web")
	leftovers := split(dockerList("ps", "-aq", "--filter", "name="+name, "--format", "{{.Names}}"))
	if len(leftovers) != 0 {
		t.Fatalf("failed deploy left containers behind: %v", leftovers)
	}
	if _, _, code := dockerRun(t, "network", "inspect", networkName(req.DeploymentID)); code == 0 {
		t.Fatalf("failed deploy left its network behind")
	}
}

// TestScenario06ConcurrencyLimit fires two deploys at once against an executor
// limited to one slot: exactly one must run and the other must answer
// 429 executor_busy without creating anything. The order is not assumed.
func TestScenario06ConcurrencyLimit(t *testing.T) {
	requireIntegration(t)
	h := newHarness(t, func(cfg *config.Config) {
		cfg.MaxConcurrentDeploys = 1
		cfg.HealthTimeout = 90 * time.Second
		cfg.HealthPollInterval = 250 * time.Millisecond
	})
	slow := deployRequest{DeploymentID: newDeploymentID(), ProjectSlug: "demo", Environment: "homologation"}
	spec := imageSpecFor(slow)
	spec.command = `CMD ["sh","-c","sleep 25; exec httpd -f -p 3000 -h /www"]`
	slow.ImageID = buildAppImage(t, h.box, spec)
	h.box.trackDeployment(slow.DeploymentID)
	h.box.trackProject(slow.ProjectSlug)
	other := deployRequest{DeploymentID: newDeploymentID(), ProjectSlug: "demo", Environment: "homologation", ImageID: slow.ImageID}

	type result struct {
		status int
		body   map[string]any
	}
	results := make(chan result, 2)
	start := make(chan struct{})
	for _, request := range []deployRequest{slow, other} {
		go func(request deployRequest) {
			<-start
			status, body, _ := h.do(http.MethodPost, "/v1/deployments", deployPayload(request))
			results <- result{status: status, body: body}
		}(request)
	}
	close(start)

	created, rejected := 0, 0
	for index := 0; index < 2; index++ {
		select {
		case outcome := <-results:
			switch outcome.status {
			case http.StatusCreated:
				created++
			case http.StatusTooManyRequests:
				rejected++
				if outcome.body["error"].(map[string]any)["code"] != "executor_busy" {
					t.Fatalf("unexpected code: %v", outcome.body)
				}
			default:
				t.Fatalf("unexpected status %d body=%v logs=%s", outcome.status, outcome.body, h.logs.String())
			}
		case <-time.After(5 * time.Minute):
			t.Fatalf("deploys did not finish")
		}
	}
	if created != 1 || rejected != 1 {
		t.Fatalf("created=%d rejected=%d, want 1/1", created, rejected)
	}
	// Exactly one deployment has objects in Docker.
	objects := 0
	for _, request := range []deployRequest{slow, other} {
		if _, _, code := dockerRun(t, "network", "inspect", networkName(request.DeploymentID)); code == 0 {
			objects++
		}
	}
	if objects != 1 {
		t.Fatalf("expected one deployment network, found %d", objects)
	}
}

// TestRollbackRemovesGoObjectsByLabel rehearses MIGRATION.md §8.4: a Python
// executor taking over removes Go-created containers by label, and the Go state
// document is deletable without leaving Docker objects behind.
func TestRollbackRemovesGoObjectsByLabel(t *testing.T) {
	requireIntegration(t)
	h := newHarness(t, nil)
	req := deployRequest{DeploymentID: newDeploymentID(), ProjectSlug: "demo", Environment: "homologation"}
	req.ImageID = buildAppImage(t, h.box, imageSpecFor(req))
	h.box.trackDeployment(req.DeploymentID)
	h.box.trackProject(req.ProjectSlug)
	h.mustStatus(http.MethodPost, "/v1/deployments", deployPayload(req), http.StatusCreated)

	// The Go binary must never create the legacy SQLite file.
	if matches, _ := filepath.Glob(filepath.Join(filepath.Dir(h.cfg.StatePath), "*.db")); len(matches) != 0 {
		t.Fatalf("Go executor created a legacy database: %v", matches)
	}
	info, err := os.Stat(h.cfg.StatePath)
	if err != nil {
		t.Fatalf("state.json stat: %v", err)
	}
	// Windows does not honour POSIX modes; the Linux target is asserted where it
	// is observable.
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("state.json mode = %v", info.Mode().Perm())
	}

	// Python-side takeover: no Go process is needed to remove the resources.
	ids := split(dockerList("ps", "-aq", "--filter", "label=org.cloudiff.deployment="+req.DeploymentID))
	if len(ids) != 1 {
		t.Fatalf("expected one labelled container, got %v", ids)
	}
	mustDocker(t, "rm", "-f", ids[0])
	// Rollback removes containers by label and then drops the now-empty
	// deployment network (same commands the Python executor runs).
	mustDocker(t, "network", "rm", networkName(req.DeploymentID))
	if _, _, code := dockerRun(t, "network", "inspect", networkName(req.DeploymentID)); code == 0 {
		t.Fatalf("network survived rollback")
	}
	// state.json can be deleted; a fresh process starts from an empty history.
	if err := os.Remove(h.cfg.StatePath); err != nil {
		t.Fatalf("delete state: %v", err)
	}
	fresh, err := stateOpen(h.cfg.StatePath)
	if err != nil {
		t.Fatalf("reopen state: %v", err)
	}
	if len(fresh.ListDeployments()) != 0 {
		t.Fatalf("deleted state must reopen empty")
	}
}

// TestDockerLabelsAreStable is a live guard for the names and labels the
// rollback and audit procedures depend on.
func TestDockerLabelsAreStable(t *testing.T) {
	requireIntegration(t)
	h := newHarness(t, nil)
	req := deployRequest{DeploymentID: newDeploymentID(), ProjectSlug: "demo", Environment: "homologation"}
	req.ImageID = buildAppImage(t, h.box, imageSpecFor(req))
	h.box.trackDeployment(req.DeploymentID)
	h.box.trackProject(req.ProjectSlug)
	h.mustStatus(http.MethodPost, "/v1/deployments", deployPayload(req), http.StatusCreated)

	network := mustDocker(t, "network", "inspect", networkName(req.DeploymentID), "--format", "{{json .Labels}}")
	if !strings.Contains(network, `"org.cloudiff.deployment":"`+req.DeploymentID+`"`) {
		t.Fatalf("network labels: %s", network)
	}
	name := containerName(req.DeploymentID, "web")
	if labels := mustDocker(t, "inspect", name, "--format", "{{json .Config.Labels}}"); !strings.Contains(labels, `"org.cloudiff.environment":"homologation"`) {
		t.Fatalf("container labels: %s", labels)
	}
}
