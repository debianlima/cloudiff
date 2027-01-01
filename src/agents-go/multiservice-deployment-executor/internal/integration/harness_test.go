// Package integration drives the executor against a real Docker daemon.
//
// The suite is opt-in: every test starts with requireIntegration(t), which
// skips unless CLOUDIFF_MULTISERVICE_INTEGRATION=1 and the daemon answers.
// Nothing here touches production, SSH or secrets: images are built locally,
// containers/networks/volumes carry the deployment labels the executor uses,
// and every test removes what it created.
//
// Scenario numbering follows forja-code.md §11.2 (1 contrato, 2 idempotência,
// 3 falha de Docker, 4 timeout, 5 crash/restart, 6 concorrência, 7 promoção
// H→P, 8 borda W1/307).
package integration

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"cloudiff.local/agents/multiservice-deployment-executor/internal/config"
	"cloudiff.local/agents/multiservice-deployment-executor/internal/contract"
	"cloudiff.local/agents/multiservice-deployment-executor/internal/dockercmd"
	"cloudiff.local/agents/multiservice-deployment-executor/internal/executor"
	"cloudiff.local/agents/multiservice-deployment-executor/internal/httpapi"
	"cloudiff.local/agents/multiservice-deployment-executor/internal/metrics"
	"cloudiff.local/agents/multiservice-deployment-executor/internal/state"
)

const (
	gateEnv    = "CLOUDIFF_MULTISERVICE_INTEGRATION"
	bindsEnv   = "CLOUDIFF_INTEGRATION_BIND_MOUNTS"
	tokenValue = "integration-token"
	// baseImage is present on the homologation host; the suite refuses to pull
	// images implicitly so a failure is a host problem, not a silent download.
	baseImage = "alpine:3.20"
)

// ---------------------------------------------------------------- docker ---

func dockerRun(t *testing.T, args ...string) (string, string, int) {
	t.Helper()
	return dockerRunTimeout(t, 4*time.Minute, args...)
}

func dockerRunTimeout(t *testing.T, timeout time.Duration, args ...string) (string, string, int) {
	t.Helper()
	return dockerRunDir(t, "", timeout, args...)
}

// dockerRunDir runs the CLI with a working directory (docker build resolves the
// build context relative to the process working directory).
func dockerRunDir(t *testing.T, dir string, timeout time.Duration, args ...string) (string, string, int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	command := exec.CommandContext(ctx, "docker", args...)
	command.Dir = dir
	var stdout, stderr bytes.Buffer
	command.Stdout = &stdout
	command.Stderr = &stderr
	err := command.Run()
	code := 0
	if err != nil {
		code = -1
		var exitError *exec.ExitError
		if ok := asExitError(err, &exitError); ok {
			code = exitError.ExitCode()
		}
	}
	return stdout.String(), stderr.String(), code
}

func asExitError(err error, target **exec.ExitError) bool {
	for err != nil {
		if exit, ok := err.(*exec.ExitError); ok {
			*target = exit
			return true
		}
		type unwrapper interface{ Unwrap() error }
		unwrapped, ok := err.(unwrapper)
		if !ok {
			return false
		}
		err = unwrapped.Unwrap()
	}
	return false
}

// gitCommand runs git with the working directory the executor would derive from
// the Compose label.
func gitCommand(t *testing.T, dir string, args ...string) (string, int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, "git", args...)
	command.Dir = dir
	output, err := command.CombinedOutput()
	code := 0
	if err != nil {
		code = -1
		var exitError *exec.ExitError
		if asExitError(err, &exitError) {
			code = exitError.ExitCode()
		}
	}
	return string(output), code
}

func mustDocker(t *testing.T, args ...string) string {
	t.Helper()
	stdout, stderr, code := dockerRun(t, args...)
	if code != 0 {
		t.Fatalf("docker %s failed (%d): %s%s", strings.Join(args, " "), code, stdout, stderr)
	}
	return strings.TrimSpace(stdout)
}

func dockerAvailable() bool {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	return exec.CommandContext(ctx, "docker", "version", "--format", "{{.Server.Version}}").Run() == nil
}

// requireIntegration gates the suite and reports why it was skipped.
func requireIntegration(t *testing.T) {
	t.Helper()
	if testing.Short() {
		t.Skip("integration suite skipped by -short")
	}
	if os.Getenv(gateEnv) != "1" {
		t.Skipf("integration disabled: set %s=1 to run against the local Docker daemon", gateEnv)
	}
	if !dockerAvailable() {
		t.Skip("docker daemon unavailable")
	}
}

// requireBinds reports whether the daemon can bind-mount host files. Docker
// Desktop hosts with file sharing disabled block forever instead of failing;
// the probe is bounded and the caller skips instead of hanging.
func requireBinds(t *testing.T) {
	t.Helper()
	if os.Getenv(bindsEnv) == "1" {
		return
	}
	t.Skipf("bind mounts are disabled on this host (set %s=1 after enabling file sharing): "+
		"publication bridges and compose bind restores need them", bindsEnv)
}

// ------------------------------------------------------------- resources ---

// sandbox owns the Docker objects one test creates and removes them at the end.
type sandbox struct {
	t           *testing.T
	deployments map[string]bool
	projects    map[string]bool
	images      []string
	volumes     []string
	networks    []string
	mutex       sync.Mutex
}

func newSandbox(t *testing.T) *sandbox {
	t.Helper()
	box := &sandbox{t: t, deployments: map[string]bool{}, projects: map[string]bool{}}
	t.Cleanup(box.cleanup)
	return box
}

func (b *sandbox) trackDeployment(id string) {
	b.t.Helper()
	b.mutex.Lock()
	b.deployments[id] = true
	b.mutex.Unlock()
}

func (b *sandbox) trackProject(slug string) {
	b.mutex.Lock()
	defer b.mutex.Unlock()
	b.projects[slug] = true
}

func (b *sandbox) trackImage(id string) {
	b.mutex.Lock()
	defer b.mutex.Unlock()
	b.images = append(b.images, id)
}

func (b *sandbox) trackVolume(name string) {
	b.mutex.Lock()
	defer b.mutex.Unlock()
	b.volumes = append(b.volumes, name)
}

func (b *sandbox) trackNetwork(name string) {
	b.mutex.Lock()
	defer b.mutex.Unlock()
	b.networks = append(b.networks, name)
}

func (b *sandbox) cleanup() {
	t := b.t
	t.Helper()
	b.mutex.Lock()
	deployments := map[string]bool{}
	for key := range b.deployments {
		deployments[key] = true
	}
	projects := map[string]bool{}
	for key := range b.projects {
		projects[key] = true
	}
	images := append([]string(nil), b.images...)
	volumes := append([]string(nil), b.volumes...)
	networks := append([]string(nil), b.networks...)
	b.mutex.Unlock()

	for deployment := range deployments {
		for _, id := range split(dockerList("ps", "-aq", "--filter", "label=org.cloudiff.deployment="+deployment)) {
			dockerRunTimeout(t, 60*time.Second, "rm", "-f", id)
		}
	}
	for project := range projects {
		for _, id := range split(dockerList("ps", "-aq", "--filter", "label=org.cloudiff.project="+project)) {
			dockerRunTimeout(t, 60*time.Second, "rm", "-f", id)
		}
	}
	for deployment := range deployments {
		name := "cloudif-" + strings.ReplaceAll(deployment, "_", "-")
		dockerRunTimeout(t, 60*time.Second, "network", "rm", name)
		dockerRunTimeout(t, 60*time.Second, "network", "rm", name+"-egress")
	}
	for _, name := range networks {
		dockerRunTimeout(t, 60*time.Second, "network", "rm", name)
	}
	for _, name := range append(volumes, managedVolumeNames(projects)...) {
		dockerRunTimeout(t, 60*time.Second, "volume", "rm", "-f", name)
	}
	for _, image := range images {
		dockerRunTimeout(t, 60*time.Second, "image", "rm", "-f", image)
	}
}

func managedVolumeNames(projects map[string]bool) []string {
	names := []string{}
	for project := range projects {
		for _, name := range split(dockerList("volume", "ls", "-q", "--filter", "label=org.cloudiff.project="+project)) {
			names = append(names, name)
		}
	}
	return names
}

func dockerList(args ...string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, "docker", args...)
	stdout, _ := command.Output()
	return string(stdout)
}

func split(raw string) []string {
	out := []string{}
	for _, line := range strings.Split(raw, "\n") {
		if value := strings.TrimSpace(line); value != "" {
			out = append(out, value)
		}
	}
	return out
}

// ---------------------------------------------------------------- images ---

var (
	imageMutex  sync.Mutex
	imageSerial int
)

// buildAppImage builds a tiny non-root HTTP image whose labels satisfy
// validate_image_labels for the given payload values. The image id is the real
// inspect id, so the deploy payload references what Docker actually has.
type imageSpec struct {
	project           string
	service           string
	configRevision    int
	configDigest      string
	toolchainDigest   string
	archiveSHA256     string
	applicationDigest string
	command           string
}

func buildAppImage(t *testing.T, box *sandbox, spec imageSpec) string {
	t.Helper()
	contextDir := t.TempDir()
	command := spec.command
	if command == "" {
		command = `CMD ["httpd","-f","-p","3000","-h","/www"]`
	}
	dockerfile := "FROM " + baseImage + "\n" +
		// busybox-extras provides the httpd applet Alpine's base image lacks.
		"RUN apk add --no-cache busybox-extras >/dev/null && mkdir -p /www && printf 'cloudiff-integration' > /www/health\n" +
		"USER 65532:65532\n" +
		command + "\n"
	if err := os.WriteFile(filepath.Join(contextDir, "Dockerfile"), []byte(dockerfile), 0o644); err != nil {
		t.Fatalf("write Dockerfile: %v", err)
	}
	imageMutex.Lock()
	imageSerial++
	tag := fmt.Sprintf("cloudiff-int-%d-%d:local", os.Getpid(), imageSerial)
	imageMutex.Unlock()

	labels := map[string]string{
		"org.cloudiff.kind":               "application",
		"org.cloudiff.project":            spec.project,
		"org.cloudiff.service":            spec.service,
		"org.cloudiff.config-revision":    fmt.Sprintf("%d", spec.configRevision),
		"org.cloudiff.config-digest":      spec.configDigest,
		"org.cloudiff.toolchain-digest":   spec.toolchainDigest,
		"org.cloudiff.archive-sha256":     spec.archiveSHA256,
		"org.cloudiff.application-digest": spec.applicationDigest,
	}
	args := []string{"build", "-t", tag}
	keys := make([]string, 0, len(labels))
	for key := range labels {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		args = append(args, "--label", key+"="+labels[key])
	}
	args = append(args, ".")
	stdout, stderr, code := dockerRunDir(t, contextDir, 4*time.Minute, args...)
	if code != 0 {
		t.Fatalf("docker build failed (%d): %s%s", code, stdout, stderr)
	}
	id := mustDocker(t, "image", "inspect", tag, "--format", "{{.Id}}")
	// The tag is deliberately kept until cleanup: a buildx manifest-list image
	// is deleted from the store as soon as its last tag is removed, even though
	// the deploy still references it by id.
	box.trackImage(tag)
	return id
}

// ---------------------------------------------------------------- engine ---

type harness struct {
	t      *testing.T
	box    *sandbox
	cfg    config.Config
	store  *state.Store
	engine *executor.Executor
	server *httptest.Server
	root   string
	token  string
	logs   *bytes.Buffer
}

func newHarness(t *testing.T, mutate func(*config.Config)) *harness {
	t.Helper()
	root := t.TempDir()
	cfg := config.Config{
		Host: "127.0.0.1", Port: 18230, Token: tokenValue,
		StatePath:        filepath.Join(root, "state.json"),
		RunDir:           filepath.Join(root, "run"),
		BridgeRoot:       filepath.Join(root, "bridges"),
		SnapshotRoot:     filepath.Join(root, "snapshots"),
		RuntimeRoot:      filepath.Join(root, "runtime"),
		PreviewDataRoot:  filepath.Join(root, "preview-data"),
		SnapshotMaxBytes: 512 << 20, ArchiveAttempts: 1,
		HealthTimeout: 90 * time.Second, HealthPollInterval: 250 * time.Millisecond,
		ReconfigureTimeout: 90 * time.Second, MaxConcurrentDeploys: 2,
	}
	// Bind-mounted paths must live under a directory Docker Desktop already
	// shares; a fresh root can take minutes to initialise on the VMM engine.
	if bindRoot := strings.TrimSpace(os.Getenv("CLOUDIFF_INTEGRATION_BIND_ROOT")); bindRoot != "" {
		cfg.BridgeRoot = filepath.Join(bindRoot, "bridges")
		cfg.RuntimeRoot = filepath.Join(bindRoot, "runtime")
	}
	if mutate != nil {
		mutate(&cfg)
	}
	store, err := state.Open(cfg.StatePath)
	if err != nil {
		t.Fatalf("open state: %v", err)
	}
	logs := &bytes.Buffer{}
	registry := metrics.New()
	engine := executor.New(cfg, store, dockercmd.ExecRunner{}, registry)
	handler := httpapi.New(cfg, engine, registry, slog.New(slog.NewTextHandler(io.MultiWriter(logs, io.Discard), &slog.HandlerOptions{Level: slog.LevelDebug})))
	server := httptest.NewServer(handler.Handler())
	box := newSandbox(t)
	instance := &harness{t: t, box: box, cfg: cfg, store: store, engine: engine, server: server, root: root, token: tokenValue, logs: logs}
	t.Cleanup(server.Close)
	return instance
}

func (h *harness) do(method, target string, payload any) (int, map[string]any, http.Header) {
	h.t.Helper()
	var body io.Reader
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			h.t.Fatalf("marshal payload: %v", err)
		}
		body = bytes.NewReader(raw)
	}
	request, err := http.NewRequest(method, h.server.URL+target, body)
	if err != nil {
		h.t.Fatalf("build request: %v", err)
	}
	request.Header.Set("Authorization", "Bearer "+h.token)
	request.Header.Set("Content-Type", "application/json")
	response, err := h.server.Client().Do(request)
	if err != nil {
		h.t.Fatalf("%s %s: %v", method, target, err)
	}
	defer response.Body.Close()
	raw, _ := io.ReadAll(response.Body)
	parsed := map[string]any{}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &parsed); err != nil {
			h.t.Fatalf("%s %s: invalid JSON %q: %v", method, target, raw, err)
		}
	}
	return response.StatusCode, parsed, response.Header
}

// raw performs a request without JSON decoding (for /metrics and other text
// endpoints).
func (h *harness) raw(method, target string) (int, string, http.Header) {
	h.t.Helper()
	request, err := http.NewRequest(method, h.server.URL+target, nil)
	if err != nil {
		h.t.Fatalf("build request: %v", err)
	}
	request.Header.Set("Authorization", "Bearer "+h.token)
	response, err := h.server.Client().Do(request)
	if err != nil {
		h.t.Fatalf("%s %s: %v", method, target, err)
	}
	defer response.Body.Close()
	payload, _ := io.ReadAll(response.Body)
	return response.StatusCode, string(payload), response.Header
}

func (h *harness) mustStatus(method, target string, payload any, want int) map[string]any {
	h.t.Helper()
	status, body, _ := h.do(method, target, payload)
	if status != want {
		h.t.Fatalf("%s %s = %d want %d body=%v logs=%s", method, target, status, want, body, h.logs.String())
	}
	return body
}

// ---------------------------------------------------------------- payload ---

func digestOf(parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(sum[:])
}

type deployRequest struct {
	DeploymentID string
	ProjectSlug  string
	Environment  string
	ImageID      string
	Service      string
	Port         int
	HealthPath   string
	Variables    map[string]any
	Dependencies []any
	Extra        map[string]any
}

func deployPayload(req deployRequest) map[string]any {
	service := req.Service
	if service == "" {
		service = "web"
	}
	port := req.Port
	if port == 0 {
		port = 3000
	}
	health := req.HealthPath
	if health == "" {
		health = "/health"
	}
	variables := req.Variables
	if variables == nil {
		variables = map[string]any{service: map[string]any{"PORT": "3000"}}
	}
	payload := map[string]any{
		"deployment_id":          req.DeploymentID,
		"project_slug":           req.ProjectSlug,
		"environment":            req.Environment,
		"build_job_id":           "build_0123456789abcdef01234567",
		"deployment_plan_digest": digestOf("plan", req.DeploymentID),
		"build_plan_digest":      digestOf("build-plan", req.DeploymentID),
		"config_revision":        7,
		"config_digest":          digestOf("config", req.ProjectSlug),
		"toolchain_digest":       digestOf("toolchain", req.ProjectSlug),
		"archive_sha256":         digestOf("archive", req.ProjectSlug),
		"variables":              variables,
		"variables_digest":       contract.DigestOf(variables),
		"applications": []any{map[string]any{
			"service": service, "image_id": req.ImageID,
			"application_digest": digestOf("application", req.ProjectSlug, service),
			"port":               port, "healthcheck": health,
		}},
		"routes": []any{map[string]any{"pathPrefix": "/", "service": service, "stripPrefix": false}},
	}
	if req.Dependencies != nil {
		payload["dependencies"] = req.Dependencies
	}
	for key, value := range req.Extra {
		payload[key] = value
	}
	return payload
}

func imageSpecFor(req deployRequest) imageSpec {
	service := req.Service
	if service == "" {
		service = "web"
	}
	return imageSpec{
		project: req.ProjectSlug, service: service, configRevision: 7,
		configDigest:      digestOf("config", req.ProjectSlug),
		toolchainDigest:   digestOf("toolchain", req.ProjectSlug),
		archiveSHA256:     digestOf("archive", req.ProjectSlug),
		applicationDigest: digestOf("application", req.ProjectSlug, service),
	}
}

func containerName(deploymentID, service string) string {
	return "cloudif-" + strings.ReplaceAll(deploymentID, "_", "-") + "-" + service
}

func networkName(deploymentID string) string {
	return "cloudif-" + strings.ReplaceAll(deploymentID, "_", "-")
}

func newDeploymentID() string {
	return fmt.Sprintf("dep_%024x", time.Now().UnixNano()&0xFFFFFFFFFFFFFF)
}
