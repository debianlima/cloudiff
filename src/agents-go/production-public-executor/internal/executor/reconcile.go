package executor

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/debianlima/cloudiff/agents/production-public-executor/internal/docker"
	"github.com/debianlima/cloudiff/agents/production-public-executor/internal/retry"
	"github.com/debianlima/cloudiff/agents/production-public-executor/internal/state"
)

// ReconcileReport summarises a startup or periodic reconciliation.
type ReconcileReport struct {
	Containers     int
	Releases       int
	Pending        int
	Finalized      int
	Repaired       int
	Cleaned        int
	AliasPresent   bool
	AliasAmbiguous bool
}

// Reconcile aligns the ledger with Docker. The alias holder is the routing
// truth: a crash after the blue-green switch is finalised as a release, and a
// crash during rollback is recognised because the alias holder is the current
// release's previous release. Unserved candidates are removed when another
// container holds the alias, or when no current release/alias exists at all
// (first-deploy crash); reconciliation never drops live production traffic.
func (s *Service) Reconcile(ctx context.Context) (ReconcileReport, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	report := ReconcileReport{
		Releases: len(s.ledger.Releases),
		Pending:  len(s.ledger.Pending),
	}
	containers, err := s.rt.ListContainers(ctx, map[string]string{
		docker.LabelProject: s.cfg.ProjectSlug,
		docker.LabelStage:   docker.StageProductionPublic,
	})
	if err != nil {
		s.setReconcileErr(err)
		return report, s.dockerError("list_managed_containers", err)
	}
	// Containers created by the Python executor carry no Go labels. Inspect
	// the containers named by the imported ledger so alias detection also
	// covers the pre-cutover deployment.
	seen := make(map[string]bool, len(containers))
	for _, c := range containers {
		seen[c.Name] = true
	}
	for _, r := range s.ledger.Releases {
		if r.ContainerName == "" || seen[r.ContainerName] {
			continue
		}
		c, err := s.rt.InspectContainer(ctx, r.ContainerName)
		if err != nil {
			s.logger.Debug("ledger container not inspectable", "container", r.ContainerName, "error", err)
			continue
		}
		seen[c.Name] = true
		containers = append(containers, c)
	}
	for _, p := range s.ledger.Pending {
		if p.ContainerName == "" || seen[p.ContainerName] {
			continue
		}
		c, err := s.rt.InspectContainer(ctx, p.ContainerName)
		if err != nil {
			continue
		}
		seen[c.Name] = true
		containers = append(containers, c)
	}
	report.Containers = len(containers)

	type holder struct {
		executionID string
		container   docker.Container
	}
	var holders []holder
	for _, c := range containers {
		ep, ok := c.Endpoints[s.cfg.Network]
		if c.Running && ok && containsAlias(ep.Aliases, s.cfg.Alias) {
			holders = append(holders, holder{executionID: c.Labels[docker.LabelExecutionID], container: c})
		}
	}
	var (
		aliasRelease *state.Release
		ambiguousErr error
	)
	if len(holders) > 1 {
		report.AliasAmbiguous = true
		ambiguousErr = fmt.Errorf("alias %q is attached to %d containers", s.cfg.Alias, len(holders))
		s.setReconcileErr(ambiguousErr)
	} else {
		s.setReconcileErr(nil)
	}

	changed := false
	indexByExec := make(map[string]*state.Release, len(s.ledger.Releases))
	for i := range s.ledger.Releases {
		indexByExec[s.ledger.Releases[i].ExecutionID] = &s.ledger.Releases[i]
	}

	// Adopt containers that already map to a release so a renamed/recreated
	// container is reflected in the ledger.
	for _, c := range containers {
		execID := c.Labels[docker.LabelExecutionID]
		if execID == "" {
			continue
		}
		if rel := indexByExec[execID]; rel != nil {
			if rel.ContainerName != c.Name {
				rel.ContainerName = c.Name
				report.Repaired++
				changed = true
			}
		}
	}

	if len(holders) == 1 {
		execID := holders[0].executionID
		if rel := indexByExec[execID]; rel != nil {
			aliasRelease = rel
		} else if rel := s.releaseByContainerName(holders[0].container.Name); rel != nil {
			// Pre-cutover Python container: no Go labels, but the ledger knows
			// its name and it holds the alias.
			aliasRelease = rel
		} else if p := s.ledger.PendingByExecutionID(execID); p != nil {
			// Crash after the alias switch but before the release was recorded.
			aliasRelease = s.finalizePendingLocked(*p, holders[0].container)
			if aliasRelease != nil {
				indexByExec[aliasRelease.ExecutionID] = aliasRelease
				report.Finalized++
				changed = true
			}
		} else if execID != "" {
			// The ledger was lost or restored from a backup, but the running
			// container still carries the platform labels. Adopt it.
			aliasRelease = s.adoptContainerLocked(holders[0].container, execID)
			if aliasRelease != nil {
				indexByExec[aliasRelease.ExecutionID] = aliasRelease
				report.Finalized++
				changed = true
			}
		}
	}

	if aliasRelease != nil {
		if aliasRelease.Status != "active" {
			aliasRelease.Status = "active"
			changed = true
		}
		if s.ledger.CurrentReleaseID == nil || *s.ledger.CurrentReleaseID != aliasRelease.ID {
			prev := s.ledger.CurrentRelease()
			if prev != nil && prev.ID != aliasRelease.ID {
				if prev.Status == "active" {
					if prev.PreviousReleaseID != nil && *prev.PreviousReleaseID == aliasRelease.ID {
						// Interrupted rollback: the alias already went back.
						prev.Status = "rolled_back"
					} else {
						prev.Status = "standby"
					}
					changed = true
				}
			}
			id := aliasRelease.ID
			s.ledger.CurrentReleaseID = &id
			changed = true
		}
	}

	// Pending attempts with no matching container are stale bookkeeping from a
	// crash before create. They never had a side effect.
	liveNames := make(map[string]struct{}, len(containers))
	for _, c := range containers {
		liveNames[c.Name] = struct{}{}
	}
	for _, p := range append([]state.Pending(nil), s.ledger.Pending...) {
		if _, live := liveNames[p.ContainerName]; !live {
			s.ledger.RemovePending(p.ExecutionID)
			report.Cleaned++
			changed = true
			continue
		}
		// A live candidate without the alias is not serving. Remove it when
		// another container is confirmed to serve the alias, or when the
		// ledger has no current release at all (first-deploy crash).
		noTraffic := len(holders) == 0 && s.ledger.CurrentReleaseID == nil
		if (aliasRelease != nil && aliasRelease.ExecutionID != p.ExecutionID) || noTraffic {
			if err := s.rt.RemoveContainer(ctx, p.ContainerName); err == nil {
				s.ledger.RemovePending(p.ExecutionID)
				report.Cleaned++
				changed = true
			} else {
				s.logger.Warn("reconcile could not remove unserved candidate", "container", p.ContainerName, "error", err)
			}
		}
	}

	// Keep release ids monotonic if the ledger was restored from labels or
	// edited by the import tool.
	if max := s.ledger.MaxReleaseID(); s.ledger.NextReleaseID <= max {
		s.ledger.NextReleaseID = max + 1
		changed = true
	}
	if changed {
		if err := s.saveLocked(); err != nil {
			return report, s.stateError("reconcile", err)
		}
	}
	report.Releases = len(s.ledger.Releases)
	report.Pending = len(s.ledger.Pending)
	report.AliasPresent = aliasRelease != nil
	s.setAliasPresent(aliasRelease != nil)
	s.setCurrentPresence(s.ledger.CurrentReleaseID != nil)
	return report, ambiguousErr
}

func (s *Service) releaseByContainerName(name string) *state.Release {
	for i := range s.ledger.Releases {
		if s.ledger.Releases[i].ContainerName == name {
			return &s.ledger.Releases[i]
		}
	}
	return nil
}

func (s *Service) adoptContainerLocked(c docker.Container, execID string) *state.Release {
	prev, _ := parseOptionalID(c.Labels[docker.LabelPreviousReleaseID])
	created, _ := parseOptionalID(c.Labels[docker.LabelCreatedAt])
	if created == nil || *created == 0 {
		ts := s.now().Unix()
		created = &ts
	}
	id := s.ledger.ReserveReleaseID()
	rel := state.Release{
		ID:                id,
		ExecutionID:       execID,
		ImageID:           c.Labels[docker.LabelImageID],
		ContainerName:     c.Name,
		Status:            "active",
		CreatedAt:         *created,
		PreviousReleaseID: prev,
	}
	if prev != nil {
		if p := s.ledger.ReleaseByID(*prev); p != nil && p.Status == "active" {
			p.Status = "standby"
		}
	}
	if err := s.ledger.AddRelease(rel); err != nil {
		s.logger.Error("reconcile could not adopt container", "execution_id", execID, "error", err)
		return nil
	}
	cur := id
	s.ledger.CurrentReleaseID = &cur
	s.logger.Warn("adopted running release from container labels",
		"execution_id", execID,
		"release_id", id,
		"container", c.Name,
	)
	return s.ledger.ReleaseByID(id)
}

func parseOptionalID(raw string) (*int64, bool) {
	if strings.TrimSpace(raw) == "" {
		return nil, false
	}
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id <= 0 {
		return nil, false
	}
	return &id, true
}

func (s *Service) finalizePendingLocked(p state.Pending, c docker.Container) *state.Release {
	id := s.ledger.ReserveReleaseID()
	created := p.CreatedAt
	if created == 0 {
		created = s.now().Unix()
	}
	rel := state.Release{
		ID:                id,
		ExecutionID:       p.ExecutionID,
		ImageID:           p.ImageID,
		ContainerName:     c.Name,
		Status:            "active",
		CreatedAt:         created,
		PreviousReleaseID: p.PreviousReleaseID,
	}
	if p.PreviousReleaseID != nil {
		if prev := s.ledger.ReleaseByID(*p.PreviousReleaseID); prev != nil && prev.Status == "active" {
			prev.Status = "standby"
		}
	}
	if err := s.ledger.AddRelease(rel); err != nil {
		s.logger.Error("reconcile could not finalize pending release", "execution_id", p.ExecutionID, "error", err)
		return nil
	}
	s.ledger.RemovePending(p.ExecutionID)
	cur := id
	s.ledger.CurrentReleaseID = &cur
	s.logger.Warn("recovered release from alias after crash",
		"execution_id", p.ExecutionID,
		"release_id", id,
		"container", c.Name,
	)
	return s.ledger.ReleaseByID(id)
}

func containsAlias(aliases []string, want string) bool {
	for _, a := range aliases {
		if a == want {
			return true
		}
	}
	return false
}

// CheckReadiness probes Docker with a bounded retry and snapshots the routing
// invariants. It never mutates traffic.
func (s *Service) CheckReadiness(ctx context.Context) {
	pingCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	err := retry.Do(pingCtx, 3, 250*time.Millisecond, func(ctx context.Context) error {
		return s.rt.Ping(ctx)
	}, nil)
	cancel()

	// Snapshot the ledger without blocking an in-flight deploy. When the lock
	// is busy the previous readiness picture is kept; the deploy itself
	// refreshes it when it commits or reverts.
	var (
		hasCurrent   bool
		aliasPresent bool
		currentName  string
		fresh        bool
	)
	if s.mu.TryRLock() {
		fresh = true
		hasCurrent = s.ledger.CurrentReleaseID != nil
		if rel := s.ledger.CurrentRelease(); rel != nil {
			currentName = rel.ContainerName
		}
		s.mu.RUnlock()
	} else {
		s.readyMu.RLock()
		hasCurrent = s.hasCurrent
		aliasPresent = s.aliasPresent
		s.readyMu.RUnlock()
	}

	// Contract §3: readiness is false when the ledger has a current release
	// but no container holds the routing alias. The cached alias flag is
	// refreshed here, every readiness tick, instead of only on a periodic
	// reconcile, so an alias detached outside this process is noticed within
	// one interval.
	if fresh && err == nil {
		aliasPresent = false
		if currentName != "" {
			aliasPresent = s.aliasHeldBy(ctx, currentName)
		}
	}

	s.readyMu.Lock()
	s.readyChecked = true
	s.dockerErr = err
	s.hasCurrent = hasCurrent
	s.aliasPresent = aliasPresent
	s.lastReadyTime = s.now()
	s.readyMu.Unlock()
}

// aliasHeldBy reports whether name is running and currently carries the
// production alias on the configured network. It is a read-only probe with a
// hard deadline, safe to call from the readiness loop.
func (s *Service) aliasHeldBy(ctx context.Context, name string) bool {
	inspectCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	c, err := s.rt.InspectContainer(inspectCtx, name)
	if err != nil {
		s.logger.Warn("readiness: current container not inspectable", "container", name, "error", err)
		return false
	}
	if !c.Running {
		s.logger.Warn("readiness: current container is not running", "container", name)
		return false
	}
	ep, ok := c.Endpoints[s.cfg.Network]
	if !ok {
		return false
	}
	return containsAlias(ep.Aliases, s.cfg.Alias)
}

// RunMaintenance refreshes readiness every interval and reconciles state every
// tenth tick. It returns when ctx is cancelled.
func (s *Service) RunMaintenance(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = 30 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	s.CheckReadiness(ctx)
	for i := 1; ; i++ {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if i%10 == 0 || s.reconcileError() != nil {
				if _, err := s.Reconcile(ctx); err != nil {
					s.logger.Warn("periodic reconcile failed", "error", err)
				}
			}
			s.CheckReadiness(ctx)
		}
	}
}

// Ready reports whether the process should receive traffic. It does not probe
// Docker on every call; RunMaintenance keeps the cached probe fresh.
func (s *Service) Ready() error {
	s.readyMu.RLock()
	checked := s.readyChecked
	dockerErr := s.dockerErr
	reconcileErr := s.reconcileErr
	persistErr := s.persistErr
	aliasPresent := s.aliasPresent
	hasCurrent := s.hasCurrent
	s.readyMu.RUnlock()

	if !checked {
		return errors.New("readiness_not_checked")
	}
	if dockerErr != nil {
		return fmt.Errorf("docker_unavailable: %w", dockerErr)
	}
	if reconcileErr != nil {
		return fmt.Errorf("reconcile_failed: %w", reconcileErr)
	}
	if persistErr != nil {
		return fmt.Errorf("state_persist_failed: %w", persistErr)
	}
	if hasCurrent && !aliasPresent {
		return errors.New("production_alias_detached")
	}
	return nil
}

func (s *Service) setAliasPresent(v bool) {
	s.readyMu.Lock()
	s.aliasPresent = v
	s.readyMu.Unlock()
}

func (s *Service) setCurrentPresence(v bool) {
	s.readyMu.Lock()
	s.hasCurrent = v
	s.readyMu.Unlock()
}

func (s *Service) setReconcileErr(err error) {
	s.readyMu.Lock()
	s.reconcileErr = err
	s.readyMu.Unlock()
}

func (s *Service) reconcileError() error {
	s.readyMu.RLock()
	defer s.readyMu.RUnlock()
	return s.reconcileErr
}

func (s *Service) setPersistErr(err error) {
	s.readyMu.Lock()
	s.persistErr = err
	s.readyMu.Unlock()
}
