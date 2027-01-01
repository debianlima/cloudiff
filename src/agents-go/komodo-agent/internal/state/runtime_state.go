package state

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Errors returned by the project runtime state surface.
var (
	// ErrConflict is returned when a write violates a primary key (for
	// example a duplicated project_base_revisions row or terminal username).
	ErrConflict = errors.New("state: conflict")
	// ErrInvalid is returned when a key or payload is incomplete.
	ErrInvalid = errors.New("state: invalid argument")
)

// ProjectBaseState mirrors one row of cloudiff_executor.project_base_state
// (sql/0003_project_runtime_state.sql).
type ProjectBaseState struct {
	Project            string `json:"project"`
	PublicNumber       int    `json:"public_number"`
	WorkspaceContainer string `json:"workspace_container"`
	CurrentRevision    int    `json:"current_revision"`
	CurrentImage       string `json:"current_image"`
	CurrentImageID     string `json:"current_image_id"`
	RuntimeTemplate    string `json:"runtime_template"`
	PHPVersion         string `json:"php_version"`
	UpdatedAt          string `json:"updated_at"`
	UpdatedBy          string `json:"updated_by"`
}

// ProjectBaseRevision mirrors one row of
// cloudiff_executor.project_base_revisions.
type ProjectBaseRevision struct {
	Project         string `json:"project"`
	Revision        int    `json:"revision"`
	Image           string `json:"image"`
	ImageID         string `json:"image_id"`
	RuntimeTemplate string `json:"runtime_template"`
	PHPVersion      string `json:"php_version"`
	CreatedAt       string `json:"created_at"`
	CreatedBy       string `json:"created_by"`
}

// ProjectPreviewState mirrors one row of
// cloudiff_executor.project_preview_state (v143 + v144 columns).
type ProjectPreviewState struct {
	Project             string `json:"project"`
	PublicNumber        int    `json:"public_number"`
	Generation          int    `json:"generation"`
	Container           string `json:"container"`
	SourceImage         string `json:"source_image"`
	SourceImageID       string `json:"source_image_id"`
	StartupJSON         string `json:"startup_json"`
	WorkspacePath       string `json:"workspace_path"`
	Status              string `json:"status"`
	GitSyncStatus       string `json:"git_sync_status"`
	GitSyncMessage      string `json:"git_sync_message"`
	GitHead             string `json:"git_head"`
	EnvironmentRevision int    `json:"environment_revision"`
	EnvironmentDigest   string `json:"environment_digest"`
	UpdatedAt           string `json:"updated_at"`
	UpdatedBy           string `json:"updated_by"`
	StackID             string `json:"stack_id"`
	StackName           string `json:"stack_name"`
	GitBranch           string `json:"git_branch"`
}

// ProjectPreviewUpdate is the subset of project_preview_state written by the
// incremental preview routes. An empty GitBranch leaves the stored branch
// unchanged; an empty UpdatedAt is filled with Now().
type ProjectPreviewUpdate struct {
	Project             string `json:"project"`
	Status              string `json:"status"`
	GitSyncStatus       string `json:"git_sync_status"`
	GitSyncMessage      string `json:"git_sync_message"`
	GitHead             string `json:"git_head"`
	GitBranch           string `json:"git_branch"`
	EnvironmentRevision int    `json:"environment_revision"`
	EnvironmentDigest   string `json:"environment_digest"`
	UpdatedAt           string `json:"updated_at"`
	UpdatedBy           string `json:"updated_by"`
}

// PublicationRuntime mirrors one row of
// cloudiff_executor.publication_runtimes. IsActive follows the legacy integer
// flag (0/1) used by the schema.
type PublicationRuntime struct {
	Project      string    `json:"project"`
	PublicNumber int       `json:"public_number"`
	DeployNumber int       `json:"deploy_number"`
	StackID      string    `json:"stack_id"`
	StackName    string    `json:"stack_name"`
	Container    string    `json:"container"`
	Image        string    `json:"image"`
	ImageID      string    `json:"image_id"`
	Status       string    `json:"status"`
	IsActive     int       `json:"is_active"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
}

// StageProductionRelease mirrors one row of
// cloudiff_executor.stage_production_releases. CandidateNumber and
// DeployNumber are nullable in the migration, hence pointers.
// EnvironmentRevision, EnvironmentDigest and CreatedBy are added by
// sql/0004_publication_release_environment.sql (v144 effective handler).
type StageProductionRelease struct {
	Project             string    `json:"project"`
	PublicNumber        int       `json:"public_number"`
	PublicationNumber   int       `json:"publication_number"`
	CandidateNumber     *int      `json:"candidate_number"`
	DeployNumber        *int      `json:"deploy_number"`
	Image               string    `json:"image"`
	ImageID             string    `json:"image_id"`
	Container           string    `json:"container"`
	Status              string    `json:"status"`
	IsActive            int       `json:"is_active"`
	EnvironmentRevision int       `json:"environment_revision"`
	EnvironmentDigest   string    `json:"environment_digest"`
	CreatedBy           string    `json:"created_by"`
	CreatedAt           time.Time `json:"created_at"`
	UpdatedAt           time.Time `json:"updated_at"`
}

// ProjectMemberTerminal mirrors one row of
// cloudiff_executor.project_member_terminals (sql/0004: primary key project,
// username, stack_id, plus the legacy terminal descriptor columns).
type ProjectMemberTerminal struct {
	Project    string    `json:"project"`
	Username   string    `json:"username"`
	StackID    string    `json:"stack_id"`
	Terminal   string    `json:"terminal"`
	TargetJSON string    `json:"target_json"`
	UpdatedAt  time.Time `json:"updated_at"`
}

// ProjectRuntimeStore is the transactional surface for the six tables added by
// sql/0003_project_runtime_state.sql. Every compound write (Save*,
// Activate*, UpsertActive*, Deactivate*, Replace*) runs in a single
// database/sql transaction in Postgres and under one lock in Memory. JSONL is
// not authoritative and answers ErrUnsupported for every method, which the API
// maps to HTTP 503.
type ProjectRuntimeStore interface {
	// project_base_state
	GetProjectBaseState(ctx context.Context, project string) (ProjectBaseState, error)
	EnsureProjectBaseState(ctx context.Context, st ProjectBaseState) (ProjectBaseState, bool, error)
	UpsertProjectBaseState(ctx context.Context, st ProjectBaseState) error
	SaveProjectBaseSnapshot(ctx context.Context, rev ProjectBaseRevision, st ProjectBaseState) error
	DeleteProjectBase(ctx context.Context, project string) error

	// project_base_revisions
	GetProjectBaseRevision(ctx context.Context, project string, revision int) (ProjectBaseRevision, error)
	ListProjectBaseRevisions(ctx context.Context, project string, limit int) ([]ProjectBaseRevision, error)
	InsertProjectBaseRevision(ctx context.Context, rev ProjectBaseRevision) error

	// project_preview_state
	GetProjectPreviewState(ctx context.Context, project string) (ProjectPreviewState, error)
	UpsertProjectPreviewState(ctx context.Context, st ProjectPreviewState) error
	UpdateProjectPreviewState(ctx context.Context, u ProjectPreviewUpdate) error
	ListProjectPreviewStates(ctx context.Context, status string) ([]ProjectPreviewState, error)

	// publication_runtimes
	GetPublicationRuntime(ctx context.Context, project string, publicNumber, deployNumber int) (PublicationRuntime, error)
	UpsertPublicationRuntime(ctx context.Context, rt PublicationRuntime) error
	ListPublicationRuntimes(ctx context.Context, project string) ([]PublicationRuntime, error)
	LatestActivePublicationRuntime(ctx context.Context, project string) (PublicationRuntime, error)
	ActivatePublicationRuntime(ctx context.Context, project string, publicNumber, deployNumber int, at time.Time) error
	DeletePublicationRuntime(ctx context.Context, project string, publicNumber, deployNumber int) error

	// stage_production_releases
	GetStageProductionRelease(ctx context.Context, project string, publicationNumber int) (StageProductionRelease, error)
	UpsertStageProductionRelease(ctx context.Context, rel StageProductionRelease) error
	ListStageProductionReleases(ctx context.Context, project string) ([]StageProductionRelease, error)
	LatestActiveProductionRelease(ctx context.Context, project string) (StageProductionRelease, error)
	ActivateStageProductionRelease(ctx context.Context, project string, publicationNumber int, at time.Time) error
	UpsertActiveStageProductionRelease(ctx context.Context, rel StageProductionRelease) error
	// ApplyProductionReleaseActivation atomically applies the v144 release
	// switch: deactivate the project's releases, upsert rel as the active
	// ready release, reconcile publication_runtimes.is_active against
	// rel.DeployNumber and update integrations.public_number/active_deploy/
	// updated_at. The four statements share one transaction.
	ApplyProductionReleaseActivation(ctx context.Context, rel StageProductionRelease, integrationUpdatedAt string) error
	DeactivateProductionRelease(ctx context.Context, project string, publicNumber, publicationNumber, deployNumber int, at time.Time) error

	// project_member_terminals
	ListProjectMemberTerminals(ctx context.Context, project string) ([]ProjectMemberTerminal, error)
	UpsertProjectMemberTerminal(ctx context.Context, t ProjectMemberTerminal) error
	DeleteProjectMemberTerminal(ctx context.Context, project, username string) error
	DeleteProjectMemberTerminalRow(ctx context.Context, project, username, stackID string) error
	DeleteProjectMemberTerminalsForStack(ctx context.Context, project, stackID string) error
	ReplaceProjectMemberTerminals(ctx context.Context, project string, rows []ProjectMemberTerminal, at time.Time) error
}

// Ensure every backend implements the full Store surface.
var (
	_ Store = (*Postgres)(nil)
	_ Store = (*Memory)(nil)
	_ Store = (*JSONL)(nil)
)

func requireProject(project string) error {
	if strings.TrimSpace(project) == "" {
		return fmt.Errorf("%w: project is required", ErrInvalid)
	}
	return nil
}

func requireUsername(username string) error {
	if strings.TrimSpace(username) == "" {
		return fmt.Errorf("%w: username is required", ErrInvalid)
	}
	return nil
}

func activeFlag(v int) int {
	if v != 0 {
		return 1
	}
	return 0
}

func runtimeTime(at time.Time) time.Time {
	if at.IsZero() {
		return time.Now().UTC()
	}
	return at
}

func normalizeProjectBaseRevision(rev ProjectBaseRevision) error {
	if err := requireProject(rev.Project); err != nil {
		return err
	}
	if rev.Revision < 1 {
		return fmt.Errorf("%w: revision must be >= 1", ErrInvalid)
	}
	return nil
}

func normalizeProjectPreviewState(st ProjectPreviewState) ProjectPreviewState {
	if st.Generation <= 0 {
		st.Generation = 1
	}
	if st.StartupJSON == "" {
		st.StartupJSON = "{}"
	}
	if st.GitSyncStatus == "" {
		st.GitSyncStatus = "unknown"
	}
	return st
}

func normalizeProjectPreviewUpdate(u ProjectPreviewUpdate) ProjectPreviewUpdate {
	if u.UpdatedAt == "" {
		u.UpdatedAt = Now()
	}
	return u
}

func normalizePublicationRuntime(rt PublicationRuntime) PublicationRuntime {
	rt.IsActive = activeFlag(rt.IsActive)
	switch {
	case rt.CreatedAt.IsZero() && rt.UpdatedAt.IsZero():
		now := time.Now().UTC()
		rt.CreatedAt, rt.UpdatedAt = now, now
	case rt.CreatedAt.IsZero():
		rt.CreatedAt = rt.UpdatedAt
	case rt.UpdatedAt.IsZero():
		rt.UpdatedAt = rt.CreatedAt
	}
	return rt
}

func normalizeStageProductionRelease(rel StageProductionRelease) StageProductionRelease {
	rel.IsActive = activeFlag(rel.IsActive)
	switch {
	case rel.CreatedAt.IsZero() && rel.UpdatedAt.IsZero():
		now := time.Now().UTC()
		rel.CreatedAt, rel.UpdatedAt = now, now
	case rel.CreatedAt.IsZero():
		rel.CreatedAt = rel.UpdatedAt
	case rel.UpdatedAt.IsZero():
		rel.UpdatedAt = rel.CreatedAt
	}
	return rel
}

func normalizeProjectMemberTerminal(t ProjectMemberTerminal) ProjectMemberTerminal {
	t.UpdatedAt = runtimeTime(t.UpdatedAt)
	if t.TargetJSON == "" {
		t.TargetJSON = "{}"
	}
	return t
}

// memberTerminalKey identifies one legacy row: project + username + stack_id.
func memberTerminalKey(username, stackID string) string {
	return username + "\x00" + stackID
}

// normalizeProjectMemberTerminals validates a full replacement set: every row
// belongs to project, has a username, and (username, stack_id) pairs are
// unique (the 0004 primary key is project + username + stack_id).
func normalizeProjectMemberTerminals(project string, rows []ProjectMemberTerminal, at time.Time) ([]ProjectMemberTerminal, error) {
	if err := requireProject(project); err != nil {
		return nil, err
	}
	at = runtimeTime(at)
	out := make([]ProjectMemberTerminal, 0, len(rows))
	seen := make(map[string]struct{}, len(rows))
	for _, row := range rows {
		if row.Project != "" && row.Project != project {
			return nil, fmt.Errorf("%w: terminal row project %q does not match %q", ErrInvalid, row.Project, project)
		}
		if err := requireUsername(row.Username); err != nil {
			return nil, err
		}
		key := memberTerminalKey(row.Username, row.StackID)
		if _, dup := seen[key]; dup {
			return nil, fmt.Errorf("%w: duplicate terminal %q on stack %q", ErrConflict, row.Username, row.StackID)
		}
		seen[key] = struct{}{}
		row.Project = project
		if row.UpdatedAt.IsZero() {
			row.UpdatedAt = at
		}
		if row.TargetJSON == "" {
			row.TargetJSON = "{}"
		}
		out = append(out, row)
	}
	return out, nil
}
