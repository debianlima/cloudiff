// Package homologation implements the frozen production-homologation
// contract: deploy a disposable candidate behind one network alias, smoke it,
// switch atomically, and roll back to the previous release.
package homologation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"cloudiff.dev/agents/production-homologation-executor/internal/domain"
	"cloudiff.dev/agents/production-homologation-executor/internal/runtime"
	"cloudiff.dev/agents/production-homologation-executor/internal/state"
)

// Metrics is the subset of the metrics registry the service uses. A nil
// implementation is allowed.
type Metrics interface {
	ObserveJob(job, result string, d time.Duration)
	SetReleases(n int)
}

// Options configures the service.
type Options struct {
	ProjectSlug       string
	Network           string
	Alias             string
	DeployTimeout     time.Duration
	RollbackTimeout   time.Duration
	SettleAfterStart  time.Duration
	SettleAfterSwitch time.Duration
	Now               func() time.Time
	Sleep             func(context.Context, time.Duration) error
	Metrics           Metrics
	Logger            *slog.Logger
}

func (o Options) withDefaults() Options {
	if o.ProjectSlug == "" {
		o.ProjectSlug = domain.DefaultProjectSlug
	}
	if o.Network == "" {
		o.Network = domain.DefaultNetwork
	}
	if o.Alias == "" {
		o.Alias = domain.DefaultAlias
	}
	if o.DeployTimeout <= 0 {
		o.DeployTimeout = 3 * time.Minute
	}
	if o.RollbackTimeout <= 0 {
		o.RollbackTimeout = 2 * time.Minute
	}
	if o.SettleAfterStart <= 0 {
		o.SettleAfterStart = 2 * time.Second
	}
	if o.SettleAfterSwitch <= 0 {
		o.SettleAfterSwitch = time.Second
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Sleep == nil {
		o.Sleep = sleepCtx
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	return o
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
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

// Service is the contract implementation. Deploy and rollback are serialized:
// the executor is single-tenant and mutating the shared alias concurrently
// would be unsafe.
type Service struct {
	opts  Options
	store state.Store
	rt    runtime.Runtime

	mu sync.Mutex
}

// New wires the service. Both ports are required.
func New(store state.Store, rt runtime.Runtime, opts Options) (*Service, error) {
	if store == nil {
		return nil, errors.New("homologation: nil store")
	}
	if rt == nil {
		return nil, errors.New("homologation: nil runtime")
	}
	return &Service{opts: opts.withDefaults(), store: store, rt: rt}, nil
}

// Deploy implements POST /v1/deploy.
func (s *Service) Deploy(ctx context.Context, req domain.DeployRequest) (domain.DeployOutcome, error) {
	started := time.Now()
	outcome := ""
	defer func() { s.observe("deploy", outcome, started) }()

	s.mu.Lock()
	defer s.mu.Unlock()

	if req.ProjectSlug != s.opts.ProjectSlug {
		outcome = "validation_error"
		return domain.DeployOutcome{}, domain.Invalid(domain.CodeProjectNotAllowed)
	}
	if !domain.ExecutionIDPattern.MatchString(req.ExecutionID) {
		outcome = "validation_error"
		return domain.DeployOutcome{}, domain.Invalid(domain.CodeInvalidExecutionID)
	}
	if !domain.ImageIDPattern.MatchString(req.ArtifactImageID) {
		outcome = "validation_error"
		return domain.DeployOutcome{}, domain.Invalid(domain.CodeInvalidImageID)
	}
	ctx, cancel := context.WithTimeout(ctx, s.opts.DeployTimeout)
	defer cancel()

	// The Python executor proves the image before consulting the release log,
	// so a replay of an existing execution_id still validates the image.
	proof, err := s.rt.ProveImage(ctx, req.ArtifactImageID)
	if err != nil {
		outcome = resultForError(err)
		return domain.DeployOutcome{}, err
	}

	current, err := s.store.Load(ctx)
	if err != nil {
		outcome = "failed"
		return domain.DeployOutcome{}, domain.Operational(domain.CodeOperationFailed, "state_load", err)
	}
	if existing := current.ByExecutionID(req.ExecutionID); existing != nil {
		outcome = "replay"
		return domain.DeployOutcome{Replay: replayResponse(*existing)}, nil
	}

	previous := current.Current()
	name := domain.ContainerName(req.ExecutionID)

	// Best effort, mirrors `docker rm -f ... || true`.
	if err := s.rt.Remove(ctx, name); err != nil {
		s.opts.Logger.Warn("candidate remove failed; continuing", "container", name, "error", err)
	}
	if err := s.rt.Create(ctx, s.candidateSpec(proof.ID, name)); err != nil {
		outcome = "failed"
		return domain.DeployOutcome{}, domain.Operational(domain.CodeOperationFailed, "docker_create", err)
	}
	if err := s.rt.Connect(ctx, s.opts.Network, name, ""); err != nil {
		outcome = "failed"
		return domain.DeployOutcome{}, domain.Operational(domain.CodeOperationFailed, "docker_network_connect", err)
	}
	if err := s.rt.Start(ctx, name); err != nil {
		outcome = "failed"
		return domain.DeployOutcome{}, domain.Operational(domain.CodeOperationFailed, "docker_start", err)
	}
	if err := s.opts.Sleep(ctx, s.opts.SettleAfterStart); err != nil {
		outcome = "failed"
		return domain.DeployOutcome{}, domain.Operational(domain.CodeOperationFailed, "settle_after_start", err)
	}
	running, err := s.rt.Running(ctx, name)
	if err != nil {
		outcome = "failed"
		return domain.DeployOutcome{}, domain.Operational(domain.CodeOperationFailed, "docker_inspect_running", err)
	}
	if !running {
		outcome = "failed"
		return domain.DeployOutcome{}, domain.Operational(domain.CodeCandidateNotRunning, "docker_start", errors.New("candidate is not running"))
	}

	pre, err := s.rt.Smoke(ctx, name)
	if err != nil {
		outcome = resultForError(err)
		return domain.DeployOutcome{}, err
	}

	// Detach the previous release from the publication network and re-attach
	// it without the alias, so the alias is free for the candidate.
	if previous != nil {
		prevRunning, runErr := s.rt.Running(ctx, previous.ContainerName)
		if runErr != nil {
			s.opts.Logger.Warn("previous release state unknown; leaving it attached", "container", previous.ContainerName, "error", runErr)
		}
		if runErr == nil && prevRunning {
			if err := s.rt.Disconnect(ctx, s.opts.Network, previous.ContainerName); err != nil {
				outcome = "failed"
				return domain.DeployOutcome{}, domain.Operational(domain.CodeOperationFailed, "docker_disconnect_previous", err)
			}
			if err := s.attachPlain(ctx, previous.ContainerName); err != nil {
				outcome = "failed"
				return domain.DeployOutcome{}, domain.Operational(domain.CodeOperationFailed, "docker_attach_previous", err)
			}
		}
	}

	// Re-create the candidate attachment with the publication alias.
	if err := s.rt.Disconnect(ctx, s.opts.Network, name); err != nil {
		outcome = "failed"
		return domain.DeployOutcome{}, domain.Operational(domain.CodeOperationFailed, "docker_disconnect_candidate", err)
	}
	if err := s.rt.Connect(ctx, s.opts.Network, name, s.opts.Alias); err != nil {
		outcome = "failed"
		return domain.DeployOutcome{}, domain.Operational(domain.CodeOperationFailed, "docker_network_alias", err)
	}
	if err := s.opts.Sleep(ctx, s.opts.SettleAfterSwitch); err != nil {
		outcome = "failed"
		return domain.DeployOutcome{}, domain.Operational(domain.CodeOperationFailed, "settle_after_switch", err)
	}

	post, err := s.rt.Smoke(ctx, name)
	if err != nil {
		outcome = resultForError(err)
		return domain.DeployOutcome{}, err
	}

	previousID := releaseID(previous)
	result := domain.DeployResult{
		OK:                true,
		Status:            domain.StatusActive,
		ProjectSlug:       s.opts.ProjectSlug,
		ArtifactImageID:   proof.ID,
		ContainerName:     name,
		PreviousReleaseID: previousID,
		PreSwitchSmoke:    pre,
		PostSwitchSmoke:   post,
		Runtime: domain.RuntimePolicy{
			User:           domain.ContainerUser,
			ReadOnly:       true,
			CapDrop:        []string{"ALL"},
			PublishedPorts: []int{},
			NetworkAlias:   s.opts.Alias,
		},
		AtomicSwitch:   true,
		RollbackReady:  previous != nil,
		SecretsExposed: false,
	}
	raw, err := json.Marshal(result)
	if err != nil {
		outcome = "failed"
		return domain.DeployOutcome{}, domain.Operational(domain.CodeOperationFailed, "encode_result", err)
	}

	now := s.opts.Now().Unix()
	stored := current.Add(domain.Release{
		ExecutionID:       req.ExecutionID,
		ProjectSlug:       s.opts.ProjectSlug,
		ImageID:           proof.ID,
		ContainerName:     name,
		Status:            domain.StatusActive,
		CreatedAt:         now,
		ActivatedAt:       now,
		RemovedAt:         0,
		PreviousReleaseID: previousID,
		HealthSHA256:      post.SHA256,
		Result:            raw,
	})
	if previous != nil {
		current.SetStatus(previous.ID, domain.StatusStandby)
	}
	current.SetCurrent(stored.ID)
	if err := s.store.Save(ctx, current); err != nil {
		outcome = "failed"
		return domain.DeployOutcome{}, domain.Operational(domain.CodeOperationFailed, "state_save", err)
	}
	s.setReleases(len(current.Releases))

	outcome = "succeeded"
	return domain.DeployOutcome{Created: &domain.DeployResponse{
		DeployResult: result,
		ReleaseID:    stored.ID,
		Idempotent:   false,
	}}, nil
}

// Rollback implements POST /v1/rollback.
func (s *Service) Rollback(ctx context.Context, req domain.RollbackRequest) (domain.RollbackResponse, error) {
	started := time.Now()
	outcome := ""
	defer func() { s.observe("rollback", outcome, started) }()

	s.mu.Lock()
	defer s.mu.Unlock()

	if req.ProjectSlug != s.opts.ProjectSlug {
		outcome = "validation_error"
		return domain.RollbackResponse{}, domain.Invalid(domain.CodeProjectNotAllowed)
	}
	if !domain.RollbackIDPattern.MatchString(req.ExecutionID) {
		outcome = "validation_error"
		return domain.RollbackResponse{}, domain.Invalid(domain.CodeInvalidExecutionID)
	}
	ctx, cancel := context.WithTimeout(ctx, s.opts.RollbackTimeout)
	defer cancel()

	current, err := s.store.Load(ctx)
	if err != nil {
		outcome = "failed"
		return domain.RollbackResponse{}, domain.Operational(domain.CodeOperationFailed, "state_load", err)
	}
	cur := current.Current()
	if cur == nil {
		outcome = "validation_error"
		return domain.RollbackResponse{}, domain.Invalid(domain.CodeCurrentReleaseMissing)
	}
	if cur.PreviousReleaseID == nil {
		outcome = "validation_error"
		return domain.RollbackResponse{}, domain.Invalid(domain.CodePreviousReleaseMissing)
	}
	previous := current.ByID(*cur.PreviousReleaseID)
	if previous == nil {
		outcome = "validation_error"
		return domain.RollbackResponse{}, domain.Invalid(domain.CodePreviousReleaseMissing)
	}

	running, err := s.rt.Running(ctx, previous.ContainerName)
	if err != nil {
		outcome = "failed"
		return domain.RollbackResponse{}, domain.Operational(domain.CodeOperationFailed, "docker_inspect_running", err)
	}
	if !running {
		outcome = "failed"
		return domain.RollbackResponse{}, domain.Operational(domain.CodePreviousContainerNotRunning, "docker_inspect_running", errors.New("previous container is not running"))
	}

	if err := s.attachPlain(ctx, previous.ContainerName); err != nil {
		outcome = "failed"
		return domain.RollbackResponse{}, domain.Operational(domain.CodeOperationFailed, "docker_attach_previous", err)
	}
	before, err := s.rt.Smoke(ctx, previous.ContainerName)
	if err != nil {
		outcome = resultForError(err)
		return domain.RollbackResponse{}, err
	}

	if err := s.rt.Disconnect(ctx, s.opts.Network, cur.ContainerName); err != nil {
		outcome = "failed"
		return domain.RollbackResponse{}, domain.Operational(domain.CodeOperationFailed, "docker_disconnect_current", err)
	}
	if err := s.attachPlain(ctx, cur.ContainerName); err != nil {
		outcome = "failed"
		return domain.RollbackResponse{}, domain.Operational(domain.CodeOperationFailed, "docker_attach_current", err)
	}
	if err := s.rt.Disconnect(ctx, s.opts.Network, previous.ContainerName); err != nil {
		outcome = "failed"
		return domain.RollbackResponse{}, domain.Operational(domain.CodeOperationFailed, "docker_disconnect_previous", err)
	}
	if err := s.rt.Connect(ctx, s.opts.Network, previous.ContainerName, s.opts.Alias); err != nil {
		outcome = "failed"
		return domain.RollbackResponse{}, domain.Operational(domain.CodeOperationFailed, "docker_network_alias", err)
	}
	if err := s.opts.Sleep(ctx, s.opts.SettleAfterSwitch); err != nil {
		outcome = "failed"
		return domain.RollbackResponse{}, domain.Operational(domain.CodeOperationFailed, "settle_after_switch", err)
	}
	after, err := s.rt.Smoke(ctx, previous.ContainerName)
	if err != nil {
		outcome = resultForError(err)
		return domain.RollbackResponse{}, err
	}

	now := s.opts.Now().Unix()
	current.SetStatus(cur.ID, domain.StatusRolledBack)
	current.SetRemovedAt(cur.ID, now)
	current.SetStatus(previous.ID, domain.StatusActive)
	current.SetActivatedAt(previous.ID, now)
	current.SetCurrent(previous.ID)
	if err := s.store.Save(ctx, current); err != nil {
		outcome = "failed"
		return domain.RollbackResponse{}, domain.Operational(domain.CodeOperationFailed, "state_save", err)
	}
	s.setReleases(len(current.Releases))

	outcome = "succeeded"
	return domain.RollbackResponse{
		OK:              true,
		Status:          domain.StatusRolledBack,
		ProjectSlug:     s.opts.ProjectSlug,
		FromReleaseID:   cur.ID,
		ToReleaseID:     previous.ID,
		ArtifactImageID: previous.ImageID,
		PreSwitchSmoke:  before,
		PostSwitchSmoke: after,
		AtomicSwitch:    true,
		SecretsExposed:  false,
	}, nil
}

// Status implements GET /v1/status.
func (s *Service) Status(ctx context.Context) (domain.StatusResponse, error) {
	current, err := s.store.Load(ctx)
	if err != nil {
		return domain.StatusResponse{}, domain.Operational(domain.CodeOperationFailed, "state_load", err)
	}
	s.setReleases(len(current.Releases))

	resp := domain.StatusResponse{
		OK:             true,
		ProjectSlug:    s.opts.ProjectSlug,
		History:        make([]domain.HistoryEntry, 0, 10),
		PublicPath:     domain.PublicPathBase + s.opts.ProjectSlug + "/",
		SecretsExposed: false,
	}
	if cur := current.Current(); cur != nil {
		resp.Current = &domain.CurrentRelease{
			ID:                cur.ID,
			ExecutionID:       cur.ExecutionID,
			ProjectSlug:       cur.ProjectSlug,
			ImageID:           cur.ImageID,
			ContainerName:     cur.ContainerName,
			Status:            cur.Status,
			CreatedAt:         cur.CreatedAt,
			ActivatedAt:       cur.ActivatedAt,
			RemovedAt:         cur.RemovedAt,
			PreviousReleaseID: cur.PreviousReleaseID,
			HealthSHA256:      cur.HealthSHA256,
			ResultJSON:        string(cur.Result),
		}
	}
	for _, rel := range current.History(10) {
		resp.History = append(resp.History, domain.HistoryEntry{
			ID:                rel.ID,
			ExecutionID:       rel.ExecutionID,
			ImageID:           rel.ImageID,
			ContainerName:     rel.ContainerName,
			Status:            rel.Status,
			CreatedAt:         rel.CreatedAt,
			ActivatedAt:       rel.ActivatedAt,
			PreviousReleaseID: rel.PreviousReleaseID,
			HealthSHA256:      rel.HealthSHA256,
		})
	}
	return resp, nil
}

// Ready reports whether the state document is readable and Docker answers.
func (s *Service) Ready(ctx context.Context) error {
	if _, err := s.store.Load(ctx); err != nil {
		return fmt.Errorf("state: %w", err)
	}
	if err := s.rt.Ping(ctx); err != nil {
		return fmt.Errorf("docker: %w", err)
	}
	return nil
}

func (s *Service) candidateSpec(imageID, name string) runtime.ContainerSpec {
	return runtime.ContainerSpec{
		Name:    name,
		ImageID: imageID,
		User:    domain.ContainerUser,
		Tmpfs:   "/tmp:rw,noexec,nosuid,size=16m,mode=1777",
		Memory:  "128m",
		PIDs:    128,
		CapDrop: []string{"ALL"},
	}
}

// attachPlain ensures the container is a member of the publication network
// without an alias, matching connect_plain() in Python.
func (s *Service) attachPlain(ctx context.Context, name string) error {
	nets, err := s.rt.Networks(ctx, name)
	if err != nil {
		return err
	}
	if _, ok := nets[s.opts.Network]; ok {
		return nil
	}
	return s.rt.Connect(ctx, s.opts.Network, name, "")
}

func (s *Service) observe(job, outcome string, started time.Time) {
	result := outcome
	switch outcome {
	case "":
		result = "failed"
	case "replay":
		result = "idempotent"
	}
	if s.opts.Metrics != nil {
		s.opts.Metrics.ObserveJob(job, result, time.Since(started))
	}
}

func (s *Service) setReleases(n int) {
	if s.opts.Metrics != nil {
		s.opts.Metrics.SetReleases(n)
	}
}

func resultForError(err error) string {
	if _, ok := domain.AsValidation(err); ok {
		return "validation_error"
	}
	return "failed"
}

func releaseID(r *domain.Release) *int64 {
	if r == nil {
		return nil
	}
	id := r.ID
	return &id
}

func replayResponse(r domain.Release) *domain.ReplayResponse {
	result := r.Result
	if len(result) == 0 {
		result = json.RawMessage(`{}`)
	}
	return &domain.ReplayResponse{
		ID:                r.ID,
		ExecutionID:       r.ExecutionID,
		ProjectSlug:       r.ProjectSlug,
		ImageID:           r.ImageID,
		ContainerName:     r.ContainerName,
		Status:            r.Status,
		CreatedAt:         r.CreatedAt,
		ActivatedAt:       r.ActivatedAt,
		RemovedAt:         r.RemovedAt,
		PreviousReleaseID: r.PreviousReleaseID,
		HealthSHA256:      r.HealthSHA256,
		Result:            result,
		Idempotent:        true,
		SecretsExposed:    false,
	}
}
