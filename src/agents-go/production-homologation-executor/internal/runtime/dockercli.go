package runtime

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os/exec"
	"strings"
	"time"

	"cloudiff.dev/agents/production-homologation-executor/internal/domain"
)

// SmokePath is where a homologation candidate exposes its health payload.
// Kept in domain so the contract documents it once.
const maxSmokeBody = 1 << 20 // 1 MiB

// Runner abstracts process execution so the docker argument construction is
// testable without a daemon.
type Runner interface {
	Output(ctx context.Context, name string, args ...string) ([]byte, error)
	Run(ctx context.Context, name string, args ...string) error
}

// ExecRunner runs the real binary.
type ExecRunner struct{}

// Output implements Runner.
func (ExecRunner) Output(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, truncate(stderr.String(), 512))
	}
	return out, nil
}

// Run implements Runner.
func (ExecRunner) Run(ctx context.Context, name string, args ...string) error {
	out, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, truncate(string(out), 512))
	}
	return nil
}

func truncate(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// Options configures the docker CLI client.
type Options struct {
	Binary       string        // default "docker"
	Network      string        // publication network
	SmokePort    string        // default "8080"
	Timeout      time.Duration // per docker command
	SmokeTimeout time.Duration // per smoke HTTP request
	HTTPClient   *http.Client  // optional; used for smoke
	OnOp         func(op string, ok bool)
}

// Client is the production Runtime. It never builds a shell command: every
// argument is passed to exec directly.
type Client struct {
	runner       Runner
	binary       string
	network      string
	smokePort    string
	timeout      time.Duration
	smokeTimeout time.Duration
	httpClient   *http.Client
	onOp         func(string, bool)
}

// NewDockerCLI returns a Client. A nil runner uses ExecRunner.
func NewDockerCLI(runner Runner, opts Options) *Client {
	if runner == nil {
		runner = ExecRunner{}
	}
	bin := opts.Binary
	if bin == "" {
		bin = "docker"
	}
	port := opts.SmokePort
	if port == "" {
		port = "8080"
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = 45 * time.Second
	}
	smokeTimeout := opts.SmokeTimeout
	if smokeTimeout <= 0 {
		smokeTimeout = 10 * time.Second
	}
	client := opts.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: smokeTimeout}
	}
	return &Client{
		runner:       runner,
		binary:       bin,
		network:      opts.Network,
		smokePort:    port,
		timeout:      timeout,
		smokeTimeout: smokeTimeout,
		httpClient:   client,
		onOp:         opts.OnOp,
	}
}

func (c *Client) observe(op string, err error) {
	if c.onOp != nil {
		c.onOp(op, err == nil)
	}
}

func (c *Client) ctx(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, c.timeout)
}

// Ping implements Runtime.
func (c *Client) Ping(ctx context.Context) error {
	ctx, cancel := c.ctx(ctx)
	defer cancel()
	_, err := c.runner.Output(ctx, c.binary, "version", "--format", "{{.Server.Version}}")
	c.observe("version", err)
	return err
}

// ProveImage implements Runtime. Any inspect failure surfaces as the
// validation error image_not_found, exactly like the Python executor.
func (c *Client) ProveImage(ctx context.Context, imageID string) (ImageProof, error) {
	if !domain.ImageIDPattern.MatchString(imageID) {
		return ImageProof{}, domain.Invalid(domain.CodeInvalidImageID)
	}
	ctx, cancel := c.ctx(ctx)
	defer cancel()
	out, err := c.runner.Output(ctx, c.binary, "image", "inspect", imageID)
	c.observe("image_inspect", err)
	if err != nil {
		return ImageProof{}, domain.Invalid(domain.CodeImageNotFound)
	}
	var inspected []struct {
		ID     string `json:"Id"`
		Config struct {
			User string `json:"User"`
		} `json:"Config"`
	}
	if err := json.Unmarshal(out, &inspected); err != nil || len(inspected) == 0 {
		return ImageProof{}, domain.Invalid(domain.CodeImageNotFound)
	}
	proof := ImageProof{ID: inspected[0].ID, User: inspected[0].Config.User}
	if !isRootless(proof.User) {
		return ImageProof{}, domain.Invalid(domain.CodeImageNotRootless)
	}
	return proof, nil
}

func isRootless(user string) bool {
	first, _, _ := strings.Cut(user, ":")
	switch first {
	case "", "0", "root":
		return false
	default:
		return true
	}
}

// Remove implements Runtime. `docker rm -f` on a missing container exits
// non-zero; the Python executor ignores that, and so do we.
func (c *Client) Remove(ctx context.Context, name string) error {
	ctx, cancel := c.ctx(ctx)
	defer cancel()
	out, err := c.runner.Output(ctx, c.binary, "rm", "-f", name)
	c.observe("rm", err)
	if err != nil {
		if isMissingContainer(out, err) {
			return nil
		}
		return err
	}
	return nil
}

func isMissingContainer(out []byte, err error) bool {
	msg := strings.ToLower(string(out) + " " + err.Error())
	return strings.Contains(msg, "no such container") || strings.Contains(msg, "no such object")
}

// Create implements Runtime with the exact hardening flags of the Python
// executor.
func (c *Client) Create(ctx context.Context, spec ContainerSpec) error {
	ctx, cancel := c.ctx(ctx)
	defer cancel()
	args := []string{
		"create",
		"--name", spec.Name,
		"--read-only",
		"--user", spec.User,
		"--tmpfs", spec.Tmpfs,
		"--memory", spec.Memory,
		"--pids-limit", fmt.Sprintf("%d", spec.PIDs),
	}
	for _, cap := range spec.CapDrop {
		args = append(args, "--cap-drop", cap)
	}
	args = append(args, "--security-opt", "no-new-privileges", spec.ImageID)
	err := c.runner.Run(ctx, c.binary, args...)
	c.observe("create", err)
	return err
}

// Start implements Runtime.
func (c *Client) Start(ctx context.Context, name string) error {
	ctx, cancel := c.ctx(ctx)
	defer cancel()
	err := c.runner.Run(ctx, c.binary, "start", name)
	c.observe("start", err)
	return err
}

// Running implements Runtime.
func (c *Client) Running(ctx context.Context, name string) (bool, error) {
	ctx, cancel := c.ctx(ctx)
	defer cancel()
	out, err := c.runner.Output(ctx, c.binary, "inspect", "-f", "{{.State.Running}}", name)
	c.observe("inspect_running", err)
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(string(out)) == "true", nil
}

// Connect implements Runtime.
func (c *Client) Connect(ctx context.Context, network, name, alias string) error {
	ctx, cancel := c.ctx(ctx)
	defer cancel()
	args := []string{"network", "connect"}
	if alias != "" {
		args = append(args, "--alias", alias)
	}
	args = append(args, network, name)
	err := c.runner.Run(ctx, c.binary, args...)
	c.observe("network_connect", err)
	return err
}

// Disconnect implements Runtime.
func (c *Client) Disconnect(ctx context.Context, network, name string) error {
	ctx, cancel := c.ctx(ctx)
	defer cancel()
	err := c.runner.Run(ctx, c.binary, "network", "disconnect", network, name)
	c.observe("network_disconnect", err)
	return err
}

// Networks implements Runtime.
func (c *Client) Networks(ctx context.Context, name string) (map[string]struct{}, error) {
	ctx, cancel := c.ctx(ctx)
	defer cancel()
	out, err := c.runner.Output(ctx, c.binary, "inspect", "-f", "{{json .NetworkSettings.Networks}}", name)
	c.observe("inspect_networks", err)
	if err != nil {
		return nil, err
	}
	var nets map[string]json.RawMessage
	if err := json.Unmarshal(out, &nets); err != nil {
		return nil, fmt.Errorf("decode networks of %s: %w", name, err)
	}
	set := make(map[string]struct{}, len(nets))
	for netName := range nets {
		set[netName] = struct{}{}
	}
	return set, nil
}

// Address returns the container IP on the publication network.
func (c *Client) Address(ctx context.Context, name string) (string, error) {
	ctx, cancel := c.ctx(ctx)
	defer cancel()
	out, err := c.runner.Output(ctx, c.binary, "inspect", "-f", "{{json .NetworkSettings.Networks}}", name)
	c.observe("inspect_address", err)
	if err != nil {
		return "", err
	}
	var nets map[string]struct {
		IPAddress string `json:"IPAddress"`
	}
	if err := json.Unmarshal(out, &nets); err != nil {
		return "", fmt.Errorf("decode networks of %s: %w", name, err)
	}
	netName := c.network
	if netName == "" {
		netName = domain.DefaultNetwork
	}
	ip := nets[netName].IPAddress
	if ip == "" {
		return "", domain.Operational(domain.CodeCandidateIPMissing, "inspect_address", errors.New("no IP on "+netName))
	}
	return ip, nil
}

// Smoke implements Runtime.
func (c *Client) Smoke(ctx context.Context, name string) (domain.SmokeProof, error) {
	ip, err := c.Address(ctx, name)
	if err != nil {
		return domain.SmokeProof{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, c.smokeTimeout)
	defer cancel()
	url := "http://" + net.JoinHostPort(ip, c.smokePort) + domain.SmokePath
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return domain.SmokeProof{}, fmt.Errorf("build smoke request: %w", err)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return domain.SmokeProof{}, domain.Operational(domain.CodeCandidateSmokeFailed, "smoke", err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxSmokeBody+1))
	if err != nil {
		return domain.SmokeProof{}, domain.Operational(domain.CodeCandidateSmokeFailed, "smoke", err)
	}
	if len(body) > maxSmokeBody {
		return domain.SmokeProof{}, domain.Operational(domain.CodeCandidateSmokeFailed, "smoke", errors.New("smoke body too large"))
	}
	if resp.StatusCode != http.StatusOK {
		return domain.SmokeProof{}, domain.Operational(domain.CodeCandidateSmokeFailed, "smoke", fmt.Errorf("unexpected status %d", resp.StatusCode))
	}
	sum := sha256.Sum256(body)
	return domain.SmokeProof{
		Status: resp.StatusCode,
		SHA256: hex.EncodeToString(sum[:]),
		Size:   len(body),
	}, nil
}
