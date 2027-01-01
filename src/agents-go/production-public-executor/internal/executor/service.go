package executor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os/exec"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/debianlima/cloudiff/agents/production-public-executor/internal/config"
	"github.com/debianlima/cloudiff/agents/production-public-executor/internal/docker"
	"github.com/debianlima/cloudiff/agents/production-public-executor/internal/probe"
	"github.com/debianlima/cloudiff/agents/production-public-executor/internal/state"
)

const (
	containerPrefix     = "cloudif-prod-public-"
	historyLimit        = 20
	containerUser       = "65532:65532"
	containerMemory     = "192m"
	containerPidsLimit  = 160
	containerTmpfs      = "/tmp:rw,noexec,nosuid,size=16m,mode=1777"
	containerCapDrop    = "ALL"
	containerNoNewPrivs = "no-new-privileges"
)

// Service owns the release state machine. All mutations are serialised: the
// Python ThreadingHTTPServer allowed two deploys to race, which could duplicate
// a release.
type Service struct {
	cfg    config.Config
	rt     docker.Runtime
	prober probe.Prober
	store  *state.Store
	logger *slog.Logger

	mu     sync.RWMutex
	ledger *state.Ledger

	// statusSnap is the last committed status document. It lets /v1/status
	// answer while a deploy holds the write lock instead of blocking for up to
	// the operation deadline. It is refreshed under the lock on every commit.
	statusSnap atomic.Pointer[StatusResponse]

	now   func() time.Time
	sleep func(context.Context, time.Duration) error

	readyMu       sync.RWMutex
	readyChecked  bool
	dockerErr     error
	reconcileErr  error
	persistErr    error
	aliasPresent  bool
	hasCurrent    bool
	lastReadyTime time.Time
}

// New wires the service. ledger must be loaded and validated beforehand.
func New(cfg config.Config, rt docker.Runtime, prober probe.Prober, store *state.Store, ledger *state.Ledger, logger *slog.Logger) *Service {
	if logger == nil {
		logger = slog.Default()
	}
	if ledger == nil {
		ledger = state.New()
	}
	svc := &Service{
		cfg:        cfg,
		rt:         rt,
		prober:     prober,
		store:      store,
		logger:     logger,
		ledger:     ledger,
		now:        time.Now,
		sleep:      sleepContext,
		hasCurrent: ledger.CurrentReleaseID != nil,
	}
	svc.statusSnap.Store(svc.statusLocked())
	return svc
}

func sleepContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func containerName(executionID string) string {
	suffix := executionID
	if len(suffix) > 12 {
		suffix = suffix[len(suffix)-12:]
	}
	return containerPrefix + suffix
}

// Deploy validates, proves the image is rootless, creates a hardened
// container, checks it internally, moves the production alias and verifies the
// public URL. The visible release is recorded only after every check passes.
func (s *Service) Deploy(ctx context.Context, req DeployRequest) (*DeployResponse, error) {
	if req.ProjectSlug != s.cfg.ProjectSlug {
		return nil, invalid("invalid_request")
	}
	if !deployIDRe.MatchString(req.ExecutionID) {
		return nil, invalid("invalid_execution_id")
	}
	if !imageIDRe.MatchString(req.ArtifactImageID) {
		return nil, invalid("invalid_image_id")
	}

	// The Python contract inspects the image before checking idempotency.
	image, err := s.rt.InspectImage(ctx, req.ArtifactImageID)
	if err != nil {
		return nil, s.dockerError("inspect_image", err)
	}
	if !rootless(image.User) {
		return nil, invalid("image_not_rootless")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	eid := req.ExecutionID
	if rel := s.ledger.ReleaseByExecutionID(eid); rel != nil {
		return replayDeploy(s.cfg.ProjectSlug, rel)
	}

	// A stale pending attempt from a crash is replaced: the container name is
	// deterministic, so CreateContainer removes it first.
	if s.ledger.PendingByExecutionID(eid) != nil {
		s.ledger.RemovePending(eid)
	}

	prev := s.ledger.CurrentRelease()
	var prevID *int64
	if prev != nil {
		id := prev.ID
		prevID = &id
	}
	name := containerName(eid)
	now := s.now().Unix()
	pending := state.Pending{
		ExecutionID:       eid,
		ContainerName:     name,
		ImageID:           image.ID,
		CreatedAt:         now,
		PreviousReleaseID: prevID,
	}
	if err := s.ledger.AddPending(pending); err != nil {
		return nil, executionError("RuntimeError", "pending_conflict", err)
	}
	if err := s.saveLocked(); err != nil {
		s.ledger.RemovePending(eid)
		return nil, s.stateError("record_pending", err)
	}

	fail := func(cause error) (*DeployResponse, error) {
		s.ledger.RemovePending(eid)
		if err := s.saveLocked(); err != nil {
			s.logger.Error("failed to persist failed deploy attempt", "execution_id", eid, "error", err)
		}
		s.setCurrentPresence(s.ledger.CurrentReleaseID != nil)
		return nil, cause
	}

	// Python ignores rm -f errors on purpose: a previous attempt may have left
	// the deterministic name behind.
	if err := s.rt.RemoveContainer(ctx, name); err != nil {
		s.logger.Debug("pre-create remove ignored", "container", name, "error", err)
	}
	if err := s.rt.CreateContainer(ctx, s.createSpec(pending)); err != nil {
		return fail(s.dockerError("create_container", err))
	}
	if err := s.rt.ConnectNetwork(ctx, s.cfg.Network, name, nil); err != nil {
		s.cleanupContainer(ctx, name)
		return fail(s.dockerError("connect_candidate", err))
	}
	if err := s.rt.StartContainer(ctx, name); err != nil {
		s.cleanupContainer(ctx, name)
		return fail(s.dockerError("start_candidate", err))
	}
	if err := s.sleep(ctx, s.cfg.ReadinessDelay); err != nil {
		s.cleanupContainer(ctx, name)
		return fail(s.contextError("readiness_delay", err))
	}

	internal, err := s.smokeInternal(ctx, name)
	if err != nil {
		s.cleanupContainer(ctx, name)
		return fail(err)
	}

	// Drain the alias from the previous release before attaching the candidate.
	// The Python executor only touches prev when it is still attached.
	if prev != nil {
		pc, err := s.rt.InspectContainer(ctx, prev.ContainerName)
		if err != nil {
			s.cleanupContainer(ctx, name)
			return fail(s.dockerError("inspect_previous", err))
		}
		if ep, ok := pc.Endpoints[s.cfg.Network]; ok && ep.Connected {
			if err := s.rt.DisconnectNetwork(ctx, s.cfg.Network, prev.ContainerName); err != nil {
				s.logger.Warn("disconnect previous ignored", "container", prev.ContainerName, "error", err)
			}
			if err := s.rt.ConnectNetwork(ctx, s.cfg.Network, prev.ContainerName, nil); err != nil {
				// Do not leave production detached: best effort to put the
				// alias back before failing the deploy.
				if restore := s.rt.ConnectNetwork(ctx, s.cfg.Network, prev.ContainerName, []string{s.cfg.Alias}); restore == nil {
					s.setAliasPresent(true)
				}
				s.cleanupContainer(ctx, name)
				return fail(s.dockerError("detach_previous_alias", err))
			}
		}
	}

	if err := s.rt.DisconnectNetwork(ctx, s.cfg.Network, name); err != nil {
		s.logger.Debug("disconnect candidate ignored", "container", name, "error", err)
	}
	if err := s.rt.ConnectNetwork(ctx, s.cfg.Network, name, []string{s.cfg.Alias}); err != nil {
		if s.revertAlias(ctx, prev, name) {
			s.cleanupContainer(ctx, name)
		}
		return fail(s.dockerError("attach_candidate_alias", err))
	}
	if err := s.sleep(ctx, s.cfg.SwitchDelay); err != nil {
		s.revertAlias(ctx, prev, name)
		s.cleanupContainer(ctx, name)
		return fail(s.contextError("switch_delay", err))
	}

	external, err := s.smokeExternal(ctx)
	if err != nil {
		if s.revertAlias(ctx, prev, name) {
			s.cleanupContainer(ctx, name)
		}
		return fail(err)
	}
	if external.Status != 200 || external.SHA256 != internal.SHA256 {
		reverted := s.revertAlias(ctx, prev, name)
		if reverted {
			s.cleanupContainer(ctx, name)
		}
		return fail(executionError("RuntimeError", "external_health_mismatch", nil))
	}

	result := DeployCore{
		OK:                true,
		Status:            "active",
		ProjectSlug:       s.cfg.ProjectSlug,
		ArtifactImageID:   image.ID,
		ContainerName:     name,
		PreviousReleaseID: prevID,
		InternalHealth:    internal,
		ExternalHealth:    external,
		BodySHA256:        external.SHA256,
		AtomicSwitch:      true,
		PublicTraffic:     true,
		RollbackReady:     prev != nil,
		SecretsExposed:    false,
	}
	resultJSON, err := json.Marshal(result)
	if err != nil {
		// Cannot happen for this struct, but never leave a switched alias
		// without a diagnostic.
		s.logger.Error("encode result", "error", err)
		return nil, executionError("RuntimeError", "result_encode_failed", err)
	}

	release := state.Release{
		ID:                s.ledger.ReserveReleaseID(),
		ExecutionID:       eid,
		ImageID:           image.ID,
		ContainerName:     name,
		Status:            "active",
		CreatedAt:         s.now().Unix(),
		PreviousReleaseID: prevID,
		BodySHA256:        external.SHA256,
		ResultJSON:        string(resultJSON),
	}
	if err := s.ledger.AddRelease(release); err != nil {
		return nil, executionError("RuntimeError", "release_record_failed", err)
	}
	if prev != nil {
		if stored := s.ledger.ReleaseByID(prev.ID); stored != nil {
			stored.Status = "standby"
		}
	}
	id := release.ID
	s.ledger.CurrentReleaseID = &id
	s.ledger.RemovePending(eid)
	if err := s.saveLocked(); err != nil {
		// The alias is already on the new release. Mirror the Python failure
		// mode: report the persistence error instead of pretending success.
		return nil, s.stateError("record_release", err)
	}
	s.setAliasPresent(true)
	s.setCurrentPresence(true)
	s.logger.Info("release activated",
		"execution_id", eid,
		"release_id", id,
		"container", name,
		"image_id", image.ID,
		"body_sha256", external.SHA256,
	)
	return &DeployResponse{DeployCore: result, ReleaseID: &id, Idempotent: false}, nil
}

func (s *Service) createSpec(p state.Pending) docker.CreateSpec {
	labels := map[string]string{
		docker.LabelProject:     s.cfg.ProjectSlug,
		docker.LabelStage:       docker.StageProductionPublic,
		docker.LabelRole:        docker.RoleProductionPublic,
		docker.LabelExecutionID: p.ExecutionID,
		docker.LabelImageID:     p.ImageID,
		docker.LabelCreatedAt:   strconv.FormatInt(p.CreatedAt, 10),
		docker.LabelManagedBy:   docker.ManagedBy,
	}
	if p.PreviousReleaseID != nil {
		labels[docker.LabelPreviousReleaseID] = strconv.FormatInt(*p.PreviousReleaseID, 10)
	}
	return docker.CreateSpec{
		Name:         p.ContainerName,
		Image:        p.ImageID,
		User:         containerUser,
		ReadOnly:     true,
		Tmpfs:        []string{containerTmpfs},
		Memory:       containerMemory,
		PidsLimit:    containerPidsLimit,
		CapDrop:      []string{containerCapDrop},
		SecurityOpts: []string{containerNoNewPrivs},
		Labels:       labels,
	}
}

func (s *Service) cleanupContainer(ctx context.Context, name string) {
	if err := s.rt.RemoveContainer(ctx, name); err != nil {
		s.logger.Warn("failed to remove failed candidate", "container", name, "error", err)
	}
}

// revertAlias restores the previous routing. It returns true when the expected
// alias placement was confirmed by successful connect calls. Python did not
// revert when the initial alias connect failed; the Go implementation does,
// because a detached alias is an outage.
func (s *Service) revertAlias(ctx context.Context, prev *state.Release, candidate string) bool {
	ok := true
	if err := s.rt.DisconnectNetwork(ctx, s.cfg.Network, candidate); err != nil {
		s.logger.Debug("revert: disconnect candidate ignored", "container", candidate, "error", err)
	}
	if err := s.rt.ConnectNetwork(ctx, s.cfg.Network, candidate, nil); err != nil {
		s.logger.Error("revert: reconnect candidate failed", "container", candidate, "error", err)
		ok = false
	}
	if prev != nil {
		if err := s.rt.DisconnectNetwork(ctx, s.cfg.Network, prev.ContainerName); err != nil {
			s.logger.Debug("revert: disconnect previous ignored", "container", prev.ContainerName, "error", err)
		}
		if err := s.rt.ConnectNetwork(ctx, s.cfg.Network, prev.ContainerName, []string{s.cfg.Alias}); err != nil {
			s.logger.Error("revert: restore previous alias failed", "container", prev.ContainerName, "error", err)
			ok = false
		}
	}
	s.setAliasPresent(ok && prev != nil)
	return ok
}

// Rollback moves the alias back to the previous release after an internal
// smoke. It preserves the Python behaviour of not reverting when the external
// digest differs.
func (s *Service) Rollback(ctx context.Context, req RollbackRequest) (*RollbackResponse, error) {
	if req.ProjectSlug != s.cfg.ProjectSlug {
		return nil, invalid("invalid_request")
	}
	if !rollbackIDRe.MatchString(req.ExecutionID) {
		return nil, invalid("invalid_execution_id")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	cur := s.ledger.CurrentRelease()
	if cur == nil || cur.PreviousReleaseID == nil {
		return nil, invalid("previous_missing")
	}
	old := s.ledger.ReleaseByID(*cur.PreviousReleaseID)
	if old == nil {
		// The legacy SQLite join would fail with a TypeError (502); a missing
		// previous row is better reported as the documented validation code.
		return nil, invalid("previous_missing")
	}

	oc, err := s.rt.InspectContainer(ctx, old.ContainerName)
	if err != nil {
		return nil, s.dockerError("inspect_previous", err)
	}
	if ep, ok := oc.Endpoints[s.cfg.Network]; !ok || !ep.Connected {
		if err := s.rt.ConnectNetwork(ctx, s.cfg.Network, old.ContainerName, nil); err != nil {
			return nil, s.dockerError("connect_previous", err)
		}
	}
	before, err := s.smokeInternal(ctx, old.ContainerName)
	if err != nil {
		return nil, err
	}

	if err := s.rt.DisconnectNetwork(ctx, s.cfg.Network, cur.ContainerName); err != nil {
		s.logger.Debug("rollback: disconnect current ignored", "container", cur.ContainerName, "error", err)
	}
	if err := s.rt.ConnectNetwork(ctx, s.cfg.Network, cur.ContainerName, nil); err != nil {
		// The current release was just detached; put the alias back if the
		// no-alias reconnect failed.
		_ = s.rt.ConnectNetwork(ctx, s.cfg.Network, cur.ContainerName, []string{s.cfg.Alias})
		return nil, s.dockerError("detach_current_alias", err)
	}
	if err := s.rt.DisconnectNetwork(ctx, s.cfg.Network, old.ContainerName); err != nil {
		s.logger.Debug("rollback: disconnect previous ignored", "container", old.ContainerName, "error", err)
	}
	if err := s.rt.ConnectNetwork(ctx, s.cfg.Network, old.ContainerName, []string{s.cfg.Alias}); err != nil {
		// Alias is currently nowhere; restore the status quo on the current
		// release before reporting the failure.
		_ = s.rt.ConnectNetwork(ctx, s.cfg.Network, cur.ContainerName, []string{s.cfg.Alias})
		return nil, s.dockerError("restore_previous_alias", err)
	}
	if err := s.sleep(ctx, s.cfg.SwitchDelay); err != nil {
		return nil, s.contextError("rollback_switch_delay", err)
	}
	after, err := s.smokeExternal(ctx)
	if err != nil {
		return nil, err
	}
	if after.SHA256 != before.SHA256 {
		// Preserve the Python contract: the alias stays on the previous release
		// and the ledger is not updated, so the operator can retry.
		return nil, executionError("RuntimeError", "rollback_health_mismatch", nil)
	}

	cur.Status = "rolled_back"
	old.Status = "active"
	id := old.ID
	s.ledger.CurrentReleaseID = &id
	if err := s.saveLocked(); err != nil {
		return nil, s.stateError("record_rollback", err)
	}
	s.setAliasPresent(true)
	s.setCurrentPresence(true)
	s.logger.Info("release rolled back",
		"execution_id", req.ExecutionID,
		"from_release_id", cur.ID,
		"to_release_id", old.ID,
		"external_sha256", after.SHA256,
	)
	return &RollbackResponse{
		OK:              true,
		Status:          "rolled_back",
		FromReleaseID:   cur.ID,
		ToReleaseID:     old.ID,
		ArtifactImageID: old.ImageID,
		ExternalHealth:  *after,
		AtomicSwitch:    true,
		PublicTraffic:   true,
		SecretsExposed:  false,
	}, nil
}

// Status reports the current release and the last 20 visible releases. When a
// mutation holds the write lock it serves the last committed snapshot instead
// of blocking, so a deploy cannot stall status reads for up to the operation
// deadline (Python's ThreadingHTTPServer also read the pre-commit ledger).
func (s *Service) Status(context.Context) (*StatusResponse, error) {
	if s.mu.TryRLock() {
		resp := s.statusLocked()
		s.statusSnap.Store(resp)
		s.mu.RUnlock()
		return resp, nil
	}
	if snap := s.statusSnap.Load(); snap != nil {
		return snap, nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	resp := s.statusLocked()
	s.statusSnap.Store(resp)
	return resp, nil
}

// statusLocked renders the ledger. The caller holds s.mu (read or write).
func (s *Service) statusLocked() *StatusResponse {
	var current *ReleaseView
	if rel := s.ledger.CurrentRelease(); rel != nil {
		view := toView(rel)
		current = &view
	}
	history := s.ledger.History(historyLimit)
	views := make([]HistoryView, 0, len(history))
	for i := range history {
		views = append(views, toHistoryView(&history[i]))
	}
	return &StatusResponse{
		OK:             true,
		ProjectSlug:    s.cfg.ProjectSlug,
		Current:        current,
		History:        views,
		PublicURL:      s.cfg.PublicURL,
		PublicTraffic:  current != nil,
		SecretsExposed: false,
	}
}

func toView(r *state.Release) ReleaseView {
	return ReleaseView{
		ID:                r.ID,
		ExecutionID:       r.ExecutionID,
		ImageID:           r.ImageID,
		ContainerName:     r.ContainerName,
		Status:            r.Status,
		CreatedAt:         r.CreatedAt,
		PreviousReleaseID: r.PreviousReleaseID,
		BodySHA256:        r.BodySHA256,
		ResultJSON:        r.ResultJSON,
	}
}

func toHistoryView(r *state.Release) HistoryView {
	return HistoryView{
		ID:                r.ID,
		ExecutionID:       r.ExecutionID,
		ImageID:           r.ImageID,
		ContainerName:     r.ContainerName,
		Status:            r.Status,
		CreatedAt:         r.CreatedAt,
		PreviousReleaseID: r.PreviousReleaseID,
		BodySHA256:        r.BodySHA256,
	}
}

func replayDeploy(slug string, rel *state.Release) (*DeployResponse, error) {
	var core DeployCore
	if rel.ResultJSON != "" {
		if err := json.Unmarshal([]byte(rel.ResultJSON), &core); err != nil {
			return nil, executionError("RuntimeError", "result_json_corrupt", err)
		}
	} else {
		// Crash-recovered release: routing is known, the health evidence that
		// was never persisted is reported as null.
		core = DeployCore{
			OK:                true,
			Status:            rel.Status,
			ProjectSlug:       slug,
			ArtifactImageID:   rel.ImageID,
			ContainerName:     rel.ContainerName,
			PreviousReleaseID: rel.PreviousReleaseID,
			BodySHA256:        rel.BodySHA256,
			AtomicSwitch:      true,
			PublicTraffic:     rel.Status == "active",
			RollbackReady:     rel.PreviousReleaseID != nil,
			SecretsExposed:    false,
		}
	}
	return &DeployResponse{DeployCore: core, Idempotent: true}, nil
}

func (s *Service) smokeInternal(ctx context.Context, name string) (*HealthSample, error) {
	c, err := s.rt.InspectContainer(ctx, name)
	if err != nil {
		return nil, s.dockerError("inspect_candidate", err)
	}
	ep, ok := c.Endpoints[s.cfg.Network]
	if !ok || !ep.Connected {
		return nil, executionError("RuntimeError", "candidate_not_connected", nil)
	}
	rawURL := fmt.Sprintf("http://%s:%d/", ep.IPAddress, s.cfg.InternalPort)
	sample, err := s.prober.Get(ctx, rawURL, s.cfg.InternalProbeTimeout)
	if err != nil {
		return nil, s.probeError("internal_smoke", err)
	}
	return &HealthSample{Status: sample.Status, SHA256: sample.SHA256, Size: sample.Size}, nil
}

func (s *Service) smokeExternal(ctx context.Context) (*HealthSample, error) {
	sample, err := s.prober.Get(ctx, s.cfg.ExternalHealthURL, s.cfg.ExternalProbeTimeout)
	if err != nil {
		return nil, s.probeError("external_smoke", err)
	}
	return &HealthSample{Status: sample.Status, SHA256: sample.SHA256, Size: sample.Size}, nil
}

func (s *Service) dockerError(op string, err error) error {
	s.logger.Error("docker operation failed", "op", op, "error", err)
	if errors.Is(err, context.DeadlineExceeded) {
		return executionError("TimeoutError", op, err)
	}
	if errors.Is(err, exec.ErrNotFound) {
		return executionError("FileNotFoundError", op, err)
	}
	if errors.Is(err, fs.ErrPermission) {
		return executionError("PermissionError", op, err)
	}
	var ce *docker.CommandError
	if errors.As(err, &ce) {
		return executionError("CalledProcessError", op, err)
	}
	return executionError("RuntimeError", op, err)
}

func (s *Service) probeError(op string, err error) error {
	s.logger.Error("probe failed", "op", op, "error", err)
	var se *probe.StatusError
	if errors.As(err, &se) {
		return executionError("HTTPError", op, err)
	}
	var te *probe.TransportError
	if errors.As(err, &te) {
		return executionError("URLError", op, err)
	}
	var bl *probe.BodyTooLargeError
	if errors.As(err, &bl) {
		return executionError("RuntimeError", "body_too_large", err)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return executionError("TimeoutError", op, err)
	}
	return executionError("RuntimeError", op, err)
}

func (s *Service) contextError(op string, err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return executionError("TimeoutError", op, err)
	}
	return executionError("RuntimeError", op, err)
}

func (s *Service) stateError(op string, err error) error {
	s.setPersistErr(err)
	s.logger.Error("state persistence failed", "op", op, "error", err)
	// sqlite3.OperationalError is the class the Python executor would expose
	// for a local state write failure.
	return executionError("OperationalError", op, err)
}

func (s *Service) saveLocked() error {
	if err := s.store.Save(s.ledger); err != nil {
		s.setPersistErr(err)
		return err
	}
	s.setPersistErr(nil)
	s.statusSnap.Store(s.statusLocked())
	return nil
}
