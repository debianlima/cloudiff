package runtimebackfill

import (
	"context"
	"database/sql"
	"fmt"
)

// Beginner is implemented by *sql.DB and by test doubles.
type Beginner interface {
	BeginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error)
}

// upsertStatements lists the exact statement used for each target table. The
// statements are idempotent: re-running the backfill with the same export
// updates the same primary-key rows instead of inserting duplicates.
var upsertStatements = map[string]string{
	"project_base_state": `insert into cloudiff_executor.project_base_state
		(project, public_number, workspace_container, current_revision, current_image,
		 current_image_id, runtime_template, php_version, updated_at, updated_by)
		values ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)
		on conflict (project) do update set
		 public_number=excluded.public_number,
		 workspace_container=excluded.workspace_container,
		 current_revision=excluded.current_revision,
		 current_image=excluded.current_image,
		 current_image_id=excluded.current_image_id,
		 runtime_template=excluded.runtime_template,
		 php_version=excluded.php_version,
		 updated_at=excluded.updated_at,
		 updated_by=excluded.updated_by`,

	"project_base_revisions": `insert into cloudiff_executor.project_base_revisions
		(project, revision, image, image_id, runtime_template, php_version, created_at, created_by)
		values ($1,$2,$3,$4,$5,$6,$7,$8)
		on conflict (project, revision) do update set
		 image=excluded.image,
		 image_id=excluded.image_id,
		 runtime_template=excluded.runtime_template,
		 php_version=excluded.php_version,
		 created_at=excluded.created_at,
		 created_by=excluded.created_by`,

	"project_preview_state": `insert into cloudiff_executor.project_preview_state
		(project, public_number, generation, container, source_image, source_image_id,
		 startup_json, workspace_path, status, git_sync_status, git_sync_message, git_head,
		 environment_revision, environment_digest, updated_at, updated_by,
		 stack_id, stack_name, git_branch)
		values ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19)
		on conflict (project) do update set
		 public_number=excluded.public_number,
		 generation=excluded.generation,
		 container=excluded.container,
		 source_image=excluded.source_image,
		 source_image_id=excluded.source_image_id,
		 startup_json=excluded.startup_json,
		 workspace_path=excluded.workspace_path,
		 status=excluded.status,
		 git_sync_status=excluded.git_sync_status,
		 git_sync_message=excluded.git_sync_message,
		 git_head=excluded.git_head,
		 environment_revision=excluded.environment_revision,
		 environment_digest=excluded.environment_digest,
		 updated_at=excluded.updated_at,
		 updated_by=excluded.updated_by,
		 stack_id=excluded.stack_id,
		 stack_name=excluded.stack_name,
		 git_branch=excluded.git_branch`,

	"publication_runtimes": `insert into cloudiff_executor.publication_runtimes
		(project, public_number, deploy_number, stack_id, stack_name, container,
		 image, image_id, status, is_active, created_at, updated_at)
		values ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)
		on conflict (project, public_number, deploy_number) do update set
		 stack_id=excluded.stack_id,
		 stack_name=excluded.stack_name,
		 container=excluded.container,
		 image=excluded.image,
		 image_id=excluded.image_id,
		 status=excluded.status,
		 is_active=excluded.is_active,
		 created_at=excluded.created_at,
		 updated_at=excluded.updated_at`,

	"stage_production_releases": `insert into cloudiff_executor.stage_production_releases
		(project, public_number, publication_number, candidate_number, deploy_number,
		 image, image_id, container, status, is_active, created_at, updated_at)
		values ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)
		on conflict (project, publication_number) do update set
		 public_number=excluded.public_number,
		 candidate_number=excluded.candidate_number,
		 deploy_number=excluded.deploy_number,
		 image=excluded.image,
		 image_id=excluded.image_id,
		 container=excluded.container,
		 status=excluded.status,
		 is_active=excluded.is_active,
		 created_at=excluded.created_at,
		 updated_at=excluded.updated_at`,

	"project_member_terminals": `insert into cloudiff_executor.project_member_terminals
		(project, username, stack_id, terminal, target_json, updated_at)
		values ($1,$2,$3,$4,$5,$6)
		on conflict (project, username, stack_id) do update set
		 terminal=excluded.terminal,
		 target_json=excluded.target_json,
		 updated_at=excluded.updated_at`,
}

// Apply writes a validated dataset to PostgreSQL inside ONE transaction. Any
// statement failure rolls back the whole backfill; the legacy export and the
// target tables are left untouched. Every insert is an ON CONFLICT DO UPDATE,
// so applying the same export twice is idempotent.
func Apply(ctx context.Context, db Beginner, ds *Dataset) error {
	if db == nil {
		return fmt.Errorf("apply: nil database")
	}
	if ds == nil {
		return fmt.Errorf("apply: nil dataset")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin transaction: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	for i := range ds.BaseStates {
		r := ds.BaseStates[i]
		if _, err := tx.ExecContext(ctx, upsertStatements["project_base_state"],
			r.Project, r.PublicNumber, r.WorkspaceContainer, r.CurrentRevision,
			r.CurrentImage, r.CurrentImageID, r.RuntimeTemplate, r.PHPVersion,
			r.UpdatedAt, r.UpdatedBy); err != nil {
			return fmt.Errorf("upsert project_base_state %q: %w", r.Project, err)
		}
	}
	for i := range ds.BaseRevisions {
		r := ds.BaseRevisions[i]
		if _, err := tx.ExecContext(ctx, upsertStatements["project_base_revisions"],
			r.Project, r.Revision, r.Image, r.ImageID, r.RuntimeTemplate,
			r.PHPVersion, r.CreatedAt, r.CreatedBy); err != nil {
			return fmt.Errorf("upsert project_base_revisions %q/%d: %w", r.Project, r.Revision, err)
		}
	}
	for i := range ds.PreviewStates {
		r := ds.PreviewStates[i]
		if _, err := tx.ExecContext(ctx, upsertStatements["project_preview_state"],
			r.Project, r.PublicNumber, r.Generation, r.Container, r.SourceImage,
			r.SourceImageID, r.StartupJSON, r.WorkspacePath, r.Status,
			r.GitSyncStatus, r.GitSyncMessage, r.GitHead, r.EnvironmentRevision,
			r.EnvironmentDigest, r.UpdatedAt, r.UpdatedBy, r.StackID,
			r.StackName, r.GitBranch); err != nil {
			return fmt.Errorf("upsert project_preview_state %q: %w", r.Project, err)
		}
	}
	for i := range ds.PublicationRuntimes {
		r := ds.PublicationRuntimes[i]
		if _, err := tx.ExecContext(ctx, upsertStatements["publication_runtimes"],
			r.Project, r.PublicNumber, r.DeployNumber, r.StackID, r.StackName,
			r.Container, r.Image, r.ImageID, r.Status, r.IsActive,
			r.CreatedAt, r.UpdatedAt); err != nil {
			return fmt.Errorf("upsert publication_runtimes %q/%d/%d: %w", r.Project, r.PublicNumber, r.DeployNumber, err)
		}
	}
	for i := range ds.ProductionReleases {
		r := ds.ProductionReleases[i]
		if _, err := tx.ExecContext(ctx, upsertStatements["stage_production_releases"],
			r.Project, r.PublicNumber, r.PublicationNumber, r.CandidateNumber,
			r.DeployNumber, r.Image, r.ImageID, r.Container, r.Status,
			r.IsActive, r.CreatedAt, r.UpdatedAt); err != nil {
			return fmt.Errorf("upsert stage_production_releases %q/%d: %w", r.Project, r.PublicationNumber, err)
		}
	}
	for i := range ds.MemberTerminals {
		r := ds.MemberTerminals[i]
		if _, err := tx.ExecContext(ctx, upsertStatements["project_member_terminals"],
			r.Project, r.Username, r.StackID, r.Terminal, r.TargetJSON, r.UpdatedAt); err != nil {
			return fmt.Errorf("upsert project_member_terminals %q/%q: %w", r.Project, r.Username, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit transaction: %w", err)
	}
	committed = true
	return nil
}
