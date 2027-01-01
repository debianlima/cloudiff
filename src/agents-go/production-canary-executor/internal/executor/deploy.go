package executor

import (
	"context"
	"encoding/json"
	"fmt"

	"cloudiff.local/production-canary-executor/internal/logging"
	"cloudiff.local/production-canary-executor/internal/state"
)

// DeployResult is the stored payload of a successful deploy. It matches the
// Python `result` dict exactly (keys and types), *without* release_id and
// idempotent — Python stores it before adding those two keys, which is why a
// replay answers without release_id.
type DeployResult struct {
	OK                bool     `json:"ok"`
	Status            string   `json:"status"`
	ProjectSlug       string   `json:"project_slug"`
	ArtifactImageID   string   `json:"artifact_image_id"`
	ContainerName     string   `json:"container_name"`
	PreviousReleaseID *int64   `json:"previous_release_id"`
	PreSwitchSmoke    Smoke    `json:"pre_switch_smoke"`
	PostSwitchSmoke   Smoke    `json:"post_switch_smoke"`
	BodySHA256        string   `json:"body_sha256"`
	AtomicSwitch      bool     `json:"atomic_switch"`
	NetworkInternal   bool     `json:"network_internal"`
	PublishedPorts    []string `json:"published_ports"`
	PublicTraffic     bool     `json:"public_traffic"`
	SecretsExposed    bool     `json:"secrets_exposed"`
}

// DeployResponse is the wire response: the stored result plus the two keys the
// Python handler appends (`result | {'release_id': rid, 'idempotent': False}`
// on a fresh deploy, `result | {'idempotent': True}` on a replay).
type DeployResponse struct {
	DeployResult
	ReleaseID  *int64 `json:"release_id,omitempty"`
	Idempotent bool   `json:"idempotent"`
}

// Deploy implements POST /v1/deploy.
func (s *Service) Deploy(ctx context.Context, req DeployRequest) (*DeployResponse, error) {
	if err := s.validateDeploy(req); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, s.cfg.MutationTimeout)
	defer cancel()
	if err := s.acquire(ctx); err != nil {
		return nil, err
	}
	defer s.release()

	// Python inspects the image *before* looking up the execution_id, so a
	// replay whose image disappeared fails instead of answering from history.
	image, e := s.inspectImage(ctx, req.ArtifactImageID)
	if e != nil {
		return nil, e
	}

	snap, err := s.deps.Store.Load(ctx)
	if err != nil {
		return nil, storeError(err)
	}
	if previous := snap.ByExecutionID(req.ExecutionID); previous != nil {
		stored, err := decodeStoredResult(previous.ResultJSON)
		if err != nil {
			return nil, runtimeErr(WireOperationalError, fmt.Errorf("release %d has an unreadable result_json: %w", previous.ID, err))
		}
		s.deps.Metrics.IncIdempotentReplay()
		s.log().Info("deploy_replayed",
			"trace_id", logging.TraceID(ctx),
			"execution_id", req.ExecutionID,
			"release_id", previous.ID,
			"container", previous.ContainerName,
		)
		return &DeployResponse{DeployResult: stored, Idempotent: true}, nil
	}

	prev := snap.Current()
	name := containerName(req.ExecutionID)
	if e := s.createContainer(ctx, image.ID, name, req.ExecutionID); e != nil {
		s.deps.Metrics.IncDeploy("error")
		return nil, e
	}

	pre, e := s.smoke(ctx, name)
	if e != nil {
		s.deps.Metrics.IncDeploy("error")
		return nil, e
	}

	if prev != nil && pre.SHA256 == prev.BodySHA256 {
		// Python raises this after switching aliases; we refuse before any
		// network change (documented in MIGRATION.md, "fail-closed gate").
		s.deps.Metrics.IncDeploy("error")
		return nil, runtimeErr(WireRuntimeError, fmt.Errorf("canary_content_not_distinct: %s matches release %d", pre.SHA256, prev.ID))
	}

	if prev != nil {
		// Give the previously active container its network slot back without
		// the production alias (Python lines 35-36).
		s.disconnect(ctx, prev.ContainerName)
		if e := s.connect(ctx, prev.ContainerName, false); e != nil {
			// prev is now off the network; put its alias back before failing.
			s.compensateDeploy(ctx, prev, name)
			s.deps.Metrics.IncDeploy("error")
			return nil, e
		}
	}
	s.disconnect(ctx, name)
	if e := s.connect(ctx, name, true); e != nil {
		// The alias may not have landed; put the previous release back on it so
		// production never loses its address (fail-closed, documented).
		s.compensateDeploy(ctx, prev, name)
		s.deps.Metrics.IncDeploy("error")
		return nil, e
	}
	post, e := s.smoke(ctx, name)
	if e != nil {
		// Same reasoning: a canary that cannot answer must not keep the alias.
		// Python leaves it there with no ledger entry; we restore the previous
		// release (MIGRATION.md, "fail-closed compensations").
		s.compensateDeploy(ctx, prev, name)
		s.deps.Metrics.IncDeploy("error")
		return nil, e
	}

	result := DeployResult{
		OK:                true,
		Status:            state.StatusActive,
		ProjectSlug:       s.cfg.Slug,
		ArtifactImageID:   image.ID,
		ContainerName:     name,
		PreviousReleaseID: releaseID(prev),
		PreSwitchSmoke:    pre,
		PostSwitchSmoke:   post,
		BodySHA256:        post.SHA256,
		AtomicSwitch:      true,
		NetworkInternal:   true,
		PublishedPorts:    []string{},
		PublicTraffic:     false,
		SecretsExposed:    false,
	}
	raw, err := json.Marshal(result)
	if err != nil {
		return nil, runtimeErr(WireOperationalError, err)
	}

	stored, err := s.deps.Store.CommitDeploy(ctx, state.Release{
		ExecutionID:       req.ExecutionID,
		ImageID:           image.ID,
		ContainerName:     name,
		Status:            state.StatusActive,
		CreatedAt:         s.nowUnix(),
		PreviousReleaseID: releaseID(prev),
		BodySHA256:        post.SHA256,
		ResultJSON:        string(raw),
	})
	if err != nil {
		// The switch happened but the ledger write failed. Put the previous
		// release back on the alias so the observable state matches the ledger
		// (which still points at it). Best effort, logged either way.
		s.compensateDeploy(ctx, prev, name)
		s.deps.Metrics.IncDeploy("error")
		return nil, storeError(err)
	}

	s.deps.Metrics.IncDeploy("active")
	s.log().Info("deploy_succeeded",
		"trace_id", logging.TraceID(ctx),
		"execution_id", req.ExecutionID,
		"release_id", stored.ID,
		"container", name,
		"image_id", image.ID,
		"body_sha256", post.SHA256,
		"previous_release_id", releaseID(prev),
	)
	rid := stored.ID
	return &DeployResponse{DeployResult: result, ReleaseID: &rid, Idempotent: false}, nil
}

func (s *Service) compensateDeploy(ctx context.Context, prev *state.Release, name string) {
	if prev != nil {
		// The previous release is normally still attached to the canary network
		// without the alias. Docker rejects a second connect for an already
		// attached container, so detach before re-attaching the alias.
		s.disconnect(ctx, prev.ContainerName)
		if e := s.connect(ctx, prev.ContainerName, true); e != nil {
			s.log().Error("compensation_failed",
				"trace_id", logging.TraceID(ctx),
				"container", prev.ContainerName,
				"error", e.Error(),
			)
		}
	}
	s.disconnect(ctx, name)
	if e := s.connect(ctx, name, false); e != nil {
		s.log().Error("compensation_failed",
			"trace_id", logging.TraceID(ctx),
			"container", name,
			"error", e.Error(),
		)
	}
}

func (s *Service) validateDeploy(req DeployRequest) *Error {
	if req.ProjectSlug != s.cfg.Slug {
		return invalidf(CodeInvalidRequest, fmt.Errorf("project_slug %q is not %q", req.ProjectSlug, s.cfg.Slug))
	}
	if !deployExecRe.MatchString(req.ExecutionID) {
		return invalidf(CodeInvalidExecution, fmt.Errorf("%q does not match can_[0-9a-f]{24}", req.ExecutionID))
	}
	return nil
}

func releaseID(rel *state.Release) *int64 {
	if rel == nil {
		return nil
	}
	id := rel.ID
	return &id
}
