package state

import (
	"context"
	"time"
)

// JSONL is an audit-only sink and is not a source of truth. The project
// runtime tables from sql/0003_project_runtime_state.sql have no JSONL
// representation, so every method answers ErrUnsupported. Handlers classify
// that error as HTTP 503 (never a fabricated success or configured:false).

// GetProjectBaseState implements Store by refusing the operation.
func (j *JSONL) GetProjectBaseState(context.Context, string) (ProjectBaseState, error) {
	return ProjectBaseState{}, ErrUnsupported
}

// EnsureProjectBaseState implements Store by refusing the operation.
func (j *JSONL) EnsureProjectBaseState(context.Context, ProjectBaseState) (ProjectBaseState, bool, error) {
	return ProjectBaseState{}, false, ErrUnsupported
}

// UpsertProjectBaseState implements Store by refusing the operation.
func (j *JSONL) UpsertProjectBaseState(context.Context, ProjectBaseState) error {
	return ErrUnsupported
}

// SaveProjectBaseSnapshot implements Store by refusing the operation.
func (j *JSONL) SaveProjectBaseSnapshot(context.Context, ProjectBaseRevision, ProjectBaseState) error {
	return ErrUnsupported
}

// DeleteProjectBase implements Store by refusing the operation.
func (j *JSONL) DeleteProjectBase(context.Context, string) error {
	return ErrUnsupported
}

// GetProjectBaseRevision implements Store by refusing the operation.
func (j *JSONL) GetProjectBaseRevision(context.Context, string, int) (ProjectBaseRevision, error) {
	return ProjectBaseRevision{}, ErrUnsupported
}

// ListProjectBaseRevisions implements Store by refusing the operation.
func (j *JSONL) ListProjectBaseRevisions(context.Context, string, int) ([]ProjectBaseRevision, error) {
	return nil, ErrUnsupported
}

// InsertProjectBaseRevision implements Store by refusing the operation.
func (j *JSONL) InsertProjectBaseRevision(context.Context, ProjectBaseRevision) error {
	return ErrUnsupported
}

// GetProjectPreviewState implements Store by refusing the operation.
func (j *JSONL) GetProjectPreviewState(context.Context, string) (ProjectPreviewState, error) {
	return ProjectPreviewState{}, ErrUnsupported
}

// UpsertProjectPreviewState implements Store by refusing the operation.
func (j *JSONL) UpsertProjectPreviewState(context.Context, ProjectPreviewState) error {
	return ErrUnsupported
}

// UpdateProjectPreviewState implements Store by refusing the operation.
func (j *JSONL) UpdateProjectPreviewState(context.Context, ProjectPreviewUpdate) error {
	return ErrUnsupported
}

// ListProjectPreviewStates implements Store by refusing the operation.
func (j *JSONL) ListProjectPreviewStates(context.Context, string) ([]ProjectPreviewState, error) {
	return nil, ErrUnsupported
}

// GetPublicationRuntime implements Store by refusing the operation.
func (j *JSONL) GetPublicationRuntime(context.Context, string, int, int) (PublicationRuntime, error) {
	return PublicationRuntime{}, ErrUnsupported
}

// UpsertPublicationRuntime implements Store by refusing the operation.
func (j *JSONL) UpsertPublicationRuntime(context.Context, PublicationRuntime) error {
	return ErrUnsupported
}

// ListPublicationRuntimes implements Store by refusing the operation.
func (j *JSONL) ListPublicationRuntimes(context.Context, string) ([]PublicationRuntime, error) {
	return nil, ErrUnsupported
}

// LatestActivePublicationRuntime implements Store by refusing the operation.
func (j *JSONL) LatestActivePublicationRuntime(context.Context, string) (PublicationRuntime, error) {
	return PublicationRuntime{}, ErrUnsupported
}

// ActivatePublicationRuntime implements Store by refusing the operation.
func (j *JSONL) ActivatePublicationRuntime(context.Context, string, int, int, time.Time) error {
	return ErrUnsupported
}

// DeletePublicationRuntime implements Store by refusing the operation.
func (j *JSONL) DeletePublicationRuntime(context.Context, string, int, int) error {
	return ErrUnsupported
}

// GetStageProductionRelease implements Store by refusing the operation.
func (j *JSONL) GetStageProductionRelease(context.Context, string, int) (StageProductionRelease, error) {
	return StageProductionRelease{}, ErrUnsupported
}

// UpsertStageProductionRelease implements Store by refusing the operation.
func (j *JSONL) UpsertStageProductionRelease(context.Context, StageProductionRelease) error {
	return ErrUnsupported
}

// ListStageProductionReleases implements Store by refusing the operation.
func (j *JSONL) ListStageProductionReleases(context.Context, string) ([]StageProductionRelease, error) {
	return nil, ErrUnsupported
}

// LatestActiveProductionRelease implements Store by refusing the operation.
func (j *JSONL) LatestActiveProductionRelease(context.Context, string) (StageProductionRelease, error) {
	return StageProductionRelease{}, ErrUnsupported
}

// ActivateStageProductionRelease implements Store by refusing the operation.
func (j *JSONL) ActivateStageProductionRelease(context.Context, string, int, time.Time) error {
	return ErrUnsupported
}

// UpsertActiveStageProductionRelease implements Store by refusing the operation.
func (j *JSONL) UpsertActiveStageProductionRelease(context.Context, StageProductionRelease) error {
	return ErrUnsupported
}

// ApplyProductionReleaseActivation implements Store by refusing the operation.
func (j *JSONL) ApplyProductionReleaseActivation(context.Context, StageProductionRelease, string) error {
	return ErrUnsupported
}

// DeactivateProductionRelease implements Store by refusing the operation.
func (j *JSONL) DeactivateProductionRelease(context.Context, string, int, int, int, time.Time) error {
	return ErrUnsupported
}

// ListProjectMemberTerminals implements Store by refusing the operation.
func (j *JSONL) ListProjectMemberTerminals(context.Context, string) ([]ProjectMemberTerminal, error) {
	return nil, ErrUnsupported
}

// UpsertProjectMemberTerminal implements Store by refusing the operation.
func (j *JSONL) UpsertProjectMemberTerminal(context.Context, ProjectMemberTerminal) error {
	return ErrUnsupported
}

// DeleteProjectMemberTerminal implements Store by refusing the operation.
func (j *JSONL) DeleteProjectMemberTerminal(context.Context, string, string) error {
	return ErrUnsupported
}

// DeleteProjectMemberTerminalRow implements Store by refusing the operation.
func (j *JSONL) DeleteProjectMemberTerminalRow(context.Context, string, string, string) error {
	return ErrUnsupported
}

// DeleteProjectMemberTerminalsForStack implements Store by refusing the operation.
func (j *JSONL) DeleteProjectMemberTerminalsForStack(context.Context, string, string) error {
	return ErrUnsupported
}

// ReplaceProjectMemberTerminals implements Store by refusing the operation.
func (j *JSONL) ReplaceProjectMemberTerminals(context.Context, string, []ProjectMemberTerminal, time.Time) error {
	return ErrUnsupported
}
