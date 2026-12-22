package executor

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"

	"cloudiff.local/production-canary-executor/internal/engine"
	"cloudiff.local/production-canary-executor/internal/logging"
	"cloudiff.local/production-canary-executor/internal/metrics"
	"cloudiff.local/production-canary-executor/internal/probe"
	"cloudiff.local/production-canary-executor/internal/state"
	"cloudiff.local/production-canary-executor/internal/version"
)

var (
	deployExecRe   = regexp.MustCompile(`^can_[0-9a-f]{24}$`)
	rollbackExecRe = regexp.MustCompile(`^crb_[0-9a-f]{24}$`)
	imageIDRe      = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	slugRe         = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{1,62}$`)
)

// Container resource limits, copied from the `docker create` line of the Python
// original (line 26).
const (
	ContainerUser     = "65532:65532"
	ContainerMemory   = 128 << 20
	ContainerPIDs     = 128
	ContainerTmpfsKey = "/tmp"
	ContainerTmpfsOpt = "rw,noexec,nosuid,size=16m,mode=1777"
)

// Config holds the executor constants that are not deployment-specific.
type Config struct {
	Slug    string
	Network string
	Alias   string

	SettleDelay     time.Duration
	LockWait        time.Duration
	MutationTimeout time.Duration

	ImageInspectTimeout    time.Duration
	ContainerCreateTimeout time.Duration
	ContainerStartTimeout  time.Duration
	NetworkTimeout         time.Duration
	InspectTimeout         time.Duration
	RemoveTimeout          time.Duration
	ProbeTimeout           time.Duration
}

// DefaultConfig reproduces the Python constants and the Go-only timeouts.
func DefaultConfig() Config {
	return Config{
		Slug:                   "atalhos-cloudif-iff1860746",
		Network:                "cloudif-production-canary",
		Alias:                  "cloudif-prod-canary",
		SettleDelay:            2 * time.Second,
		LockWait:               30 * time.Second,
		MutationTimeout:        120 * time.Second,
		ImageInspectTimeout:    10 * time.Second,
		ContainerCreateTimeout: 30 * time.Second,
		ContainerStartTimeout:  30 * time.Second,
		NetworkTimeout:         10 * time.Second,
		InspectTimeout:         10 * time.Second,
		RemoveTimeout:          30 * time.Second,
		ProbeTimeout:           10 * time.Second,
	}
}

func (c Config) withDefaults() Config {
	d := DefaultConfig()
	if c.Slug == "" {
		c.Slug = d.Slug
	}
	if c.Network == "" {
		c.Network = d.Network
	}
	if c.Alias == "" {
		c.Alias = d.Alias
	}
	// SettleDelay is intentionally not defaulted here: DefaultConfig() carries
	// the Python 2 s, and an explicit 0 (SETTLE_DELAY=0s in tests or cutover
	// tooling) must mean "no settle".
	if c.LockWait == 0 {
		c.LockWait = d.LockWait
	}
	if c.MutationTimeout == 0 {
		c.MutationTimeout = d.MutationTimeout
	}
	if c.ImageInspectTimeout == 0 {
		c.ImageInspectTimeout = d.ImageInspectTimeout
	}
	if c.ContainerCreateTimeout == 0 {
		c.ContainerCreateTimeout = d.ContainerCreateTimeout
	}
	if c.ContainerStartTimeout == 0 {
		c.ContainerStartTimeout = d.ContainerStartTimeout
	}
	if c.NetworkTimeout == 0 {
		c.NetworkTimeout = d.NetworkTimeout
	}
	if c.InspectTimeout == 0 {
		c.InspectTimeout = d.InspectTimeout
	}
	if c.RemoveTimeout == 0 {
		c.RemoveTimeout = d.RemoveTimeout
	}
	if c.ProbeTimeout == 0 {
		c.ProbeTimeout = d.ProbeTimeout
	}
	return c
}

// Deps are the injected ports.
type Deps struct {
	Engine  engine.Engine
	Prober  probe.Prober
	Store   state.Store
	Metrics *metrics.Registry
	Logger  *slog.Logger
	Now     func() time.Time
}

// Service is the canary release state machine.
type Service struct {
	cfg  Config
	deps Deps
	gate chan struct{}
}

// New validates dependencies and returns a Service.
func New(cfg Config, deps Deps) (*Service, error) {
	if deps.Engine == nil {
		return nil, fmt.Errorf("executor: nil engine")
	}
	if deps.Prober == nil {
		return nil, fmt.Errorf("executor: nil prober")
	}
	if deps.Store == nil {
		return nil, fmt.Errorf("executor: nil store")
	}
	if deps.Metrics == nil {
		deps.Metrics = metrics.New(version.Version)
	}
	if deps.Logger == nil {
		deps.Logger = slog.Default()
	}
	if deps.Now == nil {
		deps.Now = time.Now
	}
	cfg = cfg.withDefaults()
	if !slugRe.MatchString(cfg.Slug) {
		return nil, fmt.Errorf("executor: invalid slug %q", cfg.Slug)
	}
	return &Service{cfg: cfg, deps: deps, gate: make(chan struct{}, 1)}, nil
}

// Config returns the effective configuration.
func (s *Service) Config() Config { return s.cfg }

// DeployRequest is the decoded body of POST /v1/deploy.
type DeployRequest struct {
	ProjectSlug     string
	ArtifactImageID string
	ExecutionID     string
}

// RollbackRequest is the decoded body of POST /v1/rollback.
type RollbackRequest struct {
	ProjectSlug string
	ExecutionID string
}

// Smoke is the wire shape of a smoke observation (Python dict keys).
type Smoke struct {
	Status int    `json:"status"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

func (s *Service) smoke(ctx context.Context, container string) (Smoke, *Error) {
	ictx, cancel := context.WithTimeout(ctx, s.cfg.InspectTimeout)
	info, err := s.deps.Engine.ContainerInspect(ictx, container)
	cancel()
	if err != nil {
		return Smoke{}, engineError(err)
	}
	ep, ok := info.Networks[s.cfg.Network]
	if !ok || ep.IPAddress == "" {
		// Python: x['NetworkSettings']['Networks'][NETWORK] -> KeyError.
		return Smoke{}, runtimeErr(WireKeyError, fmt.Errorf("container %q has no address on network %q", container, s.cfg.Network))
	}
	pctx, cancel := context.WithTimeout(ctx, s.cfg.ProbeTimeout)
	res, err := s.deps.Prober.Smoke(pctx, ep.IPAddress)
	cancel()
	if err != nil {
		return Smoke{}, probeError(err)
	}
	return Smoke{Status: res.Status, SHA256: res.SHA256, Size: res.Size}, nil
}

func (s *Service) inspectImage(ctx context.Context, ref string) (engine.ImageInfo, *Error) {
	if !imageIDRe.MatchString(ref) {
		return engine.ImageInfo{}, invalidf(CodeInvalidImageID, fmt.Errorf("%q is not sha256:<64 hex>", ref))
	}
	ictx, cancel := context.WithTimeout(ctx, s.cfg.ImageInspectTimeout)
	info, err := s.deps.Engine.ImageInspect(ictx, ref)
	cancel()
	if err != nil {
		return engine.ImageInfo{}, engineError(err)
	}
	first := strings.SplitN(info.User, ":", 2)[0]
	if first == "" || first == "0" || first == "root" {
		return engine.ImageInfo{}, invalidf(CodeImageNotRootless, fmt.Errorf("image %s user=%q", info.ID, info.User))
	}
	return info, nil
}

// containerName reproduces 'cloudif-prod-canary-' + eid[-10:].
func containerName(executionID string) string {
	suffix := executionID
	if len(suffix) > 10 {
		suffix = suffix[len(suffix)-10:]
	}
	return "cloudif-prod-canary-" + suffix
}

func (s *Service) createContainer(ctx context.Context, image, name, executionID string) *Error {
	rctx, cancel := context.WithTimeout(ctx, s.cfg.RemoveTimeout)
	err := s.deps.Engine.ContainerRemove(rctx, name, true)
	cancel()
	if err != nil {
		// Python ignores the exit code of `docker rm -f`.
		s.log().Debug("pre-deploy container removal failed", "container", name, "error", logging.Redact(err.Error()), "trace_id", logging.TraceID(ctx))
	}

	spec := engine.ContainerSpec{
		Name:        name,
		Image:       image,
		User:        ContainerUser,
		ReadOnly:    true,
		Tmpfs:       map[string]string{ContainerTmpfsKey: ContainerTmpfsOpt},
		MemoryBytes: ContainerMemory,
		PidsLimit:   ContainerPIDs,
		CapDrop:     []string{"ALL"},
		SecurityOpt: []string{"no-new-privileges"},
		Labels: map[string]string{
			"org.cloudiff.kind":         "production-canary",
			"org.cloudiff.project":      s.cfg.Slug,
			"org.cloudiff.execution-id": executionID,
			"org.cloudiff.managed-by":   "cloudiff-production-canary-executor",
		},
	}
	cctx, cancel := context.WithTimeout(ctx, s.cfg.ContainerCreateTimeout)
	_, err = s.deps.Engine.ContainerCreate(cctx, spec)
	cancel()
	if err != nil {
		return engineError(err)
	}

	nctx, cancel := context.WithTimeout(ctx, s.cfg.NetworkTimeout)
	err = s.deps.Engine.NetworkConnect(nctx, s.cfg.Network, name, nil)
	cancel()
	if err != nil {
		return engineError(err)
	}

	sctx, cancel := context.WithTimeout(ctx, s.cfg.ContainerStartTimeout)
	err = s.deps.Engine.ContainerStart(sctx, name)
	cancel()
	if err != nil {
		return engineError(err)
	}

	if s.cfg.SettleDelay > 0 {
		t := time.NewTimer(s.cfg.SettleDelay)
		defer t.Stop()
		select {
		case <-ctx.Done():
			return engineError(ctx.Err())
		case <-t.C:
		}
	}
	return nil
}

func (s *Service) connect(ctx context.Context, container string, alias bool) *Error {
	var aliases []string
	if alias {
		aliases = []string{s.cfg.Alias}
	}
	nctx, cancel := context.WithTimeout(ctx, s.cfg.NetworkTimeout)
	defer cancel()
	if err := s.deps.Engine.NetworkConnect(nctx, s.cfg.Network, container, aliases); err != nil {
		return engineError(err)
	}
	return nil
}

func (s *Service) disconnect(ctx context.Context, container string) {
	nctx, cancel := context.WithTimeout(ctx, s.cfg.NetworkTimeout)
	defer cancel()
	if err := s.deps.Engine.NetworkDisconnect(nctx, s.cfg.Network, container); err != nil {
		// Python ignores this exit code (line 23). Losing the alias on the old
		// container is not fatal: the new one is connected next.
		s.log().Debug("network disconnect failed", "container", container, "error", logging.Redact(err.Error()), "trace_id", logging.TraceID(ctx))
	}
}

// acquire serialises mutations. It is the Go answer to the Python agent's
// unguarded ThreadingHTTPServer: two concurrent deploys could create two
// containers for the same intent. Excess callers wait up to LockWait and then
// get 503 + Retry-After instead of piling up.
func (s *Service) acquire(ctx context.Context) *Error {
	select {
	case s.gate <- struct{}{}:
		return nil
	default:
	}
	timer := time.NewTimer(s.cfg.LockWait)
	defer timer.Stop()
	select {
	case s.gate <- struct{}{}:
		return nil
	case <-ctx.Done():
		return busy()
	case <-timer.C:
		return busy()
	}
}

func (s *Service) release() { <-s.gate }

func (s *Service) log() *slog.Logger { return s.deps.Logger }

func (s *Service) nowUnix() int64 { return s.deps.Now().Unix() }

// storeError maps persistence failures to the Python class name a sqlite3
// failure would have surfaced.
func storeError(err error) *Error {
	return runtimeErr(WireOperationalError, err)
}

func engineError(err error) *Error {
	if err == nil {
		return nil
	}
	if isTimeout(err) {
		return runtimeErr(WireTimeoutExpired, err)
	}
	return runtimeErr(WireCalledProcessError, err)
}

func probeError(err error) *Error {
	var hs *probe.HTTPStatusError
	switch {
	case errAs(err, &hs):
		return runtimeErr(WireHTTPError, err)
	case isErr(err, probe.ErrUnexpectedStatus):
		return runtimeErr(WireRuntimeError, err)
	case isTimeout(err), isErr(err, probe.ErrTimeout):
		return runtimeErr(WireTimeoutExpired, err)
	default:
		return runtimeErr(WireURLError, err)
	}
}

func decodeStoredResult(raw string) (DeployResult, error) {
	var out DeployResult
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return DeployResult{}, err
	}
	if out.PublishedPorts == nil {
		// Keep the Python `[]` shape even for a hand-edited or legacy payload.
		out.PublishedPorts = []string{}
	}
	return out, nil
}
