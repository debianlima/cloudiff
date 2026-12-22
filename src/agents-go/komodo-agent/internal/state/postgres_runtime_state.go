package state

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

const (
	projectBaseStateColumns = `project, public_number, workspace_container, current_revision,
		current_image, current_image_id, runtime_template, php_version, updated_at, updated_by`
	projectBaseRevisionColumns = `project, revision, image, image_id, runtime_template,
		php_version, created_at, created_by`
	projectPreviewStateColumns = `project, public_number, generation, container, source_image,
		source_image_id, startup_json, workspace_path, status, git_sync_status, git_sync_message,
		git_head, environment_revision, environment_digest, updated_at, updated_by, stack_id,
		stack_name, git_branch`
	publicationRuntimeColumns = `project, public_number, deploy_number, stack_id, stack_name,
		container, image, image_id, status, is_active, created_at, updated_at`
	stageProductionReleaseColumns = `project, public_number, publication_number, candidate_number,
		deploy_number, image, image_id, container, status, is_active, environment_revision,
		environment_digest, created_by, created_at, updated_at`
	projectMemberTerminalColumns = `project, username, stack_id, terminal, target_json, updated_at`
)

// sqlExecutor is satisfied by both the store handle and an open transaction.
type sqlExecutor interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

type rowScanner interface {
	Scan(dest ...any) error
}

func (p *Postgres) withTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

// ---------------------------------------------------------------------------
// project_base_state
// ---------------------------------------------------------------------------

func queryProjectBaseState(ctx context.Context, q sqlExecutor, query string, args ...any) (ProjectBaseState, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return ProjectBaseState{}, err
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return ProjectBaseState{}, err
		}
		return ProjectBaseState{}, ErrNotFound
	}
	var st ProjectBaseState
	if err := rows.Scan(&st.Project, &st.PublicNumber, &st.WorkspaceContainer, &st.CurrentRevision,
		&st.CurrentImage, &st.CurrentImageID, &st.RuntimeTemplate, &st.PHPVersion,
		&st.UpdatedAt, &st.UpdatedBy); err != nil {
		return ProjectBaseState{}, err
	}
	if err := rows.Err(); err != nil {
		return ProjectBaseState{}, err
	}
	return st, nil
}

func getProjectBaseState(ctx context.Context, q sqlExecutor, project string) (ProjectBaseState, error) {
	const query = `select ` + projectBaseStateColumns + ` from ` + schemaName + `.project_base_state where project=$1`
	return queryProjectBaseState(ctx, q, query, project)
}

func upsertProjectBaseStateExec(ctx context.Context, q sqlExecutor, st ProjectBaseState) error {
	const query = `insert into ` + schemaName + `.project_base_state
		(project, public_number, workspace_container, current_revision, current_image,
		 current_image_id, runtime_template, php_version, updated_at, updated_by)
		values ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)
		on conflict (project) do update set
		 public_number=excluded.public_number, workspace_container=excluded.workspace_container,
		 current_revision=excluded.current_revision, current_image=excluded.current_image,
		 current_image_id=excluded.current_image_id, runtime_template=excluded.runtime_template,
		 php_version=excluded.php_version, updated_at=excluded.updated_at, updated_by=excluded.updated_by`
	_, err := q.ExecContext(ctx, query,
		st.Project, st.PublicNumber, st.WorkspaceContainer, st.CurrentRevision,
		st.CurrentImage, st.CurrentImageID, st.RuntimeTemplate, st.PHPVersion,
		st.UpdatedAt, st.UpdatedBy)
	return err
}

// GetProjectBaseState implements Store.
func (p *Postgres) GetProjectBaseState(ctx context.Context, project string) (ProjectBaseState, error) {
	return getProjectBaseState(ctx, p.db, project)
}

// EnsureProjectBaseState inserts st when the project has no base row and
// returns the stored row plus whether it was created. The insert and fallback
// read run in one transaction.
func (p *Postgres) EnsureProjectBaseState(ctx context.Context, st ProjectBaseState) (ProjectBaseState, bool, error) {
	if err := requireProject(st.Project); err != nil {
		return ProjectBaseState{}, false, err
	}
	var (
		out     ProjectBaseState
		created bool
	)
	err := p.withTx(ctx, func(tx *sql.Tx) error {
		const query = `insert into ` + schemaName + `.project_base_state
			(project, public_number, workspace_container, current_revision, current_image,
			 current_image_id, runtime_template, php_version, updated_at, updated_by)
			values ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)
			on conflict (project) do nothing`
		res, err := tx.ExecContext(ctx, query,
			st.Project, st.PublicNumber, st.WorkspaceContainer, st.CurrentRevision,
			st.CurrentImage, st.CurrentImageID, st.RuntimeTemplate, st.PHPVersion,
			st.UpdatedAt, st.UpdatedBy)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n > 0 {
			created = true
			out = st
			return nil
		}
		existing, err := getProjectBaseState(ctx, tx, st.Project)
		if err != nil {
			return err
		}
		out = existing
		return nil
	})
	if err != nil {
		return ProjectBaseState{}, false, err
	}
	return out, created, nil
}

// UpsertProjectBaseState implements Store.
func (p *Postgres) UpsertProjectBaseState(ctx context.Context, st ProjectBaseState) error {
	if err := requireProject(st.Project); err != nil {
		return err
	}
	return upsertProjectBaseStateExec(ctx, p.db, st)
}

// SaveProjectBaseSnapshot inserts the immutable revision and upserts the base
// state in a single transaction, matching the legacy snapshot sequence.
func (p *Postgres) SaveProjectBaseSnapshot(ctx context.Context, rev ProjectBaseRevision, st ProjectBaseState) error {
	if err := normalizeProjectBaseRevision(rev); err != nil {
		return err
	}
	if err := requireProject(st.Project); err != nil {
		return err
	}
	if rev.Project != st.Project {
		return fmt.Errorf("%w: revision project %q does not match state project %q", ErrInvalid, rev.Project, st.Project)
	}
	return p.withTx(ctx, func(tx *sql.Tx) error {
		if err := insertProjectBaseRevisionExec(ctx, tx, rev); err != nil {
			return err
		}
		return upsertProjectBaseStateExec(ctx, tx, st)
	})
}

// DeleteProjectBase removes the base state and every revision for a project in
// one transaction (legacy stack destroy/rollback cleanup).
func (p *Postgres) DeleteProjectBase(ctx context.Context, project string) error {
	if err := requireProject(project); err != nil {
		return err
	}
	return p.withTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`delete from `+schemaName+`.project_base_revisions where project=$1`, project); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx,
			`delete from `+schemaName+`.project_base_state where project=$1`, project)
		return err
	})
}

// ---------------------------------------------------------------------------
// project_base_revisions
// ---------------------------------------------------------------------------

func insertProjectBaseRevisionExec(ctx context.Context, q sqlExecutor, rev ProjectBaseRevision) error {
	const query = `insert into ` + schemaName + `.project_base_revisions
		(project, revision, image, image_id, runtime_template, php_version, created_at, created_by)
		values ($1,$2,$3,$4,$5,$6,$7,$8)`
	_, err := q.ExecContext(ctx, query,
		rev.Project, rev.Revision, rev.Image, rev.ImageID, rev.RuntimeTemplate,
		rev.PHPVersion, rev.CreatedAt, rev.CreatedBy)
	return err
}

// GetProjectBaseRevision implements Store.
func (p *Postgres) GetProjectBaseRevision(ctx context.Context, project string, revision int) (ProjectBaseRevision, error) {
	const query = `select ` + projectBaseRevisionColumns + ` from ` + schemaName + `.project_base_revisions
		where project=$1 and revision=$2`
	rows, err := p.db.QueryContext(ctx, query, project, revision)
	if err != nil {
		return ProjectBaseRevision{}, err
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return ProjectBaseRevision{}, err
		}
		return ProjectBaseRevision{}, ErrNotFound
	}
	rev, err := scanProjectBaseRevision(rows)
	if err != nil {
		return ProjectBaseRevision{}, err
	}
	if err := rows.Err(); err != nil {
		return ProjectBaseRevision{}, err
	}
	return rev, nil
}

func scanProjectBaseRevision(rows rowScanner) (ProjectBaseRevision, error) {
	var rev ProjectBaseRevision
	err := rows.Scan(&rev.Project, &rev.Revision, &rev.Image, &rev.ImageID,
		&rev.RuntimeTemplate, &rev.PHPVersion, &rev.CreatedAt, &rev.CreatedBy)
	return rev, err
}

// ListProjectBaseRevisions returns newest-first revisions for a project.
func (p *Postgres) ListProjectBaseRevisions(ctx context.Context, project string, limit int) ([]ProjectBaseRevision, error) {
	limit = ClampLimit(limit)
	const query = `select ` + projectBaseRevisionColumns + ` from ` + schemaName + `.project_base_revisions
		where project=$1 order by revision desc limit $2`
	rows, err := p.db.QueryContext(ctx, query, project, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]ProjectBaseRevision, 0, limit)
	for rows.Next() {
		rev, err := scanProjectBaseRevision(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, rev)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// InsertProjectBaseRevision appends an immutable revision row. A duplicate
// (project, revision) is reported as an error (ErrConflict on Memory).
func (p *Postgres) InsertProjectBaseRevision(ctx context.Context, rev ProjectBaseRevision) error {
	if err := normalizeProjectBaseRevision(rev); err != nil {
		return err
	}
	return insertProjectBaseRevisionExec(ctx, p.db, rev)
}

// ---------------------------------------------------------------------------
// project_preview_state
// ---------------------------------------------------------------------------

func scanProjectPreviewState(rows rowScanner) (ProjectPreviewState, error) {
	var st ProjectPreviewState
	err := rows.Scan(&st.Project, &st.PublicNumber, &st.Generation, &st.Container,
		&st.SourceImage, &st.SourceImageID, &st.StartupJSON, &st.WorkspacePath,
		&st.Status, &st.GitSyncStatus, &st.GitSyncMessage, &st.GitHead,
		&st.EnvironmentRevision, &st.EnvironmentDigest, &st.UpdatedAt, &st.UpdatedBy,
		&st.StackID, &st.StackName, &st.GitBranch)
	return st, err
}

// GetProjectPreviewState implements Store.
func (p *Postgres) GetProjectPreviewState(ctx context.Context, project string) (ProjectPreviewState, error) {
	const query = `select ` + projectPreviewStateColumns + ` from ` + schemaName + `.project_preview_state where project=$1`
	rows, err := p.db.QueryContext(ctx, query, project)
	if err != nil {
		return ProjectPreviewState{}, err
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return ProjectPreviewState{}, err
		}
		return ProjectPreviewState{}, ErrNotFound
	}
	st, err := scanProjectPreviewState(rows)
	if err != nil {
		return ProjectPreviewState{}, err
	}
	if err := rows.Err(); err != nil {
		return ProjectPreviewState{}, err
	}
	return st, nil
}

// UpsertProjectPreviewState writes the full preview row. Schema defaults are
// applied when Generation/StartupJSON/GitSyncStatus are empty.
func (p *Postgres) UpsertProjectPreviewState(ctx context.Context, st ProjectPreviewState) error {
	if err := requireProject(st.Project); err != nil {
		return err
	}
	st = normalizeProjectPreviewState(st)
	const query = `insert into ` + schemaName + `.project_preview_state
		(project, public_number, generation, container, source_image, source_image_id,
		 startup_json, workspace_path, status, git_sync_status, git_sync_message, git_head,
		 environment_revision, environment_digest, updated_at, updated_by, stack_id,
		 stack_name, git_branch)
		values ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19)
		on conflict (project) do update set
		 public_number=excluded.public_number, generation=excluded.generation,
		 container=excluded.container, source_image=excluded.source_image,
		 source_image_id=excluded.source_image_id, startup_json=excluded.startup_json,
		 workspace_path=excluded.workspace_path, status=excluded.status,
		 git_sync_status=excluded.git_sync_status, git_sync_message=excluded.git_sync_message,
		 git_head=excluded.git_head, environment_revision=excluded.environment_revision,
		 environment_digest=excluded.environment_digest, updated_at=excluded.updated_at,
		 updated_by=excluded.updated_by, stack_id=excluded.stack_id,
		 stack_name=excluded.stack_name, git_branch=excluded.git_branch`
	_, err := p.db.ExecContext(ctx, query,
		st.Project, st.PublicNumber, st.Generation, st.Container, st.SourceImage,
		st.SourceImageID, st.StartupJSON, st.WorkspacePath, st.Status, st.GitSyncStatus,
		st.GitSyncMessage, st.GitHead, st.EnvironmentRevision, st.EnvironmentDigest,
		st.UpdatedAt, st.UpdatedBy, st.StackID, st.StackName, st.GitBranch)
	return err
}

// UpdateProjectPreviewState applies the incremental runtime fields and reports
// a missing row as ErrNotFound. An empty GitBranch keeps the stored branch.
func (p *Postgres) UpdateProjectPreviewState(ctx context.Context, u ProjectPreviewUpdate) error {
	if err := requireProject(u.Project); err != nil {
		return err
	}
	u = normalizeProjectPreviewUpdate(u)
	const query = `update ` + schemaName + `.project_preview_state set
		 status=$2, git_sync_status=$3, git_sync_message=$4, git_head=$5,
		 git_branch=case when $6 = '' then git_branch else $6 end,
		 environment_revision=$7, environment_digest=$8, updated_at=$9, updated_by=$10
		where project=$1`
	res, err := p.db.ExecContext(ctx, query,
		u.Project, u.Status, u.GitSyncStatus, u.GitSyncMessage, u.GitHead, u.GitBranch,
		u.EnvironmentRevision, u.EnvironmentDigest, u.UpdatedAt, u.UpdatedBy)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// ListProjectPreviewStates lists preview rows ordered by project, optionally
// filtered by exact status ("" means all).
func (p *Postgres) ListProjectPreviewStates(ctx context.Context, status string) ([]ProjectPreviewState, error) {
	var (
		query = `select ` + projectPreviewStateColumns + ` from ` + schemaName + `.project_preview_state order by project`
		args  []any
	)
	if status != "" {
		query = `select ` + projectPreviewStateColumns + ` from ` + schemaName + `.project_preview_state where status=$1 order by project`
		args = []any{status}
	}
	rows, err := p.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]ProjectPreviewState, 0)
	for rows.Next() {
		st, err := scanProjectPreviewState(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, st)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// publication_runtimes
// ---------------------------------------------------------------------------

func scanPublicationRuntime(rows rowScanner) (PublicationRuntime, error) {
	var rt PublicationRuntime
	err := rows.Scan(&rt.Project, &rt.PublicNumber, &rt.DeployNumber, &rt.StackID,
		&rt.StackName, &rt.Container, &rt.Image, &rt.ImageID, &rt.Status,
		&rt.IsActive, &rt.CreatedAt, &rt.UpdatedAt)
	return rt, err
}

// GetPublicationRuntime implements Store.
func (p *Postgres) GetPublicationRuntime(ctx context.Context, project string, publicNumber, deployNumber int) (PublicationRuntime, error) {
	const query = `select ` + publicationRuntimeColumns + ` from ` + schemaName + `.publication_runtimes
		where project=$1 and public_number=$2 and deploy_number=$3`
	rows, err := p.db.QueryContext(ctx, query, project, publicNumber, deployNumber)
	if err != nil {
		return PublicationRuntime{}, err
	}
	defer rows.Close()
	return scanOnePublicationRuntime(rows)
}

func scanOnePublicationRuntime(rows *sql.Rows) (PublicationRuntime, error) {
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return PublicationRuntime{}, err
		}
		return PublicationRuntime{}, ErrNotFound
	}
	rt, err := scanPublicationRuntime(rows)
	if err != nil {
		return PublicationRuntime{}, err
	}
	if err := rows.Err(); err != nil {
		return PublicationRuntime{}, err
	}
	return rt, nil
}

// UpsertPublicationRuntime writes a runtime row. On conflict it refreshes the
// runtime identity/status but preserves is_active and created_at, matching the
// legacy upsert used while deploying.
func (p *Postgres) UpsertPublicationRuntime(ctx context.Context, rt PublicationRuntime) error {
	if err := requireProject(rt.Project); err != nil {
		return err
	}
	rt = normalizePublicationRuntime(rt)
	const query = `insert into ` + schemaName + `.publication_runtimes
		(project, public_number, deploy_number, stack_id, stack_name, container,
		 image, image_id, status, is_active, created_at, updated_at)
		values ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)
		on conflict (project, public_number, deploy_number) do update set
		 stack_id=excluded.stack_id, stack_name=excluded.stack_name,
		 container=excluded.container, image=excluded.image, image_id=excluded.image_id,
		 status=excluded.status, updated_at=excluded.updated_at`
	_, err := p.db.ExecContext(ctx, query,
		rt.Project, rt.PublicNumber, rt.DeployNumber, rt.StackID, rt.StackName,
		rt.Container, rt.Image, rt.ImageID, rt.Status, rt.IsActive,
		rt.CreatedAt, rt.UpdatedAt)
	return err
}

// ListPublicationRuntimes returns project runtimes ordered by deploy number.
func (p *Postgres) ListPublicationRuntimes(ctx context.Context, project string) ([]PublicationRuntime, error) {
	const query = `select ` + publicationRuntimeColumns + ` from ` + schemaName + `.publication_runtimes
		where project=$1 order by deploy_number, public_number`
	rows, err := p.db.QueryContext(ctx, query, project)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]PublicationRuntime, 0)
	for rows.Next() {
		rt, err := scanPublicationRuntime(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, rt)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// LatestActivePublicationRuntime returns the newest ready+active deploy runtime
// for the project (legacy preview fallback).
func (p *Postgres) LatestActivePublicationRuntime(ctx context.Context, project string) (PublicationRuntime, error) {
	const query = `select ` + publicationRuntimeColumns + ` from ` + schemaName + `.publication_runtimes
		where project=$1 and is_active=1 and status='ready'
		order by deploy_number desc limit 1`
	rows, err := p.db.QueryContext(ctx, query, project)
	if err != nil {
		return PublicationRuntime{}, err
	}
	defer rows.Close()
	return scanOnePublicationRuntime(rows)
}

// ActivatePublicationRuntime deactivates every runtime of the project and
// activates the target row atomically. A missing target rolls the
// deactivation back and returns ErrNotFound.
func (p *Postgres) ActivatePublicationRuntime(ctx context.Context, project string, publicNumber, deployNumber int, at time.Time) error {
	if err := requireProject(project); err != nil {
		return err
	}
	at = runtimeTime(at)
	return p.withTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`update `+schemaName+`.publication_runtimes set is_active=0, updated_at=$2 where project=$1`,
			project, at); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx,
			`update `+schemaName+`.publication_runtimes set is_active=1, updated_at=$4
			 where project=$1 and public_number=$2 and deploy_number=$3`,
			project, publicNumber, deployNumber, at)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return ErrNotFound
		}
		return nil
	})
}

// DeletePublicationRuntime removes a runtime row (legacy reject cleanup).
func (p *Postgres) DeletePublicationRuntime(ctx context.Context, project string, publicNumber, deployNumber int) error {
	if err := requireProject(project); err != nil {
		return err
	}
	_, err := p.db.ExecContext(ctx,
		`delete from `+schemaName+`.publication_runtimes where project=$1 and public_number=$2 and deploy_number=$3`,
		project, publicNumber, deployNumber)
	return err
}

// ---------------------------------------------------------------------------
// stage_production_releases
// ---------------------------------------------------------------------------

func nullableIntArg(v *int) any {
	if v == nil {
		return nil
	}
	return *v
}

func scanStageProductionRelease(rows rowScanner) (StageProductionRelease, error) {
	var (
		rel                 StageProductionRelease
		candidate, deployNo sql.NullInt64
	)
	if err := rows.Scan(&rel.Project, &rel.PublicNumber, &rel.PublicationNumber,
		&candidate, &deployNo, &rel.Image, &rel.ImageID, &rel.Container,
		&rel.Status, &rel.IsActive, &rel.EnvironmentRevision, &rel.EnvironmentDigest,
		&rel.CreatedBy, &rel.CreatedAt, &rel.UpdatedAt); err != nil {
		return StageProductionRelease{}, err
	}
	if candidate.Valid {
		v := int(candidate.Int64)
		rel.CandidateNumber = &v
	}
	if deployNo.Valid {
		v := int(deployNo.Int64)
		rel.DeployNumber = &v
	}
	return rel, nil
}

func scanOneStageProductionRelease(rows *sql.Rows) (StageProductionRelease, error) {
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return StageProductionRelease{}, err
		}
		return StageProductionRelease{}, ErrNotFound
	}
	rel, err := scanStageProductionRelease(rows)
	if err != nil {
		return StageProductionRelease{}, err
	}
	if err := rows.Err(); err != nil {
		return StageProductionRelease{}, err
	}
	return rel, nil
}

func upsertStageProductionReleaseExec(ctx context.Context, q sqlExecutor, rel StageProductionRelease) error {
	const query = `insert into ` + schemaName + `.stage_production_releases
		(project, public_number, publication_number, candidate_number, deploy_number,
		 image, image_id, container, status, is_active, environment_revision,
		 environment_digest, created_by, created_at, updated_at)
		values ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15)
		on conflict (project, publication_number) do update set
		 public_number=excluded.public_number, candidate_number=excluded.candidate_number,
		 deploy_number=excluded.deploy_number, image=excluded.image,
		 image_id=excluded.image_id, container=excluded.container, status=excluded.status,
		 is_active=excluded.is_active, environment_revision=excluded.environment_revision,
		 environment_digest=excluded.environment_digest, updated_at=excluded.updated_at`
	_, err := q.ExecContext(ctx, query,
		rel.Project, rel.PublicNumber, rel.PublicationNumber,
		nullableIntArg(rel.CandidateNumber), nullableIntArg(rel.DeployNumber),
		rel.Image, rel.ImageID, rel.Container, rel.Status, rel.IsActive,
		rel.EnvironmentRevision, rel.EnvironmentDigest, rel.CreatedBy,
		rel.CreatedAt, rel.UpdatedAt)
	return err
}

// GetStageProductionRelease implements Store.
func (p *Postgres) GetStageProductionRelease(ctx context.Context, project string, publicationNumber int) (StageProductionRelease, error) {
	const query = `select ` + stageProductionReleaseColumns + ` from ` + schemaName + `.stage_production_releases
		where project=$1 and publication_number=$2`
	rows, err := p.db.QueryContext(ctx, query, project, publicationNumber)
	if err != nil {
		return StageProductionRelease{}, err
	}
	defer rows.Close()
	return scanOneStageProductionRelease(rows)
}

// UpsertStageProductionRelease writes a release row, preserving created_at on
// conflict.
func (p *Postgres) UpsertStageProductionRelease(ctx context.Context, rel StageProductionRelease) error {
	if err := requireProject(rel.Project); err != nil {
		return err
	}
	rel = normalizeStageProductionRelease(rel)
	return upsertStageProductionReleaseExec(ctx, p.db, rel)
}

// ListStageProductionReleases returns releases newest publication first.
func (p *Postgres) ListStageProductionReleases(ctx context.Context, project string) ([]StageProductionRelease, error) {
	const query = `select ` + stageProductionReleaseColumns + ` from ` + schemaName + `.stage_production_releases
		where project=$1 order by publication_number desc`
	rows, err := p.db.QueryContext(ctx, query, project)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]StageProductionRelease, 0)
	for rows.Next() {
		rel, err := scanStageProductionRelease(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, rel)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// LatestActiveProductionRelease returns the highest ready+active publication,
// the source image selector for preview recreate from production.
func (p *Postgres) LatestActiveProductionRelease(ctx context.Context, project string) (StageProductionRelease, error) {
	const query = `select ` + stageProductionReleaseColumns + ` from ` + schemaName + `.stage_production_releases
		where project=$1 and is_active=1 and status='ready'
		order by publication_number desc limit 1`
	rows, err := p.db.QueryContext(ctx, query, project)
	if err != nil {
		return StageProductionRelease{}, err
	}
	defer rows.Close()
	return scanOneStageProductionRelease(rows)
}

// ActivateStageProductionRelease deactivates every release of the project and
// activates publicationNumber in one transaction. A missing release rolls the
// deactivation back and returns ErrNotFound.
func (p *Postgres) ActivateStageProductionRelease(ctx context.Context, project string, publicationNumber int, at time.Time) error {
	if err := requireProject(project); err != nil {
		return err
	}
	at = runtimeTime(at)
	return p.withTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`update `+schemaName+`.stage_production_releases set is_active=0, updated_at=$2 where project=$1`,
			project, at); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx,
			`update `+schemaName+`.stage_production_releases set is_active=1, updated_at=$3
			 where project=$1 and publication_number=$2`,
			project, publicationNumber, at)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return ErrNotFound
		}
		return nil
	})
}

// UpsertActiveStageProductionRelease deactivates every release of the project
// and upserts rel with is_active=1 in one transaction (promotion/deploy
// activation pattern).
func (p *Postgres) UpsertActiveStageProductionRelease(ctx context.Context, rel StageProductionRelease) error {
	if err := requireProject(rel.Project); err != nil {
		return err
	}
	rel = normalizeStageProductionRelease(rel)
	rel.IsActive = 1
	return p.withTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`update `+schemaName+`.stage_production_releases set is_active=0, updated_at=$2 where project=$1`,
			rel.Project, rel.UpdatedAt); err != nil {
			return err
		}
		return upsertStageProductionReleaseExec(ctx, tx, rel)
	})
}

// ApplyProductionReleaseActivation implements Store. The four statements from
// the v144 effective handler (deactivate releases, upsert active release,
// switch publication_runtimes is_active, update integrations binding) run in
// one transaction: either every table changes or none does.
func (p *Postgres) ApplyProductionReleaseActivation(ctx context.Context, rel StageProductionRelease, integrationUpdatedAt string) error {
	if err := requireProject(rel.Project); err != nil {
		return err
	}
	rel = normalizeStageProductionRelease(rel)
	rel.IsActive = 1
	deploy := 0
	if rel.DeployNumber != nil {
		deploy = *rel.DeployNumber
	}
	return p.withTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`update `+schemaName+`.stage_production_releases set is_active=0, updated_at=$2 where project=$1`,
			rel.Project, rel.UpdatedAt); err != nil {
			return err
		}
		if err := upsertStageProductionReleaseExec(ctx, tx, rel); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`update `+schemaName+`.publication_runtimes
			 set is_active=case when deploy_number=$2 then 1 else 0 end, updated_at=$3
			 where project=$1`,
			rel.Project, deploy, rel.UpdatedAt); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`update `+schemaName+`.integrations set public_number=$2, active_deploy=$3, updated_at=$4 where project=$1`,
			rel.Project, rel.PublicNumber, deploy, integrationUpdatedAt); err != nil {
			return err
		}
		return nil
	})
}

// DeactivateProductionRelease atomically clears the active flag of the
// production release row and, when deployNumber > 0, of the matching deploy
// runtime row (legacy deactivate-legacy flow).
func (p *Postgres) DeactivateProductionRelease(ctx context.Context, project string, publicNumber, publicationNumber, deployNumber int, at time.Time) error {
	if err := requireProject(project); err != nil {
		return err
	}
	at = runtimeTime(at)
	return p.withTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx,
			`update `+schemaName+`.stage_production_releases set is_active=0, updated_at=$4
			 where project=$1 and public_number=$2 and publication_number=$3`,
			project, publicNumber, publicationNumber, at)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return ErrNotFound
		}
		if deployNumber > 0 {
			if _, err := tx.ExecContext(ctx,
				`update `+schemaName+`.publication_runtimes set is_active=0, updated_at=$4
				 where project=$1 and public_number=$2 and deploy_number=$3`,
				project, publicNumber, deployNumber, at); err != nil {
				return err
			}
		}
		return nil
	})
}

// ---------------------------------------------------------------------------
// project_member_terminals
// ---------------------------------------------------------------------------

// ListProjectMemberTerminals returns terminals ordered by username and stack.
func (p *Postgres) ListProjectMemberTerminals(ctx context.Context, project string) ([]ProjectMemberTerminal, error) {
	const query = `select ` + projectMemberTerminalColumns + ` from ` + schemaName + `.project_member_terminals
		where project=$1 order by username, stack_id`
	rows, err := p.db.QueryContext(ctx, query, project)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]ProjectMemberTerminal, 0)
	for rows.Next() {
		var t ProjectMemberTerminal
		if err := rows.Scan(&t.Project, &t.Username, &t.StackID, &t.Terminal, &t.TargetJSON, &t.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// UpsertProjectMemberTerminal implements Store.
func (p *Postgres) UpsertProjectMemberTerminal(ctx context.Context, t ProjectMemberTerminal) error {
	if err := requireProject(t.Project); err != nil {
		return err
	}
	if err := requireUsername(t.Username); err != nil {
		return err
	}
	t = normalizeProjectMemberTerminal(t)
	const query = `insert into ` + schemaName + `.project_member_terminals
		(project, username, stack_id, terminal, target_json, updated_at)
		values ($1,$2,$3,$4,$5,$6)
		on conflict (project, username, stack_id) do update set
		 terminal=excluded.terminal, target_json=excluded.target_json, updated_at=excluded.updated_at`
	_, err := p.db.ExecContext(ctx, query, t.Project, t.Username, t.StackID, t.Terminal, t.TargetJSON, t.UpdatedAt)
	return err
}

// DeleteProjectMemberTerminal implements Store.
func (p *Postgres) DeleteProjectMemberTerminal(ctx context.Context, project, username string) error {
	if err := requireProject(project); err != nil {
		return err
	}
	if err := requireUsername(username); err != nil {
		return err
	}
	_, err := p.db.ExecContext(ctx,
		`delete from `+schemaName+`.project_member_terminals where project=$1 and username=$2`,
		project, username)
	return err
}

// DeleteProjectMemberTerminalRow implements Store: removes one legacy
// (project, username, stack_id) row.
func (p *Postgres) DeleteProjectMemberTerminalRow(ctx context.Context, project, username, stackID string) error {
	if err := requireProject(project); err != nil {
		return err
	}
	if err := requireUsername(username); err != nil {
		return err
	}
	_, err := p.db.ExecContext(ctx,
		`delete from `+schemaName+`.project_member_terminals where project=$1 and username=$2 and stack_id=$3`,
		project, username, stackID)
	return err
}

// DeleteProjectMemberTerminalsForStack removes every terminal allocated for a
// stack (legacy reject cleanup).
func (p *Postgres) DeleteProjectMemberTerminalsForStack(ctx context.Context, project, stackID string) error {
	if err := requireProject(project); err != nil {
		return err
	}
	if stackID == "" {
		return fmt.Errorf("%w: stack_id is required", ErrInvalid)
	}
	_, err := p.db.ExecContext(ctx,
		`delete from `+schemaName+`.project_member_terminals where project=$1 and stack_id=$2`,
		project, stackID)
	return err
}

// ReplaceProjectMemberTerminals replaces the whole terminal set of a project
// in one transaction (reconcile). Duplicate (username, stack_id) rows fail
// with ErrConflict before any change is applied.
func (p *Postgres) ReplaceProjectMemberTerminals(ctx context.Context, project string, rows []ProjectMemberTerminal, at time.Time) error {
	normalized, err := normalizeProjectMemberTerminals(project, rows, at)
	if err != nil {
		return err
	}
	return p.withTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`delete from `+schemaName+`.project_member_terminals where project=$1`, project); err != nil {
			return err
		}
		for _, row := range normalized {
			if _, err := tx.ExecContext(ctx,
				`insert into `+schemaName+`.project_member_terminals
				 (project, username, stack_id, terminal, target_json, updated_at) values ($1,$2,$3,$4,$5,$6)`,
				row.Project, row.Username, row.StackID, row.Terminal, row.TargetJSON, row.UpdatedAt); err != nil {
				return err
			}
		}
		return nil
	})
}
