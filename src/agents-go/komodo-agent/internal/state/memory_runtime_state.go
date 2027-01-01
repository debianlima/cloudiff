package state

import (
	"context"
	"fmt"
	"sort"
	"time"
)

type publicationRuntimeKey struct {
	Project      string
	PublicNumber int
	DeployNumber int
}

type stageReleaseKey struct {
	Project           string
	PublicationNumber int
}

func (m *Memory) ensureRuntimeLocked() {
	if m.baseStates == nil {
		m.baseStates = map[string]ProjectBaseState{}
	}
	if m.baseRevisions == nil {
		m.baseRevisions = map[string]map[int]ProjectBaseRevision{}
	}
	if m.previewStates == nil {
		m.previewStates = map[string]ProjectPreviewState{}
	}
	if m.publicationRuntimes == nil {
		m.publicationRuntimes = map[publicationRuntimeKey]PublicationRuntime{}
	}
	if m.stageReleases == nil {
		m.stageReleases = map[stageReleaseKey]StageProductionRelease{}
	}
	if m.memberTerminals == nil {
		m.memberTerminals = map[string]map[string]ProjectMemberTerminal{}
	}
}

// ---------------------------------------------------------------------------
// project_base_state
// ---------------------------------------------------------------------------

// GetProjectBaseState implements Store.
func (m *Memory) GetProjectBaseState(_ context.Context, project string) (ProjectBaseState, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	st, ok := m.baseStates[project]
	if !ok {
		return ProjectBaseState{}, ErrNotFound
	}
	return st, nil
}

// EnsureProjectBaseState implements Store.
func (m *Memory) EnsureProjectBaseState(_ context.Context, st ProjectBaseState) (ProjectBaseState, bool, error) {
	if err := requireProject(st.Project); err != nil {
		return ProjectBaseState{}, false, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ensureRuntimeLocked()
	if existing, ok := m.baseStates[st.Project]; ok {
		return existing, false, nil
	}
	m.baseStates[st.Project] = st
	return st, true, nil
}

// UpsertProjectBaseState implements Store.
func (m *Memory) UpsertProjectBaseState(_ context.Context, st ProjectBaseState) error {
	if err := requireProject(st.Project); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ensureRuntimeLocked()
	m.baseStates[st.Project] = st
	return nil
}

// SaveProjectBaseSnapshot inserts the revision and upserts the base state under
// one lock; a duplicated revision leaves both maps untouched.
func (m *Memory) SaveProjectBaseSnapshot(_ context.Context, rev ProjectBaseRevision, st ProjectBaseState) error {
	if err := normalizeProjectBaseRevision(rev); err != nil {
		return err
	}
	if err := requireProject(st.Project); err != nil {
		return err
	}
	if rev.Project != st.Project {
		return fmt.Errorf("%w: revision project %q does not match state project %q", ErrInvalid, rev.Project, st.Project)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ensureRuntimeLocked()
	revs := m.baseRevisions[rev.Project]
	if revs == nil {
		revs = map[int]ProjectBaseRevision{}
		m.baseRevisions[rev.Project] = revs
	}
	if _, exists := revs[rev.Revision]; exists {
		return fmt.Errorf("%w: revision %d already exists for project %q", ErrConflict, rev.Revision, rev.Project)
	}
	revs[rev.Revision] = rev
	m.baseStates[st.Project] = st
	return nil
}

// DeleteProjectBase removes base state and revisions for the project.
func (m *Memory) DeleteProjectBase(_ context.Context, project string) error {
	if err := requireProject(project); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.baseRevisions, project)
	delete(m.baseStates, project)
	return nil
}

// ---------------------------------------------------------------------------
// project_base_revisions
// ---------------------------------------------------------------------------

// GetProjectBaseRevision implements Store.
func (m *Memory) GetProjectBaseRevision(_ context.Context, project string, revision int) (ProjectBaseRevision, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	rev, ok := m.baseRevisions[project][revision]
	if !ok {
		return ProjectBaseRevision{}, ErrNotFound
	}
	return rev, nil
}

// ListProjectBaseRevisions implements Store (newest revision first).
func (m *Memory) ListProjectBaseRevisions(_ context.Context, project string, limit int) ([]ProjectBaseRevision, error) {
	limit = ClampLimit(limit)
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]ProjectBaseRevision, 0, limit)
	for _, rev := range m.baseRevisions[project] {
		out = append(out, rev)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Revision > out[j].Revision })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// InsertProjectBaseRevision implements Store.
func (m *Memory) InsertProjectBaseRevision(_ context.Context, rev ProjectBaseRevision) error {
	if err := normalizeProjectBaseRevision(rev); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ensureRuntimeLocked()
	revs := m.baseRevisions[rev.Project]
	if revs == nil {
		revs = map[int]ProjectBaseRevision{}
		m.baseRevisions[rev.Project] = revs
	}
	if _, exists := revs[rev.Revision]; exists {
		return fmt.Errorf("%w: revision %d already exists for project %q", ErrConflict, rev.Revision, rev.Project)
	}
	revs[rev.Revision] = rev
	return nil
}

// ---------------------------------------------------------------------------
// project_preview_state
// ---------------------------------------------------------------------------

// GetProjectPreviewState implements Store.
func (m *Memory) GetProjectPreviewState(_ context.Context, project string) (ProjectPreviewState, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	st, ok := m.previewStates[project]
	if !ok {
		return ProjectPreviewState{}, ErrNotFound
	}
	return st, nil
}

// UpsertProjectPreviewState implements Store.
func (m *Memory) UpsertProjectPreviewState(_ context.Context, st ProjectPreviewState) error {
	if err := requireProject(st.Project); err != nil {
		return err
	}
	st = normalizeProjectPreviewState(st)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ensureRuntimeLocked()
	m.previewStates[st.Project] = st
	return nil
}

// UpdateProjectPreviewState implements Store.
func (m *Memory) UpdateProjectPreviewState(_ context.Context, u ProjectPreviewUpdate) error {
	if err := requireProject(u.Project); err != nil {
		return err
	}
	u = normalizeProjectPreviewUpdate(u)
	m.mu.Lock()
	defer m.mu.Unlock()
	existing, ok := m.previewStates[u.Project]
	if !ok {
		return ErrNotFound
	}
	existing.Status = u.Status
	existing.GitSyncStatus = u.GitSyncStatus
	existing.GitSyncMessage = u.GitSyncMessage
	existing.GitHead = u.GitHead
	if u.GitBranch != "" {
		existing.GitBranch = u.GitBranch
	}
	existing.EnvironmentRevision = u.EnvironmentRevision
	existing.EnvironmentDigest = u.EnvironmentDigest
	existing.UpdatedAt = u.UpdatedAt
	existing.UpdatedBy = u.UpdatedBy
	m.previewStates[u.Project] = existing
	return nil
}

// ListProjectPreviewStates implements Store (ordered by project).
func (m *Memory) ListProjectPreviewStates(_ context.Context, status string) ([]ProjectPreviewState, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]ProjectPreviewState, 0)
	for _, st := range m.previewStates {
		if status != "" && st.Status != status {
			continue
		}
		out = append(out, st)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Project < out[j].Project })
	return out, nil
}

// ---------------------------------------------------------------------------
// publication_runtimes
// ---------------------------------------------------------------------------

// GetPublicationRuntime implements Store.
func (m *Memory) GetPublicationRuntime(_ context.Context, project string, publicNumber, deployNumber int) (PublicationRuntime, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	rt, ok := m.publicationRuntimes[publicationRuntimeKey{Project: project, PublicNumber: publicNumber, DeployNumber: deployNumber}]
	if !ok {
		return PublicationRuntime{}, ErrNotFound
	}
	return rt, nil
}

// UpsertPublicationRuntime implements Store. An existing row keeps is_active
// and created_at, mirroring the Postgres ON CONFLICT statement.
func (m *Memory) UpsertPublicationRuntime(_ context.Context, rt PublicationRuntime) error {
	if err := requireProject(rt.Project); err != nil {
		return err
	}
	rt = normalizePublicationRuntime(rt)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ensureRuntimeLocked()
	key := publicationRuntimeKey{Project: rt.Project, PublicNumber: rt.PublicNumber, DeployNumber: rt.DeployNumber}
	if existing, ok := m.publicationRuntimes[key]; ok {
		existing.StackID = rt.StackID
		existing.StackName = rt.StackName
		existing.Container = rt.Container
		existing.Image = rt.Image
		existing.ImageID = rt.ImageID
		existing.Status = rt.Status
		existing.UpdatedAt = rt.UpdatedAt
		m.publicationRuntimes[key] = existing
		return nil
	}
	m.publicationRuntimes[key] = rt
	return nil
}

// ListPublicationRuntimes implements Store (ordered by deploy number).
func (m *Memory) ListPublicationRuntimes(_ context.Context, project string) ([]PublicationRuntime, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]PublicationRuntime, 0)
	for _, rt := range m.publicationRuntimes {
		if rt.Project != project {
			continue
		}
		out = append(out, rt)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].DeployNumber == out[j].DeployNumber {
			return out[i].PublicNumber < out[j].PublicNumber
		}
		return out[i].DeployNumber < out[j].DeployNumber
	})
	return out, nil
}

// LatestActivePublicationRuntime implements Store.
func (m *Memory) LatestActivePublicationRuntime(_ context.Context, project string) (PublicationRuntime, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var (
		best  PublicationRuntime
		found bool
	)
	for _, rt := range m.publicationRuntimes {
		if rt.Project != project || rt.IsActive == 0 || rt.Status != "ready" {
			continue
		}
		if !found || rt.DeployNumber > best.DeployNumber ||
			(rt.DeployNumber == best.DeployNumber && rt.PublicNumber > best.PublicNumber) {
			best, found = rt, true
		}
	}
	if !found {
		return PublicationRuntime{}, ErrNotFound
	}
	return best, nil
}

// ActivatePublicationRuntime implements Store.
func (m *Memory) ActivatePublicationRuntime(_ context.Context, project string, publicNumber, deployNumber int, at time.Time) error {
	if err := requireProject(project); err != nil {
		return err
	}
	at = runtimeTime(at)
	key := publicationRuntimeKey{Project: project, PublicNumber: publicNumber, DeployNumber: deployNumber}
	m.mu.Lock()
	defer m.mu.Unlock()
	target, ok := m.publicationRuntimes[key]
	if !ok {
		return ErrNotFound
	}
	for k, rt := range m.publicationRuntimes {
		if rt.Project != project {
			continue
		}
		rt.IsActive = 0
		rt.UpdatedAt = at
		m.publicationRuntimes[k] = rt
	}
	target.IsActive = 1
	target.UpdatedAt = at
	m.publicationRuntimes[key] = target
	return nil
}

// DeletePublicationRuntime implements Store.
func (m *Memory) DeletePublicationRuntime(_ context.Context, project string, publicNumber, deployNumber int) error {
	if err := requireProject(project); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.publicationRuntimes, publicationRuntimeKey{Project: project, PublicNumber: publicNumber, DeployNumber: deployNumber})
	return nil
}

// ---------------------------------------------------------------------------
// stage_production_releases
// ---------------------------------------------------------------------------

// GetStageProductionRelease implements Store.
func (m *Memory) GetStageProductionRelease(_ context.Context, project string, publicationNumber int) (StageProductionRelease, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	rel, ok := m.stageReleases[stageReleaseKey{Project: project, PublicationNumber: publicationNumber}]
	if !ok {
		return StageProductionRelease{}, ErrNotFound
	}
	return rel, nil
}

// UpsertStageProductionRelease implements Store. An existing row keeps
// created_at, mirroring the Postgres ON CONFLICT statement (which updates the
// mutable fields including is_active from the payload).
func (m *Memory) UpsertStageProductionRelease(_ context.Context, rel StageProductionRelease) error {
	if err := requireProject(rel.Project); err != nil {
		return err
	}
	rel = normalizeStageProductionRelease(rel)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ensureRuntimeLocked()
	key := stageReleaseKey{Project: rel.Project, PublicationNumber: rel.PublicationNumber}
	if existing, ok := m.stageReleases[key]; ok {
		rel.CreatedAt = existing.CreatedAt
	}
	m.stageReleases[key] = rel
	return nil
}

// ListStageProductionReleases implements Store (newest publication first).
func (m *Memory) ListStageProductionReleases(_ context.Context, project string) ([]StageProductionRelease, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]StageProductionRelease, 0)
	for _, rel := range m.stageReleases {
		if rel.Project != project {
			continue
		}
		out = append(out, rel)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].PublicationNumber > out[j].PublicationNumber })
	return out, nil
}

// LatestActiveProductionRelease implements Store.
func (m *Memory) LatestActiveProductionRelease(_ context.Context, project string) (StageProductionRelease, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var (
		best  StageProductionRelease
		found bool
	)
	for _, rel := range m.stageReleases {
		if rel.Project != project || rel.IsActive == 0 || rel.Status != "ready" {
			continue
		}
		if !found || rel.PublicationNumber > best.PublicationNumber {
			best, found = rel, true
		}
	}
	if !found {
		return StageProductionRelease{}, ErrNotFound
	}
	return best, nil
}

// ActivateStageProductionRelease implements Store.
func (m *Memory) ActivateStageProductionRelease(_ context.Context, project string, publicationNumber int, at time.Time) error {
	if err := requireProject(project); err != nil {
		return err
	}
	at = runtimeTime(at)
	key := stageReleaseKey{Project: project, PublicationNumber: publicationNumber}
	m.mu.Lock()
	defer m.mu.Unlock()
	target, ok := m.stageReleases[key]
	if !ok {
		return ErrNotFound
	}
	for k, rel := range m.stageReleases {
		if rel.Project != project {
			continue
		}
		rel.IsActive = 0
		rel.UpdatedAt = at
		m.stageReleases[k] = rel
	}
	target.IsActive = 1
	target.UpdatedAt = at
	m.stageReleases[key] = target
	return nil
}

// UpsertActiveStageProductionRelease implements Store.
func (m *Memory) UpsertActiveStageProductionRelease(_ context.Context, rel StageProductionRelease) error {
	if err := requireProject(rel.Project); err != nil {
		return err
	}
	rel = normalizeStageProductionRelease(rel)
	rel.IsActive = 1
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ensureRuntimeLocked()
	for k, existing := range m.stageReleases {
		if existing.Project != rel.Project {
			continue
		}
		existing.IsActive = 0
		existing.UpdatedAt = rel.UpdatedAt
		m.stageReleases[k] = existing
	}
	key := stageReleaseKey{Project: rel.Project, PublicationNumber: rel.PublicationNumber}
	if existing, ok := m.stageReleases[key]; ok {
		rel.CreatedAt = existing.CreatedAt
	}
	m.stageReleases[key] = rel
	return nil
}

// ApplyProductionReleaseActivation implements Store: one atomic switch that
// deactivates the project's releases, stores rel as active/ready, reconciles
// publication_runtimes.is_active against rel.DeployNumber and updates the
// integration binding counters.
func (m *Memory) ApplyProductionReleaseActivation(_ context.Context, rel StageProductionRelease, integrationUpdatedAt string) error {
	if err := requireProject(rel.Project); err != nil {
		return err
	}
	rel = normalizeStageProductionRelease(rel)
	rel.IsActive = 1
	at := rel.UpdatedAt
	deploy := 0
	if rel.DeployNumber != nil {
		deploy = *rel.DeployNumber
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ensureRuntimeLocked()
	for k, existing := range m.stageReleases {
		if existing.Project != rel.Project {
			continue
		}
		existing.IsActive = 0
		existing.UpdatedAt = at
		m.stageReleases[k] = existing
	}
	key := stageReleaseKey{Project: rel.Project, PublicationNumber: rel.PublicationNumber}
	if existing, ok := m.stageReleases[key]; ok {
		rel.CreatedAt = existing.CreatedAt
	}
	m.stageReleases[key] = rel
	for k, rt := range m.publicationRuntimes {
		if rt.Project != rel.Project {
			continue
		}
		if rt.DeployNumber == deploy {
			rt.IsActive = 1
		} else {
			rt.IsActive = 0
		}
		rt.UpdatedAt = at
		m.publicationRuntimes[k] = rt
	}
	if integration, ok := m.integrations[rel.Project]; ok {
		integration.PublicNumber = rel.PublicNumber
		integration.ActiveDeploy = deploy
		integration.UpdatedAt = integrationUpdatedAt
		m.integrations[rel.Project] = integration
	}
	return nil
}

// DeactivateProductionRelease implements Store.
func (m *Memory) DeactivateProductionRelease(_ context.Context, project string, publicNumber, publicationNumber, deployNumber int, at time.Time) error {
	if err := requireProject(project); err != nil {
		return err
	}
	at = runtimeTime(at)
	key := stageReleaseKey{Project: project, PublicationNumber: publicationNumber}
	m.mu.Lock()
	defer m.mu.Unlock()
	rel, ok := m.stageReleases[key]
	if !ok || rel.PublicNumber != publicNumber {
		return ErrNotFound
	}
	rel.IsActive = 0
	rel.UpdatedAt = at
	m.stageReleases[key] = rel
	if deployNumber > 0 {
		rtKey := publicationRuntimeKey{Project: project, PublicNumber: publicNumber, DeployNumber: deployNumber}
		if rt, exists := m.publicationRuntimes[rtKey]; exists {
			rt.IsActive = 0
			rt.UpdatedAt = at
			m.publicationRuntimes[rtKey] = rt
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// project_member_terminals
// ---------------------------------------------------------------------------

// ListProjectMemberTerminals implements Store.
func (m *Memory) ListProjectMemberTerminals(_ context.Context, project string) ([]ProjectMemberTerminal, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]ProjectMemberTerminal, 0, len(m.memberTerminals[project]))
	for _, t := range m.memberTerminals[project] {
		out = append(out, t)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Username != out[j].Username {
			return out[i].Username < out[j].Username
		}
		return out[i].StackID < out[j].StackID
	})
	return out, nil
}

// UpsertProjectMemberTerminal implements Store.
func (m *Memory) UpsertProjectMemberTerminal(_ context.Context, t ProjectMemberTerminal) error {
	if err := requireProject(t.Project); err != nil {
		return err
	}
	if err := requireUsername(t.Username); err != nil {
		return err
	}
	t = normalizeProjectMemberTerminal(t)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ensureRuntimeLocked()
	byRow := m.memberTerminals[t.Project]
	if byRow == nil {
		byRow = map[string]ProjectMemberTerminal{}
		m.memberTerminals[t.Project] = byRow
	}
	byRow[memberTerminalKey(t.Username, t.StackID)] = t
	return nil
}

// DeleteProjectMemberTerminal implements Store: removes every terminal row of
// one username in the project (legacy cleanup helper).
func (m *Memory) DeleteProjectMemberTerminal(_ context.Context, project, username string) error {
	if err := requireProject(project); err != nil {
		return err
	}
	if err := requireUsername(username); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if byRow := m.memberTerminals[project]; byRow != nil {
		for key, t := range byRow {
			if t.Username == username {
				delete(byRow, key)
			}
		}
		if len(byRow) == 0 {
			delete(m.memberTerminals, project)
		}
	}
	return nil
}

// DeleteProjectMemberTerminalRow implements Store: removes one legacy
// (project, username, stack_id) row.
func (m *Memory) DeleteProjectMemberTerminalRow(_ context.Context, project, username, stackID string) error {
	if err := requireProject(project); err != nil {
		return err
	}
	if err := requireUsername(username); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if byRow := m.memberTerminals[project]; byRow != nil {
		delete(byRow, memberTerminalKey(username, stackID))
		if len(byRow) == 0 {
			delete(m.memberTerminals, project)
		}
	}
	return nil
}

// DeleteProjectMemberTerminalsForStack implements Store.
func (m *Memory) DeleteProjectMemberTerminalsForStack(_ context.Context, project, stackID string) error {
	if err := requireProject(project); err != nil {
		return err
	}
	if stackID == "" {
		return fmt.Errorf("%w: stack_id is required", ErrInvalid)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	byRow := m.memberTerminals[project]
	for key, t := range byRow {
		if t.StackID == stackID {
			delete(byRow, key)
		}
	}
	if len(byRow) == 0 {
		delete(m.memberTerminals, project)
	}
	return nil
}

// ReplaceProjectMemberTerminals implements Store. Validation runs before the
// map swap so an invalid set leaves the previous terminals untouched.
func (m *Memory) ReplaceProjectMemberTerminals(_ context.Context, project string, rows []ProjectMemberTerminal, at time.Time) error {
	normalized, err := normalizeProjectMemberTerminals(project, rows, at)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ensureRuntimeLocked()
	byRow := make(map[string]ProjectMemberTerminal, len(normalized))
	for _, row := range normalized {
		byRow[memberTerminalKey(row.Username, row.StackID)] = row
	}
	m.memberTerminals[project] = byRow
	return nil
}
