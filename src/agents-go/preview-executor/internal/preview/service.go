package preview

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"
)

// Literal docker run argv values of the legacy service.
const (
	ContainerUser              = "65532:65532"
	TmpfsPath                  = "/tmp"
	TmpfsOptions               = "rw,noexec,nosuid,size=16m,mode=1777"
	ContainerMemoryBytes int64 = 128 << 20
	ContainerPidsLimit   int64 = 128
)

// Docker labels make previews discoverable for reconciliation and cleanup.
// They are additive: the legacy container name remains the primary key.
const (
	LabelKind         = "org.cloudiff.kind"
	LabelProject      = "org.cloudiff.project"
	LabelPreviewID    = "org.cloudiff.preview-id"
	LabelImageID      = "org.cloudiff.artifact-image-id"
	LabelSourceDigest = "org.cloudiff.immutable-source-digest"
	LabelSourceCommit = "org.cloudiff.source-commit"
)

// Service owns validation, idempotency, the Docker effect and metrics.
type Service struct {
	cfg      Config
	docker   Docker
	store    Store
	metrics  *Metrics
	log      *slog.Logger
	projects map[string]struct{}
	now      func() time.Time

	sem   chan struct{}
	locks *keyedLocker
}

// NewService wires the use cases. It loads record counts for /metrics.
func NewService(cfg Config, docker Docker, store Store, metrics *Metrics, logger *slog.Logger) *Service {
	if logger == nil {
		logger = slog.Default()
	}
	s := &Service{
		cfg:      cfg,
		docker:   docker,
		store:    store,
		metrics:  metrics,
		log:      logger,
		projects: SlugSet(cfg.Projects),
		now:      time.Now,
		sem:      make(chan struct{}, cfg.MaxConcurrentPreviews),
		locks:    newKeyedLocker(),
	}
	s.refreshCounts(context.Background())
	return s
}

// Create executes POST /v1/previews with the legacy order of checks:
// payload validation, image proof, existing-record comparison, then the
// Docker effect and the state write.
func (s *Service) Create(ctx context.Context, req CreateRequest) (CreateOutcome, *APIError) {
	if aerr := req.Validate(s.projects); aerr != nil {
		s.metrics.incJob("failed")
		return CreateOutcome{}, aerr
	}

	select {
	case s.sem <- struct{}{}:
		defer func() { <-s.sem }()
	default:
		s.metrics.incJob("busy")
		return CreateOutcome{}, &APIError{Status: 503, Code: "busy", RetryAfterSeconds: 1}
	}

	unlock := s.locks.lock(req.PreviewID)
	defer unlock()

	proof, aerr := s.imageProof(ctx, req.ArtifactImageID)
	if aerr != nil {
		s.metrics.incJob("failed")
		return CreateOutcome{}, aerr
	}

	existing, found, err := s.store.Get(ctx, req.PreviewID)
	if err != nil {
		s.log.Error("state read failed", "preview_id", req.PreviewID, "error", err.Error())
		s.metrics.incJob("failed")
		return CreateOutcome{}, errInternal
	}
	if found {
		if existing.ArtifactImageID != req.ArtifactImageID || existing.ImmutableSourceDigest != req.ImmutableSourceDigest {
			s.metrics.incJob("failed")
			return CreateOutcome{}, apiError(400, "preview_artifact_mismatch")
		}
		if existing.SourceCommit != "" && req.SourceCommit != "" && existing.SourceCommit != req.SourceCommit {
			s.metrics.incJob("failed")
			return CreateOutcome{}, apiError(409, "source_commit_mismatch")
		}
		if existing.SourceCommit == "" && req.SourceCommit != "" {
			existing.SourceCommit = req.SourceCommit
			if err := s.store.Save(ctx, existing); err != nil {
				s.log.Error("state update failed", "preview_id", req.PreviewID, "error", err.Error())
				s.metrics.incJob("failed")
				return CreateOutcome{}, errInternal
			}
		}
		s.metrics.incIdempotentReplay()
		s.metrics.incJob("idempotent")
		return CreateOutcome{Replay: true, SourceCommit: existing.SourceCommit, Replayed: &ReplayedPreview{
			OK:                    true,
			Idempotent:            true,
			PreviewID:             existing.ID,
			URL:                   existing.URL,
			Status:                existing.Status,
			ExpiresAt:             existing.ExpiresAt,
			ArtifactImageID:       existing.ArtifactImageID,
			ImmutableSourceDigest: existing.ImmutableSourceDigest,
			SecretsExposed:        false,
		}}, nil
	}

	networkCtx, cancelNetwork := context.WithTimeout(ctx, s.cfg.DockerQueryTimeout)
	exists, err := s.docker.NetworkExists(networkCtx, s.cfg.Network)
	cancelNetwork()
	if err != nil {
		s.metrics.recordDocker("network_inspect", "error")
		s.log.Warn("docker network check failed", "network", s.cfg.Network, "error", err.Error())
		s.metrics.incJob("failed")
		return CreateOutcome{}, &APIError{Status: 503, Code: "docker_unavailable", RetryAfterSeconds: 1}
	}
	s.metrics.recordDocker("network_inspect", "ok")
	if !exists {
		s.metrics.incJob("failed")
		return CreateOutcome{}, apiError(400, "network_not_found")
	}

	name := ContainerName(req.PreviewID)
	removeCtx, cancelRemove := context.WithTimeout(ctx, s.cfg.DockerQueryTimeout)
	if err := s.docker.ContainerRemove(removeCtx, name); err != nil {
		s.metrics.recordDocker("container_remove", "error")
		s.log.Warn("stale preview container removal failed", "container", name, "error", err.Error())
	} else {
		s.metrics.recordDocker("container_remove", "ok")
	}
	cancelRemove()

	createCtx, cancelCreate := context.WithTimeout(ctx, s.cfg.DockerCreateTimeout)
	err = s.docker.ContainerCreateStart(createCtx, s.containerSpec(req, name))
	cancelCreate()
	if err != nil {
		s.metrics.recordDocker("container_create", "error")
		s.log.Error("preview container create failed", "container", name, "preview_id", req.PreviewID, "error", err.Error())
		s.cleanupContainer(name)
		s.metrics.incJob("failed")
		return CreateOutcome{}, apiError(500, "container_create_failed")
	}
	s.metrics.recordDocker("container_create", "ok")

	now := s.now().Unix()
	record := Preview{
		ID:                    req.PreviewID,
		ProjectSlug:           req.ProjectSlug,
		ContainerName:         name,
		URL:                   PreviewURL(s.cfg.PublicBaseURL, req.PreviewID),
		CreatedAt:             now,
		ExpiresAt:             now + req.TTLSeconds,
		Status:                StatusActive,
		SiteDigest:            req.ImmutableSourceDigest,
		ArtifactImageID:       req.ArtifactImageID,
		ImmutableSourceDigest: req.ImmutableSourceDigest,
		SourceCommit:          req.SourceCommit,
	}
	if err := s.store.Save(ctx, record); err != nil {
		s.log.Error("state write failed after container create", "preview_id", req.PreviewID, "error", err.Error())
		s.cleanupContainer(name)
		s.metrics.incJob("failed")
		return CreateOutcome{}, apiError(500, "state_error")
	}
	s.refreshCounts(ctx)
	s.metrics.incJob("created")
	return CreateOutcome{SourceCommit: record.SourceCommit, Created: &CreatedPreview{
		OK:                    true,
		Idempotent:            false,
		PreviewID:             record.ID,
		URL:                   record.URL,
		Status:                record.Status,
		ExpiresAt:             record.ExpiresAt,
		SiteDigest:            record.SiteDigest,
		ArtifactImageID:       record.ArtifactImageID,
		ImmutableSourceDigest: record.ImmutableSourceDigest,
		ImageUser:             proof.User,
		PublishedPorts:        []string{},
		Network:               s.cfg.Network,
		SecretsExposed:        false,
	}}, nil
}

// Get returns GET /v1/previews/{id}. nil means "no such preview"; malformed
// ids are treated the same way by the handler.
func (s *Service) Get(ctx context.Context, id string) (*PreviewView, *APIError) {
	if !PreviewIDPattern.MatchString(id) {
		return nil, nil
	}
	record, found, err := s.store.Get(ctx, id)
	if err != nil {
		s.log.Error("state read failed", "preview_id", id, "error", err.Error())
		return nil, errInternal
	}
	if !found {
		return nil, nil
	}
	running := false
	inspectCtx, cancel := context.WithTimeout(ctx, s.cfg.DockerQueryTimeout)
	running, err = s.docker.ContainerRunning(inspectCtx, record.ContainerName)
	cancel()
	if err != nil {
		s.metrics.recordDocker("container_inspect", "error")
		s.log.Warn("container state read failed", "container", record.ContainerName, "error", err.Error())
		running = false
	} else {
		s.metrics.recordDocker("container_inspect", "ok")
	}
	view := NewPreviewView(record, running)
	return &view, nil
}

// Remove executes POST /v1/previews/{id}/remove. A missing record answers the
// idempotent body; an existing record is force-removed and marked removed.
func (s *Service) Remove(ctx context.Context, id string) (*RemoveResult, *APIError) {
	if !PreviewIDPattern.MatchString(id) {
		return nil, nil
	}
	unlock := s.locks.lock(id)
	defer unlock()

	record, found, err := s.store.Get(ctx, id)
	if err != nil {
		s.log.Error("state read failed", "preview_id", id, "error", err.Error())
		return nil, errInternal
	}
	if !found {
		return &RemoveResult{OK: true, Removed: false, Idempotent: true, SecretsExposed: false}, nil
	}

	removeCtx, cancel := context.WithTimeout(ctx, s.cfg.DockerQueryTimeout)
	err = s.docker.ContainerRemove(removeCtx, record.ContainerName)
	cancel()
	if err != nil {
		// The legacy service ignored docker rm failures and still marked the
		// row removed. Preserve that ordering; the error is only logged.
		s.metrics.recordDocker("container_remove", "error")
		s.log.Warn("preview container removal failed", "container", record.ContainerName, "error", err.Error())
	} else {
		s.metrics.recordDocker("container_remove", "ok")
	}

	if err := s.store.UpdateStatus(ctx, id, StatusRemoved); err != nil {
		s.log.Error("state update failed", "preview_id", id, "error", err.Error())
		return nil, errInternal
	}
	s.refreshCounts(ctx)
	s.metrics.incJob("removed")
	return &RemoveResult{OK: true, Removed: true, PreviewID: id, SecretsExposed: false}, nil
}

// Ready checks the Docker API for GET /readyz.
func (s *Service) Ready(ctx context.Context) error {
	pingCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if err := s.docker.Ping(pingCtx); err != nil {
		s.metrics.recordDocker("ping", "error")
		return err
	}
	s.metrics.recordDocker("ping", "ok")
	return nil
}

func (s *Service) imageProof(ctx context.Context, imageID string) (ImageInfo, *APIError) {
	inspectCtx, cancel := context.WithTimeout(ctx, s.cfg.DockerQueryTimeout)
	defer cancel()
	info, err := s.docker.ImageInspect(inspectCtx, imageID)
	if err != nil {
		s.metrics.recordDocker("image_inspect", "error")
		if errors.Is(err, ErrImageNotFound) {
			return ImageInfo{}, apiError(400, "artifact_image_not_found")
		}
		s.log.Warn("artifact image inspect failed", "image_id", imageID, "error", err.Error())
		return ImageInfo{}, &APIError{Status: 503, Code: "docker_unavailable", RetryAfterSeconds: 1}
	}
	s.metrics.recordDocker("image_inspect", "ok")
	user := strings.TrimSpace(info.User)
	first := user
	if i := strings.IndexByte(first, ':'); i >= 0 {
		first = first[:i]
	}
	if first == "" || first == "0" || first == "root" {
		return ImageInfo{}, apiError(400, "artifact_image_not_rootless")
	}
	return info, nil
}

func (s *Service) containerSpec(req CreateRequest, name string) ContainerSpec {
	labels := map[string]string{
		LabelKind:         "preview",
		LabelProject:      req.ProjectSlug,
		LabelPreviewID:    req.PreviewID,
		LabelImageID:      req.ArtifactImageID,
		LabelSourceDigest: req.ImmutableSourceDigest,
	}
	if req.SourceCommit != "" {
		labels[LabelSourceCommit] = req.SourceCommit
	}
	return ContainerSpec{
		Name:        name,
		Image:       req.ArtifactImageID,
		User:        ContainerUser,
		Network:     s.cfg.Network,
		Readonly:    true,
		Tmpfs:       map[string]string{TmpfsPath: TmpfsOptions},
		Memory:      ContainerMemoryBytes,
		PidsLimit:   ContainerPidsLimit,
		CapDrop:     []string{"ALL"},
		SecurityOpt: []string{"no-new-privileges"},
		Labels:      labels,
	}
}

// cleanupContainer is best-effort and independent of the request context so a
// client disconnect cannot strand a container created by this process.
func (s *Service) cleanupContainer(name string) {
	ctx, cancel := context.WithTimeout(context.Background(), s.cfg.DockerQueryTimeout)
	defer cancel()
	if err := s.docker.ContainerRemove(ctx, name); err != nil {
		s.metrics.recordDocker("container_remove", "error")
		s.log.Warn("rollback container removal failed", "container", name, "error", err.Error())
		return
	}
	s.metrics.recordDocker("container_remove", "ok")
}

func (s *Service) refreshCounts(ctx context.Context) {
	previews, err := s.store.List(ctx)
	if err != nil {
		s.log.Warn("preview counts refresh failed", "error", err.Error())
		return
	}
	var active, removed int64
	for _, p := range previews {
		if p.Status == StatusRemoved {
			removed++
		} else {
			active++
		}
	}
	s.metrics.setPreviewCounts(active, removed)
}

// keyedLocker serializes operations per preview id without leaking entries.
type keyedLocker struct {
	mu    sync.Mutex
	locks map[string]*lockEntry
}

type lockEntry struct {
	mu   sync.Mutex
	refs int
}

func newKeyedLocker() *keyedLocker {
	return &keyedLocker{locks: map[string]*lockEntry{}}
}

func (k *keyedLocker) lock(key string) func() {
	k.mu.Lock()
	e, ok := k.locks[key]
	if !ok {
		e = &lockEntry{}
		k.locks[key] = e
	}
	e.refs++
	k.mu.Unlock()

	e.mu.Lock()
	return func() {
		e.mu.Unlock()
		k.mu.Lock()
		e.refs--
		if e.refs == 0 {
			delete(k.locks, key)
		}
		k.mu.Unlock()
	}
}
