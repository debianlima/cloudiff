package dockerops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"

	"cloudiff.local/agents/komodo-agent/internal/hostcmd"
)

// Timeouts bounds each docker invocation. Stop and Restart add the requested
// grace period on top of the Stop base.
type Timeouts struct {
	Inspect time.Duration
	Run     time.Duration
	Start   time.Duration
	Stop    time.Duration
	Remove  time.Duration
	Commit  time.Duration
	Build   time.Duration
	Network time.Duration
}

// DefaultTimeouts returns bounded defaults per operation. The caller context
// deadline, when shorter, still wins inside hostcmd.Exec.
func DefaultTimeouts() Timeouts {
	return Timeouts{
		Inspect: 15 * time.Second,
		Run:     120 * time.Second,
		Start:   30 * time.Second,
		Stop:    45 * time.Second,
		Remove:  60 * time.Second,
		Commit:  300 * time.Second,
		Build:   600 * time.Second,
		Network: 30 * time.Second,
	}
}

// HostOptions configures HostOps. Runner is required; Logger and zero
// Timeouts are optional.
type HostOptions struct {
	Runner   hostcmd.Runner
	Policy   Policy
	Logger   *slog.Logger
	Timeouts Timeouts
}

// HostOps implements DockerOps by running fixed `docker` argv through a
// hostcmd.Runner (no shell, empty stdin, bounded timeout).
type HostOps struct {
	runner   hostcmd.Runner
	policy   Policy
	logger   *slog.Logger
	timeouts Timeouts
}

// NewHost builds the host-backed DockerOps. It fails closed when no runner is
// supplied so a wiring mistake cannot silently execute the real docker binary
// in tests.
func NewHost(opts HostOptions) (*HostOps, error) {
	if opts.Runner == nil {
		return nil, fmt.Errorf("%w: hostcmd.Runner is required", ErrUnavailable)
	}
	t := opts.Timeouts
	def := DefaultTimeouts()
	if t.Inspect <= 0 {
		t.Inspect = def.Inspect
	}
	if t.Run <= 0 {
		t.Run = def.Run
	}
	if t.Start <= 0 {
		t.Start = def.Start
	}
	if t.Stop <= 0 {
		t.Stop = def.Stop
	}
	if t.Remove <= 0 {
		t.Remove = def.Remove
	}
	if t.Commit <= 0 {
		t.Commit = def.Commit
	}
	if t.Build <= 0 {
		t.Build = def.Build
	}
	if t.Network <= 0 {
		t.Network = def.Network
	}
	return &HostOps{runner: opts.Runner, policy: opts.Policy, logger: opts.Logger, timeouts: t}, nil
}

var (
	_ DockerOps = (*HostOps)(nil)

	reRunContainerID = regexp.MustCompile(`^[0-9a-f]{12,64}$`)
	reImageIDOut     = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
)

const maxErrorDetail = 600

// InspectContainer implements DockerOps.
func (o *HostOps) InspectContainer(ctx context.Context, ref string) (ContainerInspect, error) {
	args, err := containerInspectArgs(o.policy, ref)
	if err != nil {
		return ContainerInspect{}, err
	}
	res, err := o.exec(ctx, OpInspectContainer, o.timeouts.Inspect, args)
	if err != nil {
		if isNoSuchContainer(err) {
			return ContainerInspect{}, &NotFoundError{Kind: "container"}
		}
		return ContainerInspect{}, err
	}
	var rows []ContainerInspect
	if err := json.Unmarshal([]byte(res.Stdout), &rows); err != nil || len(rows) != 1 {
		return ContainerInspect{}, &ResponseError{Op: OpInspectContainer, Reason: "unexpected inspect output"}
	}
	return rows[0], nil
}

// InspectImage implements DockerOps.
func (o *HostOps) InspectImage(ctx context.Context, ref string) (ImageInspect, error) {
	args, err := imageInspectArgs(o.policy, ref)
	if err != nil {
		return ImageInspect{}, err
	}
	res, err := o.exec(ctx, OpInspectImage, o.timeouts.Inspect, args)
	if err != nil {
		if isNoSuchImage(err) {
			return ImageInspect{}, &NotFoundError{Kind: "image"}
		}
		return ImageInspect{}, err
	}
	var rows []ImageInspect
	if err := json.Unmarshal([]byte(res.Stdout), &rows); err != nil || len(rows) != 1 {
		return ImageInspect{}, &ResponseError{Op: OpInspectImage, Reason: "unexpected inspect output"}
	}
	return rows[0], nil
}

// Run implements DockerOps.
func (o *HostOps) Run(ctx context.Context, spec RunSpec) (RunResult, error) {
	args, err := runArgs(o.policy, spec)
	if err != nil {
		return RunResult{}, err
	}
	res, err := o.exec(ctx, OpRun, o.timeouts.Run, args)
	if err != nil {
		return RunResult{}, err
	}
	id := strings.TrimSpace(res.Stdout)
	if !reRunContainerID.MatchString(id) {
		return RunResult{}, &ResponseError{Op: OpRun, Reason: "docker run did not return a container id"}
	}
	return RunResult{ID: id, Name: spec.Name}, nil
}

// Start implements DockerOps.
func (o *HostOps) Start(ctx context.Context, ref string) error {
	args, err := startArgs(o.policy, ref)
	if err != nil {
		return err
	}
	_, err = o.exec(ctx, OpStart, o.timeouts.Start, args)
	return err
}

// Stop implements DockerOps.
func (o *HostOps) Stop(ctx context.Context, ref string, graceSeconds int) error {
	args, err := stopArgs(o.policy, ref, graceSeconds)
	if err != nil {
		return err
	}
	_, err = o.exec(ctx, OpStop, graceTimeout(o.timeouts.Stop, graceSeconds), args)
	return err
}

// Restart implements DockerOps.
func (o *HostOps) Restart(ctx context.Context, ref string, graceSeconds int) error {
	args, err := restartArgs(o.policy, ref, graceSeconds)
	if err != nil {
		return err
	}
	_, err = o.exec(ctx, OpRestart, graceTimeout(o.timeouts.Stop, graceSeconds), args)
	return err
}

// Remove implements DockerOps.
func (o *HostOps) Remove(ctx context.Context, ref string, opts RemoveOptions) error {
	args, err := removeArgs(o.policy, ref, opts)
	if err != nil {
		return err
	}
	_, err = o.exec(ctx, OpRemove, o.timeouts.Remove, args)
	return err
}

// Commit implements DockerOps. It returns the new image ID normalized to
// sha256:<64 hex>.
func (o *HostOps) Commit(ctx context.Context, spec CommitSpec) (string, error) {
	args, err := commitArgs(o.policy, spec)
	if err != nil {
		return "", err
	}
	res, err := o.exec(ctx, OpCommit, o.timeouts.Commit, args)
	if err != nil {
		return "", err
	}
	return imageIDFromOutput(OpCommit, res.Stdout)
}

// Build implements DockerOps. It returns the new image ID normalized to
// sha256:<64 hex>.
func (o *HostOps) Build(ctx context.Context, spec BuildSpec) (string, error) {
	args, err := buildArgs(o.policy, spec)
	if err != nil {
		return "", err
	}
	res, err := o.exec(ctx, OpBuild, o.timeouts.Build, args)
	if err != nil {
		return "", err
	}
	return imageIDFromOutput(OpBuild, res.Stdout)
}

// NetworkConnect implements DockerOps.
func (o *HostOps) NetworkConnect(ctx context.Context, spec NetworkConnectSpec) error {
	args, err := networkConnectArgs(o.policy, spec)
	if err != nil {
		return err
	}
	_, err = o.exec(ctx, OpNetworkConnect, o.timeouts.Network, args)
	return err
}

// NetworkDisconnect implements DockerOps.
func (o *HostOps) NetworkDisconnect(ctx context.Context, spec NetworkDisconnectSpec) error {
	args, err := networkDisconnectArgs(o.policy, spec)
	if err != nil {
		return err
	}
	_, err = o.exec(ctx, OpNetworkDisconnect, o.timeouts.Network, args)
	return err
}

func graceTimeout(base time.Duration, graceSeconds int) time.Duration {
	return base + time.Duration(graceSeconds)*time.Second
}

// exec runs one fixed docker argv through the hostcmd runner. Only the
// operation name, exit code and duration are logged: argv, refs and process
// output never reach the logger.
func (o *HostOps) exec(ctx context.Context, op string, timeout time.Duration, args []string) (hostcmd.Result, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	start := time.Now()
	res := o.runner.Run(ctx, Binary, args, "", timeout)
	var err error
	if !res.OK() {
		// Only stderr feeds the error detail. stdout is the data channel
		// (`docker inspect` prints container environment values, which may
		// include secrets), so it must never be copied into an error string.
		detail := strings.Join(strings.Fields(res.Stderr), " ")
		if detail == "" && res.Err != nil {
			detail = res.Err.Error()
		}
		err = &CommandError{
			Op:       op,
			ExitCode: res.ExitCode,
			Detail:   hostcmd.ClipHead(detail, maxErrorDetail),
			Err:      res.Err,
		}
	}
	if o.logger != nil {
		attrs := []any{
			"op", op,
			"ok", err == nil,
			"exit_code", res.ExitCode,
			"duration_ms", float64(time.Since(start).Microseconds()) / 1000.0,
		}
		if err != nil {
			o.logger.Warn("docker_op", attrs...)
		} else {
			o.logger.Info("docker_op", attrs...)
		}
	}
	return res, err
}

func imageIDFromOutput(op, stdout string) (string, error) {
	id := strings.TrimSpace(stdout)
	if reHex64.MatchString(id) {
		id = "sha256:" + id
	}
	if !reImageIDOut.MatchString(id) {
		return "", &ResponseError{Op: op, Reason: "docker did not return a sha256 image id"}
	}
	return id, nil
}

func isNoSuchContainer(err error) bool {
	var ce *CommandError
	if !errors.As(err, &ce) {
		return false
	}
	detail := strings.ToLower(ce.Detail)
	return strings.Contains(detail, "no such container") || strings.Contains(detail, "no such object")
}

func isNoSuchImage(err error) bool {
	var ce *CommandError
	if !errors.As(err, &ce) {
		return false
	}
	detail := strings.ToLower(ce.Detail)
	return strings.Contains(detail, "no such image") || strings.Contains(detail, "no such object")
}
