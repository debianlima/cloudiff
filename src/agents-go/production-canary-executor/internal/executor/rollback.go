package executor

import (
	"context"
	"fmt"

	"cloudiff.local/production-canary-executor/internal/logging"
	"cloudiff.local/production-canary-executor/internal/state"
)

// RollbackResult is the wire response of POST /v1/rollback. Python returns it
// without release_id or idempotent; rollback is not idempotent in the original
// and stays that way here.
type RollbackResult struct {
	OK              bool   `json:"ok"`
	Status          string `json:"status"`
	FromReleaseID   int64  `json:"from_release_id"`
	ToReleaseID     int64  `json:"to_release_id"`
	ArtifactImageID string `json:"artifact_image_id"`
	BodySHA256      string `json:"body_sha256"`
	AtomicSwitch    bool   `json:"atomic_switch"`
	PublicTraffic   bool   `json:"public_traffic"`
	SecretsExposed  bool   `json:"secrets_exposed"`
}

// Rollback implements POST /v1/rollback.
func (s *Service) Rollback(ctx context.Context, req RollbackRequest) (*RollbackResult, error) {
	if err := s.validateRollback(req); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, s.cfg.MutationTimeout)
	defer cancel()
	if err := s.acquire(ctx); err != nil {
		return nil, err
	}
	defer s.release()

	snap, err := s.deps.Store.Load(ctx)
	if err != nil {
		return nil, storeError(err)
	}
	current := snap.Current()
	if current == nil {
		return nil, invalid(CodeCurrentMissing)
	}
	if current.PreviousReleaseID == nil {
		return nil, invalid(CodePreviousMissing)
	}
	previous := snap.ByID(*current.PreviousReleaseID)
	if previous == nil {
		return nil, invalid(CodePreviousMissing)
	}

	before, e := s.smoke(ctx, previous.ContainerName)
	if e != nil {
		s.deps.Metrics.IncRollback("error")
		return nil, e
	}
	if before.SHA256 == current.BodySHA256 {
		// Same fail-closed placement as deploy: refuse before touching aliases.
		s.deps.Metrics.IncRollback("error")
		return nil, runtimeErr(WireRuntimeError, fmt.Errorf("rollback_content_not_distinct: %s matches release %d", before.SHA256, current.ID))
	}

	s.disconnect(ctx, current.ContainerName)
	if e := s.connect(ctx, current.ContainerName, false); e != nil {
		// current just lost the alias; put it back.
		s.compensateRollback(ctx, current, previous)
		s.deps.Metrics.IncRollback("error")
		return nil, e
	}
	s.disconnect(ctx, previous.ContainerName)
	if e := s.connect(ctx, previous.ContainerName, true); e != nil {
		s.compensateRollback(ctx, current, previous)
		s.deps.Metrics.IncRollback("error")
		return nil, e
	}
	after, e := s.smoke(ctx, previous.ContainerName)
	if e != nil {
		// A standby that cannot answer must not keep the production alias.
		s.compensateRollback(ctx, current, previous)
		s.deps.Metrics.IncRollback("error")
		return nil, e
	}

	if err := s.deps.Store.CommitRollback(ctx, current.ID, previous.ID); err != nil {
		s.compensateRollback(ctx, current, previous)
		s.deps.Metrics.IncRollback("error")
		return nil, storeError(err)
	}

	s.deps.Metrics.IncRollback("rolled_back")
	s.log().Info("rollback_succeeded",
		"trace_id", logging.TraceID(ctx),
		"execution_id", req.ExecutionID,
		"from_release_id", current.ID,
		"to_release_id", previous.ID,
		"container", previous.ContainerName,
		"body_sha256", after.SHA256,
	)
	return &RollbackResult{
		OK:              true,
		Status:          state.StatusRolledBack,
		FromReleaseID:   current.ID,
		ToReleaseID:     previous.ID,
		ArtifactImageID: previous.ImageID,
		BodySHA256:      after.SHA256,
		AtomicSwitch:    true,
		PublicTraffic:   false,
		SecretsExposed:  false,
	}, nil
}

func (s *Service) compensateRollback(ctx context.Context, current, previous *state.Release) {
	// current is still attached to the canary network without the alias after
	// the failed rollback switch; detach before re-attaching the alias (Docker
	// rejects a second connect for an already attached container).
	s.disconnect(ctx, current.ContainerName)
	if e := s.connect(ctx, current.ContainerName, true); e != nil {
		s.log().Error("compensation_failed",
			"trace_id", logging.TraceID(ctx),
			"container", current.ContainerName,
			"error", e.Error(),
		)
	}
	s.disconnect(ctx, previous.ContainerName)
	if e := s.connect(ctx, previous.ContainerName, false); e != nil {
		s.log().Error("compensation_failed",
			"trace_id", logging.TraceID(ctx),
			"container", previous.ContainerName,
			"error", e.Error(),
		)
	}
}

func (s *Service) validateRollback(req RollbackRequest) *Error {
	if req.ProjectSlug != s.cfg.Slug {
		return invalidf(CodeInvalidRequest, fmt.Errorf("project_slug %q is not %q", req.ProjectSlug, s.cfg.Slug))
	}
	if !rollbackExecRe.MatchString(req.ExecutionID) {
		return invalidf(CodeInvalidExecution, fmt.Errorf("%q does not match crb_[0-9a-f]{24}", req.ExecutionID))
	}
	return nil
}
