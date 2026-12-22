// Package executor implements the multiservice-deployment-executor contract.
//
// Every exported operation returns the JSON document the reference Python
// implementation returns, keyed and ordered the same way. External effects go
// through dockercmd.Runner; state goes through state.Store.
package executor

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"cloudiff.local/agents/multiservice-deployment-executor/internal/config"
	"cloudiff.local/agents/multiservice-deployment-executor/internal/contract"
	"cloudiff.local/agents/multiservice-deployment-executor/internal/dockercmd"
	"cloudiff.local/agents/multiservice-deployment-executor/internal/jsonx"
	"cloudiff.local/agents/multiservice-deployment-executor/internal/metrics"
	"cloudiff.local/agents/multiservice-deployment-executor/internal/state"
)

// Pinned images from the reference implementation.
const (
	MongoDBImageID            = "sha256:2ef525f154744fbbe650043a9c6a1097d8e0f299db6ef7695e05e81d0b620dde"
	MongoDBImageRef           = "cgr.dev/chainguard/mongodb@sha256:2ef525f154744fbbe650043a9c6a1097d8e0f299db6ef7695e05e81d0b620dde"
	MongoDBMemoryLimit        = "768m"
	PublicationNetwork        = "cloudif-publications"
	PublicationBridgeImageID  = "sha256:65645c7bb6a0661892a8b03b89d0743208a18dd2f3f17a54ef4b76fb8e2f2a10"
	PublicationBridgeImageRef = "nginx@sha256:65645c7bb6a0661892a8b03b89d0743208a18dd2f3f17a54ef4b76fb8e2f2a10"
)

// imageMatchesDigest accepts both a local image ID (older Docker stores may
// expose the digest as Id) and the canonical RepoDigests entry. Docker 26+
// resolves nginx@sha256:<digest> to a different local image ID, so comparing
// only Id would reject a correctly pinned image.
func imageMatchesDigest(image map[string]any, digest string) bool {
	if contract.PyStr(image["Id"]) == digest {
		return true
	}
	switch refs := image["RepoDigests"].(type) {
	case []any:
		for _, ref := range refs {
			if strings.Contains(contract.PyStr(ref), digest) {
				return true
			}
		}
	case []string:
		for _, ref := range refs {
			if strings.Contains(ref, digest) {
				return true
			}
		}
	}
	return false
}

var dangerousCapabilities = map[string]bool{
	"SYS_ADMIN": true, "SYS_MODULE": true, "SYS_PTRACE": true,
	"NET_ADMIN": true, "DAC_READ_SEARCH": true, "SYS_RAWIO": true,
}

var ephemeralPrefixes = []string{"/run", "/tmp", "/var/run", "/var/cache", "/var/log"}

// Executor is the agent.
type Executor struct {
	cfg     config.Config
	store   state.Backend
	runner  dockercmd.Runner
	metrics *metrics.Registry

	now   func() time.Time
	sleep func(time.Duration)
	sem   chan struct{}
}

// New wires the executor. runner and registry may be nil only in tests that
// never execute effects. store is the state.Backend: the JSON document, the
// Postgres adapter, or a test double.
func New(cfg config.Config, store state.Backend, runner dockercmd.Runner, registry *metrics.Registry) *Executor {
	if runner == nil {
		runner = dockercmd.ExecRunner{}
	}
	if registry == nil {
		registry = metrics.New()
	}
	return &Executor{
		cfg:     cfg,
		store:   store,
		runner:  runner,
		metrics: registry,
		now:     time.Now,
		sleep:   time.Sleep,
		sem:     make(chan struct{}, maxInt(cfg.MaxConcurrentDeploys, 1)),
	}
}

// Metrics exposes the registry for the HTTP layer.
func (e *Executor) Metrics() *metrics.Registry { return e.metrics }

// Ping is the readiness probe: the Docker daemon must answer. It never touches
// the store (which is opened at startup and fails closed).
func (e *Executor) Ping(ctx context.Context) error {
	response := e.runner.Run(ctx, dockercmd.Request{Bin: "docker", Args: []string{"version", "--format", "{{.Server.Version}}"}, Timeout: 3 * time.Second})
	if !response.OK() {
		return fmt.Errorf("docker daemon unavailable")
	}
	return nil
}

func (e *Executor) acquire(ctx context.Context) error {
	// The guard is deliberately non-blocking: the broker retries, and a deploy
	// that waits for a slot would keep an HTTP connection open for minutes while
	// the queue silently grows. D2 promises 429 executor_busy instead.
	select {
	case e.sem <- struct{}{}:
		return nil
	default:
		return contract.TooManyRequests("executor_busy", "O executor está ocupado.", nil)
	}
}

func (e *Executor) release() { <-e.sem }

// ---------------------------------------------------------------- docker ---

func (e *Executor) docker(ctx context.Context, timeout time.Duration, args ...string) dockercmd.Response {
	return e.runner.Run(ctx, dockercmd.Request{Bin: "docker", Args: args, Timeout: timeout})
}

func (e *Executor) dockerEnv(ctx context.Context, environment map[string]string, timeout time.Duration, args ...string) dockercmd.Response {
	return e.runner.Run(ctx, dockercmd.Request{Bin: "docker", Args: args, Env: environment, Timeout: timeout})
}

func (e *Executor) dockerChecked(ctx context.Context, timeout time.Duration, args ...string) (dockercmd.Response, error) {
	response := e.docker(ctx, timeout, args...)
	if !response.OK() {
		return response, contract.BadGateway("docker_operation_failed", "A operação Docker do deploy falhou.", jsonx.O(
			"operation", firstArgs(args, 3),
			"error", response.TailStderr(500),
		))
	}
	return response, nil
}

func (e *Executor) dockerEnvChecked(ctx context.Context, environment map[string]string, timeout time.Duration, args ...string) (dockercmd.Response, error) {
	response := e.dockerEnv(ctx, environment, timeout, args...)
	if !response.OK() {
		return response, contract.BadGateway("docker_operation_failed", "A operação Docker da dependência falhou.", jsonx.O(
			"operation", firstArgs(args, 3),
			"error", response.TailStderr(500),
		))
	}
	return response, nil
}

func dockercmdRequest(bin string, timeout time.Duration, args ...string) dockercmd.Request {
	return dockercmd.Request{Bin: bin, Args: args, Timeout: timeout}
}

func firstArgs(args []string, limit int) []string {
	if len(args) <= limit {
		return args
	}
	return args[:limit]
}

func (e *Executor) jsonRows(response dockercmd.Response) ([]map[string]any, error) {
	if response.Err != nil {
		return nil, contract.BadGateway("docker_response_invalid", "Resposta Docker inválida.", nil)
	}
	raw := strings.TrimSpace(response.Stdout)
	if raw == "" {
		return nil, nil
	}
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, contract.BadGateway("docker_response_invalid", "Resposta Docker inválida.", nil)
	}
	rows, ok := value.([]any)
	if !ok {
		return nil, nil
	}
	out := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		if object, ok := row.(map[string]any); ok {
			out = append(out, object)
		}
	}
	return out, nil
}

// inspect returns every row for the given object (empty when missing).
func (e *Executor) inspect(ctx context.Context, name string) ([]map[string]any, error) {
	return e.jsonRows(e.docker(ctx, 30*time.Second, "inspect", name))
}

func (e *Executor) inspectOne(ctx context.Context, name string) (map[string]any, error) {
	rows, err := e.inspect(ctx, name)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, contract.NotFound("image_not_found", "O objeto Docker não existe no executor.", jsonx.O("name", name))
	}
	return rows[0], nil
}

func (e *Executor) imageInspect(ctx context.Context, ref string) (map[string]any, error) {
	response := e.docker(ctx, 30*time.Second, "image", "inspect", ref)
	rows, err := e.jsonRows(response)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, contract.NotFound("image_not_found", "A imagem do build não existe no executor.", nil)
	}
	return rows[0], nil
}

// ------------------------------------------------------------ json helpers ---

func obj(value any) map[string]any {
	if object, ok := value.(map[string]any); ok {
		return object
	}
	return map[string]any{}
}

func arr(value any) []any {
	if items, ok := value.([]any); ok {
		return items
	}
	return nil
}

func mget(object map[string]any, key string) any { return object[key] }

func mstr(object map[string]any, key string) string { return contract.PyStr(object[key]) }

func mint(object map[string]any, key string) int {
	value, _ := contract.AsInt(object[key])
	return value
}

func mbool(object map[string]any, key string) bool { return contract.AsBool(object[key]) }

func path(object map[string]any, keys ...string) any {
	var current any = object
	for _, key := range keys {
		next, ok := current.(map[string]any)
		if !ok {
			return nil
		}
		current = next[key]
	}
	return current
}

func label(object map[string]any, key string) string {
	return contract.PyStr(obj(mget(obj(mget(object, "Config")), "Labels"))[key])
}

func labelsOf(object map[string]any) map[string]any {
	return obj(path(object, "Config", "Labels"))
}

// ---------------------------------------------------------------- fs helpers ---

func (e *Executor) envFile(deploymentID, service string, variables map[string]string) (string, error) {
	if err := os.MkdirAll(e.cfg.RunDir, 0o700); err != nil {
		return "", contract.InternalFailure()
	}
	_ = os.Chmod(e.cfg.RunDir, 0o700)
	file, err := os.CreateTemp(e.cfg.RunDir, deploymentID+"-"+service+"-*.env")
	if err != nil {
		return "", contract.InternalFailure()
	}
	path := file.Name()
	keys := make([]string, 0, len(variables))
	for key := range variables {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var builder strings.Builder
	for _, key := range keys {
		builder.WriteString(key)
		builder.WriteString("=")
		builder.WriteString(variables[key])
		builder.WriteString("\n")
	}
	if _, err := file.WriteString(builder.String()); err != nil {
		file.Close()
		os.Remove(path)
		return "", contract.InternalFailure()
	}
	if err := file.Sync(); err != nil {
		file.Close()
		os.Remove(path)
		return "", contract.InternalFailure()
	}
	if err := file.Close(); err != nil {
		os.Remove(path)
		return "", contract.InternalFailure()
	}
	if err := os.Chmod(path, 0o600); err != nil {
		os.Remove(path)
		return "", contract.InternalFailure()
	}
	return path, nil
}

func shaFile(path string) (string, error) {
	handle, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer handle.Close()
	hasher := sha256.New()
	buffer := make([]byte, 1024*1024)
	for {
		read, err := handle.Read(buffer)
		if read > 0 {
			hasher.Write(buffer[:read])
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return "", err
		}
	}
	return hex.EncodeToString(hasher.Sum(nil)), nil
}

func pathSize(path string) (int64, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return 0, err
	}
	if info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return info.Size(), nil
	}
	var total int64
	err = filepath.Walk(path, func(_ string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		total += info.Size()
		return nil
	})
	return total, err
}

// -------------------------------------------------------------- container ---

func (e *Executor) containerReady(ctx context.Context, name string) (bool, string) {
	rows, err := e.inspect(ctx, name)
	if err != nil || len(rows) == 0 {
		return false, "missing"
	}
	containerState := obj(mget(rows[0], "State"))
	if !contract.AsBool(containerState["Running"]) {
		status := contract.PyStr(containerState["Status"])
		if status == "" {
			status = "stopped"
		}
		return false, status
	}
	healthStatus := contract.PyStr(path(containerState, "Health", "Status"))
	if healthStatus != "" {
		return healthStatus == "healthy", healthStatus
	}
	return true, "running"
}

func (e *Executor) assignedPort(ctx context.Context, name string, containerPort int) (int, error) {
	rows, err := e.inspect(ctx, name)
	if err != nil || len(rows) == 0 {
		return 0, contract.BadGateway("deployment_port_unavailable", "A porta local do deploy não foi atribuída.", jsonx.O("container", name))
	}
	bindings := arr(path(rows[0], "NetworkSettings", "Ports", fmt.Sprintf("%d/tcp", containerPort)))
	for _, raw := range bindings {
		binding := obj(raw)
		if contract.PyStr(binding["HostIp"]) == "127.0.0.1" {
			if port, ok := contract.AsInt(binding["HostPort"]); ok {
				return port, nil
			}
		}
	}
	return 0, contract.BadGateway("deployment_port_unavailable", "A porta local do deploy não foi atribuída.", jsonx.O("container", name))
}

func (e *Executor) probe(ctx context.Context, port int, path string, timeout time.Duration) jsonx.Object {
	deadline := e.now().Add(timeout)
	last := "not_started"
	client := &http.Client{Timeout: 3 * time.Second}
	for e.now().Before(deadline) {
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d%s", port, path), nil)
		if err == nil {
			request.Header.Set("User-Agent", "CloudIFF-deployment-health")
			response, err := client.Do(request)
			if err == nil {
				status := response.StatusCode
				response.Body.Close()
				if status < 500 {
					return jsonx.O("ok", true, "status", status, "path", path)
				}
				last = "http_" + strconv.Itoa(status)
			} else {
				last = fmt.Sprintf("%T", err)
			}
		}
		e.sleep(time.Second)
	}
	return jsonx.O("ok", false, "status", last, "path", path)
}

// -------------------------------------------------------------- compose ---

func composeTCPPorts(row map[string]any) []int {
	exposed := obj(path(row, "Config", "ExposedPorts"))
	ports := []int{}
	seen := map[int]bool{}
	for key := range exposed {
		parts := strings.Split(key, "/")
		if len(parts) != 2 || parts[1] != "tcp" {
			continue
		}
		port, err := strconv.Atoi(parts[0])
		if err != nil || port < 1 || port > 65535 || seen[port] {
			continue
		}
		seen[port] = true
		ports = append(ports, port)
	}
	sort.Ints(ports)
	return ports
}

func (e *Executor) composePublicPort(row map[string]any) (int, error) {
	labels := labelsOf(row)
	raw := contract.PyStr(labels["org.cloudiff.public-port"])
	if port, err := strconv.Atoi(raw); err == nil && port >= 1 && port <= 65535 {
		return port, nil
	}
	ports := composeTCPPorts(row)
	for _, port := range ports {
		if port == 80 {
			return 80, nil
		}
	}
	if len(ports) == 1 {
		return ports[0], nil
	}
	return 0, contract.Conflict("compose_public_port_ambiguous", "O serviço público Compose deve expor porta 80, uma única porta TCP ou org.cloudiff.public-port.", jsonx.O(
		"service", contract.PyStr(labels["com.docker.compose.service"]),
		"ports", ports,
	))
}

func healthOptions(health map[string]any) ([]string, error) {
	test := arr(health["Test"])
	if len(test) == 0 {
		return nil, nil
	}
	if len(test) < 2 {
		return nil, contract.Conflict("compose_healthcheck_unsupported", "Healthcheck Compose deve usar CMD-SHELL ou CMD.", nil)
	}
	kind := contract.PyStr(test[0])
	var command string
	switch kind {
	case "CMD-SHELL":
		command = contract.PyStr(test[1])
	case "CMD":
		parts := make([]string, 0, len(test)-1)
		for _, item := range test[1:] {
			parts = append(parts, shellQuote(contract.PyStr(item)))
		}
		command = "exec " + strings.Join(parts, " ")
	default:
		return nil, contract.Conflict("compose_healthcheck_unsupported", "Healthcheck Compose deve usar CMD-SHELL ou CMD.", nil)
	}
	out := []string{"--health-cmd", command}
	for _, pair := range [][2]string{{"Interval", "--health-interval"}, {"Timeout", "--health-timeout"}, {"StartPeriod", "--health-start-period"}} {
		value, _ := contract.AsInt(health[pair[0]])
		if value > 0 {
			out = append(out, pair[1], strconv.Itoa(value)+"ns")
		}
	}
	retries, _ := contract.AsInt(health["Retries"])
	if retries > 0 {
		out = append(out, "--health-retries", strconv.Itoa(retries))
	}
	return out, nil
}

var shellSafe = func(value string) bool {
	if value == "" {
		return false
	}
	for _, char := range value {
		if !(char == '_' || char == '-' || char == '.' || char == '/' || char == ':' || char == '@' || char == '%' || char == '+' || char == '=' || char == ',' || (char >= 'a' && char <= 'z') || (char >= 'A' && char <= 'Z') || (char >= '0' && char <= '9')) {
			return false
		}
	}
	return true
}

func shellQuote(value string) string {
	if shellSafe(value) {
		return value
	}
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

func (e *Executor) effectiveVariables(variables map[string]map[string]string, service string) (map[string]string, error) {
	merged := map[string]string{}
	for key, value := range variables[""] {
		merged[key] = value
	}
	for key, value := range variables[service] {
		merged[key] = value
	}
	for name := range merged {
		if !contract.EnvNamePattern.MatchString(name) {
			return nil, contract.BadRequest("invalid_environment_name", "Nome de variável de ambiente inválido.", jsonx.O("service", service, "name", name))
		}
	}
	return merged, nil
}

// ---------------------------------------------------------------- records ---

// serviceRecord is persisted as JSON inside deployments.services_json.
type serviceRecord map[string]any

func (e *Executor) recordRuntimeState(request runtimeStateRequest, configuration runtimeConfiguration, status string) error {
	variableNames := map[string][]string{}
	for service, values := range request.Variables {
		names := make([]string, 0, len(values))
		for name := range values {
			names = append(names, name)
		}
		sort.Strings(names)
		variableNames[service] = names
	}
	rawNames, err := jsonx.Marshal(variableNames)
	if err != nil {
		return err
	}
	record := state.RuntimeState{
		ProjectSlug:              request.ProjectSlug,
		Environment:              request.Environment,
		DeploymentID:             request.DeploymentID,
		Status:                   status,
		ConfigRevision:           request.ConfigRevision,
		ConfigDigest:             request.ConfigDigest,
		ToolchainDigest:          request.ToolchainDigest,
		BuildEnvironmentDigest:   configuration.BuildEnvironmentDigest,
		RuntimeEnvironmentDigest: configuration.RuntimeEnvironmentDigest,
		EnvironmentDigest:        configuration.EnvironmentDigest,
		BuildJobID:               request.BuildJobID,
		VariableNamesJSON:        string(rawNames),
		UpdatedAt:                e.now().Unix(),
	}
	if record.EnvironmentDigest == "" {
		record.EnvironmentDigest = request.VariablesDigest
	}
	if record.RuntimeEnvironmentDigest == "" {
		record.RuntimeEnvironmentDigest = request.VariablesDigest
	}
	return e.store.PutRuntimeState(record)
}

type runtimeStateRequest struct {
	ProjectSlug     string
	Environment     string
	DeploymentID    string
	ConfigRevision  int
	ConfigDigest    string
	ToolchainDigest string
	BuildJobID      string
	VariablesDigest string
	Variables       map[string]map[string]string
}

type runtimeConfiguration struct {
	BuildEnvironmentDigest   string
	RuntimeEnvironmentDigest string
	EnvironmentDigest        string
	BuildJobID               string
}

// ----------------------------------------------------------------- helpers ---

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func matchesDigest(expected, actual string) bool {
	return hmac.Equal([]byte(strings.ToLower(expected)), []byte(strings.ToLower(actual)))
}

func joinedDigest(parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "|")))
	return hex.EncodeToString(sum[:])
}

func (e *Executor) cleanupRuntimeDir(deploymentID string) {
	_ = os.RemoveAll(filepath.Join(e.cfg.RuntimeRoot, deploymentID))
}

// Counts powers GET /health.
func (e *Executor) Counts() map[string]int { return e.store.CountByStatus() }

// decodeJSONUseNumber keeps numeric literals intact so digests recomputed from
// a file match the digest produced before serialisation.
func decodeJSONUseNumber(raw []byte) (map[string]any, error) {
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.UseNumber()
	var value map[string]any
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	return value, nil
}
