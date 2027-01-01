package state

import (
	"context"
	"sort"
	"strings"
	"sync"
)

// Memory is an in-process store for tests and local development. It is
// authoritative only inside the process and never persists anything.
type Memory struct {
	mu           sync.RWMutex
	nextID       int64
	deployments  []Deployment
	integrations map[string]Integration

	// Project runtime state (sql/0003_project_runtime_state.sql).
	baseStates          map[string]ProjectBaseState
	baseRevisions       map[string]map[int]ProjectBaseRevision
	previewStates       map[string]ProjectPreviewState
	publicationRuntimes map[publicationRuntimeKey]PublicationRuntime
	stageReleases       map[stageReleaseKey]StageProductionRelease
	memberTerminals     map[string]map[string]ProjectMemberTerminal
}

// NewMemory builds an empty in-memory store.
func NewMemory() *Memory {
	return &Memory{
		nextID:              1,
		integrations:        map[string]Integration{},
		baseStates:          map[string]ProjectBaseState{},
		baseRevisions:       map[string]map[int]ProjectBaseRevision{},
		previewStates:       map[string]ProjectPreviewState{},
		publicationRuntimes: map[publicationRuntimeKey]PublicationRuntime{},
		stageReleases:       map[stageReleaseKey]StageProductionRelease{},
		memberTerminals:     map[string]map[string]ProjectMemberTerminal{},
	}
}

// SeedIntegration inserts a binding (test helper).
func (m *Memory) SeedIntegration(i Integration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.integrations[i.Project] = i
}

// Mode implements Store.
func (m *Memory) Mode() string { return "memory" }

// Authoritative implements Store.
func (m *Memory) Authoritative() bool { return false }

// Ping implements Store.
func (m *Memory) Ping(context.Context) error { return nil }

// ListDeployments implements Store.
func (m *Memory) ListDeployments(_ context.Context, project string, limit int) ([]Deployment, error) {
	limit = ClampLimit(limit)
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]Deployment, 0, limit)
	for i := len(m.deployments) - 1; i >= 0 && len(out) < limit; i-- {
		d := m.deployments[i]
		if project != "" && d.Project != project {
			continue
		}
		out = append(out, d)
	}
	return out, nil
}

// GetIntegration implements Store.
func (m *Memory) GetIntegration(_ context.Context, project string) (Integration, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	i, ok := m.integrations[project]
	if !ok {
		return Integration{}, ErrNotFound
	}
	return i, nil
}

// AppendDeployment implements Store.
func (m *Memory) AppendDeployment(_ context.Context, d Deployment) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	d.ID = m.nextID
	m.nextID++
	if d.CreatedAt == "" {
		d.CreatedAt = Now()
	}
	m.deployments = append(m.deployments, d)
	return d.ID, nil
}

// Close implements Store.
func (m *Memory) Close() error { return nil }

// SeedDeployments replaces the audit slice (test helper).
func (m *Memory) SeedDeployments(rows []Deployment) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.deployments = append([]Deployment(nil), rows...)
	sort.Slice(m.deployments, func(i, j int) bool { return m.deployments[i].ID < m.deployments[j].ID })
	for _, d := range rows {
		if d.ID >= m.nextID {
			m.nextID = d.ID + 1
		}
	}
}

// Projects lists known integration projects (test helper).
func (m *Memory) Projects() []string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]string, 0, len(m.integrations))
	for k := range m.integrations {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// IsUnknownProject reports whether a project was never seeded (test helper).
func (m *Memory) IsUnknownProject(p string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	_, ok := m.integrations[strings.TrimSpace(p)]
	return !ok
}
