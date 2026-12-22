// Package state is the executor's durable state, deliberately not SQLite.
//
// The reference implementation keeps four tables in deployments.db. This
// migration keeps the same records but stores them in one JSON document that
// is written atomically with mode 0600. The document is the offline fallback
// described in the ADR; production is expected to move the same interface to
// the shared Postgres schema (see MIGRATION.md). Nothing else in the executor
// touches storage directly.
package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
)

// Deployment statuses observed on the wire.
const (
	StatusRunning  = "running"
	StatusFailed   = "failed"
	StatusInactive = "inactive"
)

// Snapshot statuses.
const (
	SnapshotCapturing = "capturing"
	SnapshotReady     = "ready"
	SnapshotFailed    = "failed"
)

// Deployment mirrors the deployments table.
type Deployment struct {
	DeploymentID    string          `json:"deployment_id"`
	ProjectSlug     string          `json:"project_slug"`
	Environment     string          `json:"environment"`
	BuildJobID      string          `json:"build_job_id"`
	PlanDigest      string          `json:"plan_digest"`
	BuildPlanDigest string          `json:"build_plan_digest"`
	ConfigRevision  int             `json:"config_revision"`
	ConfigDigest    string          `json:"config_digest"`
	ToolchainDigest string          `json:"toolchain_digest"`
	ArchiveSHA256   string          `json:"archive_sha256"`
	VariablesDigest string          `json:"variables_digest"`
	Status          string          `json:"status"`
	Services        json.RawMessage `json:"services"`
	Routes          json.RawMessage `json:"routes"`
	Error           json.RawMessage `json:"error"`
	SnapshotID      string          `json:"snapshot_id"`
	CreatedAt       int64           `json:"created_at"`
	UpdatedAt       int64           `json:"updated_at"`
}

// RuntimeState mirrors runtime_states, keyed by project+environment.
type RuntimeState struct {
	ProjectSlug              string `json:"project_slug"`
	Environment              string `json:"environment"`
	DeploymentID             string `json:"deployment_id"`
	Status                   string `json:"status"`
	ConfigRevision           int    `json:"config_revision"`
	ConfigDigest             string `json:"config_digest"`
	ToolchainDigest          string `json:"toolchain_digest"`
	BuildEnvironmentDigest   string `json:"build_environment_digest"`
	RuntimeEnvironmentDigest string `json:"runtime_environment_digest"`
	EnvironmentDigest        string `json:"environment_digest"`
	BuildJobID               string `json:"build_job_id"`
	VariableNamesJSON        string `json:"variable_names_json"`
	UpdatedAt                int64  `json:"updated_at"`
}

// ComposeSnapshot mirrors compose_snapshots.
type ComposeSnapshot struct {
	SnapshotID     string `json:"snapshot_id"`
	ProjectSlug    string `json:"project_slug"`
	SourceDigest   string `json:"source_digest"`
	SnapshotDigest string `json:"snapshot_digest"`
	SourceCommit   string `json:"source_commit"`
	EdgeService    string `json:"edge_service"`
	EdgePort       int    `json:"edge_port"`
	ManifestJSON   string `json:"manifest_json"`
	Status         string `json:"status"`
	CreatedAt      int64  `json:"created_at"`
}

// Promotion mirrors deployment_promotions.
type Promotion struct {
	DeploymentID            string `json:"deployment_id"`
	ProjectSlug             string `json:"project_slug"`
	FromEnvironment         string `json:"from_environment"`
	ToEnvironment           string `json:"to_environment"`
	SnapshotID              string `json:"snapshot_id"`
	ContainerIdentityDigest string `json:"container_identity_digest"`
	PromotedAt              int64  `json:"promoted_at"`
}

type document struct {
	Version       int                        `json:"version"`
	Deployments   map[string]Deployment      `json:"deployments"`
	RuntimeStates map[string]RuntimeState    `json:"runtime_states"`
	Snapshots     map[string]ComposeSnapshot `json:"snapshots"`
	Promotions    []Promotion                `json:"promotions"`
}

// Store is the only state type the executor sees.
type Store struct {
	mu   sync.Mutex
	path string
	doc  document
}

// Open loads (or initialises) the state document at path.
func Open(path string) (*Store, error) {
	store := &Store{path: path}
	store.doc = emptyDocument()
	if path == "" {
		return store, nil
	}
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return store, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read state: %w", err)
	}
	if len(raw) == 0 {
		return store, nil
	}
	var doc document
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("decode state: %w", err)
	}
	if doc.Deployments == nil {
		doc.Deployments = map[string]Deployment{}
	}
	if doc.RuntimeStates == nil {
		doc.RuntimeStates = map[string]RuntimeState{}
	}
	if doc.Snapshots == nil {
		doc.Snapshots = map[string]ComposeSnapshot{}
	}
	store.doc = doc
	return store, nil
}

// NewMemory builds a non-persistent store for tests and dry runs.
func NewMemory() *Store {
	return &Store{doc: emptyDocument()}
}

func emptyDocument() document {
	return document{
		Version:       1,
		Deployments:   map[string]Deployment{},
		RuntimeStates: map[string]RuntimeState{},
		Snapshots:     map[string]ComposeSnapshot{},
	}
}

func runtimeKey(project, environment string) string {
	return project + "\x00" + environment
}

func (s *Store) saveLocked() error {
	if s.path == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return fmt.Errorf("create state dir: %w", err)
	}
	raw, err := json.Marshal(s.doc)
	if err != nil {
		return fmt.Errorf("encode state: %w", err)
	}
	temporary := s.path + ".tmp"
	if err := os.WriteFile(temporary, raw, 0o600); err != nil {
		return fmt.Errorf("write state: %w", err)
	}
	if err := os.Rename(temporary, s.path); err != nil {
		return fmt.Errorf("replace state: %w", err)
	}
	return os.Chmod(s.path, 0o600)
}

// GetDeployment returns a copy of one deployment.
func (s *Store) GetDeployment(id string) (Deployment, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	value, ok := s.doc.Deployments[id]
	return value, ok
}

// PutDeployment inserts or replaces a deployment.
func (s *Store) PutDeployment(value Deployment) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.doc.Deployments[value.DeploymentID] = value
	return s.saveLocked()
}

// DeleteDeployment removes a deployment.
func (s *Store) DeleteDeployment(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.doc.Deployments, id)
	return s.saveLocked()
}

// ListDeployments returns copies sorted by deployment id.
func (s *Store) ListDeployments() []Deployment {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Deployment, 0, len(s.doc.Deployments))
	for _, value := range s.doc.Deployments {
		out = append(out, value)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].DeploymentID < out[j].DeploymentID })
	return out
}

// CountByStatus powers GET /health.
func (s *Store) CountByStatus() map[string]int {
	s.mu.Lock()
	defer s.mu.Unlock()
	counts := map[string]int{}
	for _, value := range s.doc.Deployments {
		counts[value.Status]++
	}
	return counts
}

// RunningBySnapshot lists running deployments that use a snapshot.
func (s *Store) RunningBySnapshot(snapshotID string) []Deployment {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []Deployment{}
	for _, value := range s.doc.Deployments {
		if value.SnapshotID == snapshotID && value.Status == StatusRunning {
			out = append(out, value)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].DeploymentID < out[j].DeploymentID })
	return out
}

// GetRuntimeState returns the state for project+environment.
func (s *Store) GetRuntimeState(project, environment string) (RuntimeState, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	value, ok := s.doc.RuntimeStates[runtimeKey(project, environment)]
	return value, ok
}

// GetRuntimeStateByDeployment returns the state row that points at a deployment.
func (s *Store) GetRuntimeStateByDeployment(deploymentID string) (RuntimeState, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, value := range s.doc.RuntimeStates {
		if value.DeploymentID == deploymentID {
			return value, true
		}
	}
	return RuntimeState{}, false
}

// PutRuntimeState upserts by project+environment.
func (s *Store) PutRuntimeState(value RuntimeState) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.doc.RuntimeStates[runtimeKey(value.ProjectSlug, value.Environment)] = value
	return s.saveLocked()
}

// SetRuntimeStateStatus updates the status of every row bound to a deployment.
func (s *Store) SetRuntimeStateStatus(deploymentID, status string, updatedAt int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for key, value := range s.doc.RuntimeStates {
		if value.DeploymentID == deploymentID {
			value.Status = status
			value.UpdatedAt = updatedAt
			s.doc.RuntimeStates[key] = value
		}
	}
	return s.saveLocked()
}

// SetRuntimeStateEnvironmentStatus updates one project+environment row.
func (s *Store) SetRuntimeStateEnvironmentStatus(project, environment, status string, updatedAt int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := runtimeKey(project, environment)
	if value, ok := s.doc.RuntimeStates[key]; ok {
		value.Status = status
		value.UpdatedAt = updatedAt
		s.doc.RuntimeStates[key] = value
	}
	return s.saveLocked()
}

// DeleteRuntimeStateByDeployment removes rows bound to a deployment.
func (s *Store) DeleteRuntimeStateByDeployment(deploymentID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for key, value := range s.doc.RuntimeStates {
		if value.DeploymentID == deploymentID {
			delete(s.doc.RuntimeStates, key)
		}
	}
	return s.saveLocked()
}

// GetSnapshot returns one compose snapshot record.
func (s *Store) GetSnapshot(id string) (ComposeSnapshot, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	value, ok := s.doc.Snapshots[id]
	return value, ok
}

// PutSnapshot inserts or replaces a snapshot record.
func (s *Store) PutSnapshot(value ComposeSnapshot) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.doc.Snapshots[value.SnapshotID] = value
	return s.saveLocked()
}

// DeleteSnapshot removes a snapshot record.
func (s *Store) DeleteSnapshot(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.doc.Snapshots, id)
	return s.saveLocked()
}

// SnapshotsByStatus lists snapshot records with a given status.
func (s *Store) SnapshotsByStatus(status string) []ComposeSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []ComposeSnapshot{}
	for _, value := range s.doc.Snapshots {
		if value.Status == status {
			out = append(out, value)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].SnapshotID < out[j].SnapshotID })
	return out
}

// AddPromotion appends an immutable promotion record.
func (s *Store) AddPromotion(value Promotion) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.doc.Promotions = append(s.doc.Promotions, value)
	return s.saveLocked()
}

// Promotions returns a copy of the promotion log.
func (s *Store) Promotions() []Promotion {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Promotion(nil), s.doc.Promotions...)
}

// ProjectsWithSnapshots is used by preview-snapshot recovery.
func (s *Store) ProjectsWithSnapshots() map[string]bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	projects := map[string]bool{}
	for _, value := range s.doc.Snapshots {
		if value.ProjectSlug != "" {
			projects[value.ProjectSlug] = true
		}
	}
	return projects
}
