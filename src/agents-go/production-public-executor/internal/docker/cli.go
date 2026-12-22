package docker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"sort"
	"strings"
	"time"

	"github.com/debianlima/cloudiff/agents/production-public-executor/internal/retry"
)

// CommandError reports a docker CLI failure. It never contains environment
// variables, so the bearer token cannot leak through it.
type CommandError struct {
	Args     []string
	Err      error
	Stderr   string
	TimedOut bool
}

func (e *CommandError) Error() string {
	cmd := strings.Join(e.Args, " ")
	if len(cmd) > 240 {
		cmd = cmd[:240] + "…"
	}
	msg := strings.TrimSpace(e.Stderr)
	if len(msg) > 512 {
		msg = msg[:512] + "…"
	}
	if msg != "" {
		return fmt.Sprintf("docker %s: %v: %s", cmd, e.Err, msg)
	}
	return fmt.Sprintf("docker %s: %v", cmd, e.Err)
}

func (e *CommandError) Unwrap() error { return e.Err }

// CLI implements Runtime through the docker command line.
type CLI struct {
	Bin     string
	Timeout time.Duration
}

// NewCLI returns a CLI runtime. An empty bin defaults to "docker".
func NewCLI(bin string, timeout time.Duration) *CLI {
	if bin == "" {
		bin = "docker"
	}
	return &CLI{Bin: bin, Timeout: timeout}
}

func (c *CLI) command(ctx context.Context, args ...string) ([]byte, error) {
	if c.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.Timeout)
		defer cancel()
	}
	cmd := exec.CommandContext(ctx, c.Bin, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err != nil {
		timedOut := errors.Is(ctx.Err(), context.DeadlineExceeded)
		return nil, &CommandError{Args: args, Err: err, Stderr: stderr.String(), TimedOut: timedOut}
	}
	return stdout.Bytes(), nil
}

func (c *CLI) read(ctx context.Context, args ...string) ([]byte, error) {
	var out []byte
	err := retry.Do(ctx, 3, 200*time.Millisecond, func(ctx context.Context) error {
		b, err := c.command(ctx, args...)
		if err != nil {
			return err
		}
		out = b
		return nil
	}, isTransient)
	return out, err
}

func isTransient(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) {
		return false
	}
	var ce *CommandError
	if errors.As(err, &ce) {
		if ce.TimedOut {
			return true
		}
		msg := strings.ToLower(ce.Stderr)
		for _, needle := range []string{
			"cannot connect to the docker daemon",
			"connection refused",
			"docker daemon is not running",
			"is the docker daemon running",
			"i/o timeout",
			"temporary failure",
			"broken pipe",
			"unexpected eof",
		} {
			if strings.Contains(msg, needle) {
				return true
			}
		}
		return false
	}
	return errors.Is(err, context.DeadlineExceeded)
}

// Ping checks the daemon and returns the server version.
func (c *CLI) Ping(ctx context.Context) error {
	out, err := c.read(ctx, "version", "--format", "{{.Server.Version}}")
	if err != nil {
		return err
	}
	if strings.TrimSpace(string(out)) == "" {
		return errors.New("docker version returned no server version")
	}
	return nil
}

// InspectImage returns the resolved image id and configured user.
func (c *CLI) InspectImage(ctx context.Context, imageID string) (Image, error) {
	out, err := c.read(ctx, "image", "inspect", imageID)
	if err != nil {
		return Image{}, err
	}
	var items []struct {
		ID     string `json:"Id"`
		Config struct {
			User string `json:"User"`
		} `json:"Config"`
	}
	if err := json.Unmarshal(out, &items); err != nil {
		return Image{}, &CommandError{Args: []string{"image", "inspect", imageID}, Err: fmt.Errorf("decode inspect: %w", err)}
	}
	if len(items) == 0 || items[0].ID == "" {
		return Image{}, &CommandError{Args: []string{"image", "inspect", imageID}, Err: errors.New("empty inspect result")}
	}
	return Image{ID: items[0].ID, User: items[0].Config.User}, nil
}

type inspectPayload struct {
	ID    string `json:"Id"`
	Name  string `json:"Name"`
	Image string `json:"Image"`
	State struct {
		Status  string `json:"Status"`
		Running bool   `json:"Running"`
	} `json:"State"`
	Config struct {
		Image  string            `json:"Image"`
		Labels map[string]string `json:"Labels"`
	} `json:"Config"`
	NetworkSettings struct {
		Networks map[string]struct {
			IPAddress string   `json:"IPAddress"`
			Aliases   []string `json:"Aliases"`
		} `json:"Networks"`
	} `json:"NetworkSettings"`
}

func parseInspectPayload(out []byte) ([]Container, error) {
	var items []inspectPayload
	if err := json.Unmarshal(out, &items); err != nil {
		return nil, fmt.Errorf("decode container inspect: %w", err)
	}
	containers := make([]Container, 0, len(items))
	for _, item := range items {
		c := Container{
			ID:        item.ID,
			Name:      strings.TrimPrefix(item.Name, "/"),
			Image:     item.Config.Image,
			ImageID:   item.Image,
			State:     item.State.Status,
			Running:   item.State.Running,
			Labels:    item.Config.Labels,
			Endpoints: map[string]Endpoint{},
		}
		if c.Labels == nil {
			c.Labels = map[string]string{}
		}
		for network, ep := range item.NetworkSettings.Networks {
			aliases := append([]string(nil), ep.Aliases...)
			c.Endpoints[network] = Endpoint{IPAddress: ep.IPAddress, Aliases: aliases, Connected: true}
		}
		containers = append(containers, c)
	}
	return containers, nil
}

// InspectContainer returns one container by name or id.
func (c *CLI) InspectContainer(ctx context.Context, name string) (Container, error) {
	out, err := c.read(ctx, "inspect", name)
	if err != nil {
		return Container{}, err
	}
	items, err := parseInspectPayload(out)
	if err != nil {
		return Container{}, &CommandError{Args: []string{"inspect", name}, Err: err}
	}
	if len(items) == 0 {
		return Container{}, &CommandError{Args: []string{"inspect", name}, Err: errors.New("empty inspect result")}
	}
	return items[0], nil
}

// ListContainers returns all containers (running or not) matching every label
// filter.
func (c *CLI) ListContainers(ctx context.Context, filters map[string]string) ([]Container, error) {
	keys := make([]string, 0, len(filters))
	for k := range filters {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	args := []string{"ps", "-aq"}
	for _, k := range keys {
		args = append(args, "--filter", "label="+k+"="+filters[k])
	}
	out, err := c.read(ctx, args...)
	if err != nil {
		return nil, err
	}
	fields := strings.Fields(string(out))
	if len(fields) == 0 {
		return []Container{}, nil
	}
	inspectArgs := append([]string{"inspect"}, fields...)
	raw, err := c.read(ctx, inspectArgs...)
	if err != nil {
		return nil, err
	}
	items, err := parseInspectPayload(raw)
	if err != nil {
		return nil, &CommandError{Args: inspectArgs, Err: err}
	}
	return items, nil
}

// CreateContainer creates a container without starting it. Mutations are not
// retried: a duplicate create must never be produced by a retry.
func (c *CLI) CreateContainer(ctx context.Context, spec CreateSpec) error {
	_, err := c.command(ctx, createArgs(spec)...)
	return err
}

func createArgs(spec CreateSpec) []string {
	args := []string{"create", "--name", spec.Name}
	if spec.ReadOnly {
		args = append(args, "--read-only")
	}
	if spec.User != "" {
		args = append(args, "--user", spec.User)
	}
	for _, t := range spec.Tmpfs {
		args = append(args, "--tmpfs", t)
	}
	if spec.Memory != "" {
		args = append(args, "--memory", spec.Memory)
	}
	if spec.PidsLimit > 0 {
		args = append(args, "--pids-limit", fmt.Sprintf("%d", spec.PidsLimit))
	}
	for _, cap := range spec.CapDrop {
		args = append(args, "--cap-drop", cap)
	}
	for _, opt := range spec.SecurityOpts {
		args = append(args, "--security-opt", opt)
	}
	keys := make([]string, 0, len(spec.Labels))
	for k := range spec.Labels {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		args = append(args, "--label", k+"="+spec.Labels[k])
	}
	args = append(args, spec.Image)
	return args
}

// StartContainer starts a previously created container.
func (c *CLI) StartContainer(ctx context.Context, name string) error {
	_, err := c.command(ctx, "start", name)
	return err
}

// RemoveContainer force-removes a container. Callers that follow the Python
// contract ignore "not found" errors themselves.
func (c *CLI) RemoveContainer(ctx context.Context, name string) error {
	_, err := c.command(ctx, "rm", "-f", name)
	return err
}

func connectArgs(network, container string, aliases []string) []string {
	args := []string{"network", "connect"}
	for _, a := range aliases {
		if a != "" {
			args = append(args, "--alias", a)
		}
	}
	args = append(args, network, container)
	return args
}

// ConnectNetwork attaches a container to a network, optionally with aliases.
func (c *CLI) ConnectNetwork(ctx context.Context, network, container string, aliases []string) error {
	_, err := c.command(ctx, connectArgs(network, container, aliases)...)
	return err
}

// DisconnectNetwork detaches a container from a network.
func (c *CLI) DisconnectNetwork(ctx context.Context, network, container string) error {
	_, err := c.command(ctx, "network", "disconnect", network, container)
	return err
}
