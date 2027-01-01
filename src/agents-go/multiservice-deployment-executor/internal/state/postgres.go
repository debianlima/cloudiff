package state

import (
	"context"
	"fmt"
	"strconv"

	"cloudiff.local/agents/multiservice-deployment-executor/internal/pgwire"
)

// Postgres is the shared, authoritative state backend.
//
// The Go engine keeps the same records as deployments.db, one row per record,
// in the cloudiff_executor schema. The agent never runs DDL: the schema in
// sql/0001_multiservice_deployment_state.sql is applied by a reviewed migration,
// and OpenPostgres fails closed (with the file name) when it is missing.
type Postgres struct {
	conn *pgwire.Conn
	// lock serialises use of the single connection; the executor already
	// serialises writes per deployment.
	lock chan struct{}
}

// OpenPostgres dials the database and verifies the schema is installed.
func OpenPostgres(ctx context.Context, dsn string) (*Postgres, error) {
	config, err := pgwire.ParseDSN(dsn)
	if err != nil {
		return nil, err
	}
	conn, err := pgwire.Dial(ctx, config)
	if err != nil {
		return nil, err
	}
	backend := &Postgres{conn: conn, lock: make(chan struct{}, 1)}
	backend.lock <- struct{}{}
	if err := backend.verifySchema(ctx); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return backend, nil
}

func (p *Postgres) verifySchema(ctx context.Context) error {
	checks := []string{
		"select 1 from cloudiff_executor.multiservice_deployments limit 0",
		"select 1 from cloudiff_executor.multiservice_runtime_states limit 0",
		"select 1 from cloudiff_executor.multiservice_compose_snapshots limit 0",
		"select 1 from cloudiff_executor.multiservice_promotions limit 0",
	}
	for _, check := range checks {
		if _, err := p.query(ctx, check); err != nil {
			return fmt.Errorf("postgres schema missing (%v): apply sql/0001_multiservice_deployment_state.sql", err)
		}
	}
	return nil
}

// Mode implements Backend.
func (p *Postgres) Mode() string { return ModePostgres }

// Ping implements Backend.
func (p *Postgres) Ping(ctx context.Context) error { return p.conn.Ping(ctx) }

// Close releases the connection.
func (p *Postgres) Close() error { return p.conn.Close() }

func (p *Postgres) query(ctx context.Context, sql string, args ...any) ([][]string, error) {
	<-p.lock
	defer func() { p.lock <- struct{}{} }()
	return p.conn.Query(ctx, sql, args...)
}

func (p *Postgres) exec(ctx context.Context, sql string, args ...any) error {
	_, err := p.query(ctx, sql, args...)
	return err
}

var _ Backend = (*Postgres)(nil)

// ------------------------------------------------------------- deployments ---

const deploymentColumns = `deployment_id, project_slug, environment, build_job_id,
	plan_digest, build_plan_digest, config_revision, config_digest, toolchain_digest,
	archive_sha256, variables_digest, status, services_json, routes_json, error_json,
	snapshot_id, created_at, updated_at`

func scanDeployment(row []string) (Deployment, error) {
	if len(row) != 18 {
		return Deployment{}, fmt.Errorf("deployment row has %d columns, want 18", len(row))
	}
	revision, err := strconv.Atoi(row[6])
	if err != nil {
		return Deployment{}, fmt.Errorf("deployment config_revision %q: %w", row[6], err)
	}
	created, err := strconv.ParseInt(row[16], 10, 64)
	if err != nil {
		return Deployment{}, fmt.Errorf("deployment created_at %q: %w", row[16], err)
	}
	updated, err := strconv.ParseInt(row[17], 10, 64)
	if err != nil {
		return Deployment{}, fmt.Errorf("deployment updated_at %q: %w", row[17], err)
	}
	return Deployment{
		DeploymentID: row[0], ProjectSlug: row[1], Environment: row[2], BuildJobID: row[3],
		PlanDigest: row[4], BuildPlanDigest: row[5], ConfigRevision: revision,
		ConfigDigest: row[7], ToolchainDigest: row[8], ArchiveSHA256: row[9],
		VariablesDigest: row[10], Status: row[11],
		Services: rawOr(row[12], "[]"), Routes: rawOr(row[13], "[]"), Error: rawOr(row[14], "{}"),
		SnapshotID: row[15], CreatedAt: created, UpdatedAt: updated,
	}, nil
}

// GetDeployment implements Backend.
func (p *Postgres) GetDeployment(id string) (Deployment, bool) {
	rows, err := p.query(context.Background(),
		"select "+deploymentColumns+" from cloudiff_executor.multiservice_deployments where deployment_id=$1", id)
	if err != nil || len(rows) == 0 {
		return Deployment{}, false
	}
	deployment, err := scanDeployment(rows[0])
	if err != nil {
		return Deployment{}, false
	}
	return deployment, true
}

// PutDeployment implements Backend.
func (p *Postgres) PutDeployment(value Deployment) error {
	return p.exec(context.Background(), `insert into cloudiff_executor.multiservice_deployments (
		deployment_id, project_slug, environment, build_job_id, plan_digest, build_plan_digest,
		config_revision, config_digest, toolchain_digest, archive_sha256, variables_digest,
		status, services_json, routes_json, error_json, snapshot_id, created_at, updated_at)
	values ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18)
	on conflict (deployment_id) do update set
		project_slug=excluded.project_slug, environment=excluded.environment,
		build_job_id=excluded.build_job_id, plan_digest=excluded.plan_digest,
		build_plan_digest=excluded.build_plan_digest, config_revision=excluded.config_revision,
		config_digest=excluded.config_digest, toolchain_digest=excluded.toolchain_digest,
		archive_sha256=excluded.archive_sha256, variables_digest=excluded.variables_digest,
		status=excluded.status, services_json=excluded.services_json, routes_json=excluded.routes_json,
		error_json=excluded.error_json, snapshot_id=excluded.snapshot_id, updated_at=excluded.updated_at`,
		value.DeploymentID, value.ProjectSlug, value.Environment, value.BuildJobID,
		value.PlanDigest, value.BuildPlanDigest, value.ConfigRevision, value.ConfigDigest,
		value.ToolchainDigest, value.ArchiveSHA256, value.VariablesDigest, value.Status,
		jsonText(value.Services, "[]"), jsonText(value.Routes, "[]"), jsonText(value.Error, "{}"),
		value.SnapshotID, value.CreatedAt, value.UpdatedAt)
}

// DeleteDeployment implements Backend.
func (p *Postgres) DeleteDeployment(id string) error {
	return p.exec(context.Background(),
		"delete from cloudiff_executor.multiservice_deployments where deployment_id=$1", id)
}

// ListDeployments implements Backend.
func (p *Postgres) ListDeployments() []Deployment {
	rows, err := p.query(context.Background(),
		"select "+deploymentColumns+" from cloudiff_executor.multiservice_deployments order by deployment_id")
	if err != nil {
		return []Deployment{}
	}
	out := make([]Deployment, 0, len(rows))
	for _, row := range rows {
		if deployment, err := scanDeployment(row); err == nil {
			out = append(out, deployment)
		}
	}
	return out
}

// CountByStatus implements Backend.
func (p *Postgres) CountByStatus() map[string]int {
	counts := map[string]int{}
	rows, err := p.query(context.Background(),
		"select status, count(*) from cloudiff_executor.multiservice_deployments group by status")
	if err != nil {
		return counts
	}
	for _, row := range rows {
		if len(row) != 2 {
			continue
		}
		value, err := strconv.Atoi(row[1])
		if err != nil {
			continue
		}
		counts[row[0]] = value
	}
	return counts
}

// RunningBySnapshot implements Backend.
func (p *Postgres) RunningBySnapshot(snapshotID string) []Deployment {
	rows, err := p.query(context.Background(),
		"select "+deploymentColumns+" from cloudiff_executor.multiservice_deployments "+
			"where snapshot_id=$1 and status=$2 order by deployment_id", snapshotID, StatusRunning)
	if err != nil {
		return []Deployment{}
	}
	out := make([]Deployment, 0, len(rows))
	for _, row := range rows {
		if deployment, err := scanDeployment(row); err == nil {
			out = append(out, deployment)
		}
	}
	return out
}

// ---------------------------------------------------------- runtime states ---

const runtimeColumns = `project_slug, environment, deployment_id, status, config_revision,
	config_digest, toolchain_digest, build_environment_digest, runtime_environment_digest,
	environment_digest, build_job_id, variable_names_json, updated_at`

func scanRuntimeState(row []string) (RuntimeState, bool) {
	if len(row) != 13 {
		return RuntimeState{}, false
	}
	revision, err := strconv.Atoi(row[4])
	if err != nil {
		return RuntimeState{}, false
	}
	updated, err := strconv.ParseInt(row[12], 10, 64)
	if err != nil {
		return RuntimeState{}, false
	}
	return RuntimeState{
		ProjectSlug: row[0], Environment: row[1], DeploymentID: row[2], Status: row[3],
		ConfigRevision: revision, ConfigDigest: row[5], ToolchainDigest: row[6],
		BuildEnvironmentDigest: row[7], RuntimeEnvironmentDigest: row[8],
		EnvironmentDigest: row[9], BuildJobID: row[10], VariableNamesJSON: row[11],
		UpdatedAt: updated,
	}, true
}

// GetRuntimeState implements Backend.
func (p *Postgres) GetRuntimeState(project, environment string) (RuntimeState, bool) {
	rows, err := p.query(context.Background(),
		"select "+runtimeColumns+" from cloudiff_executor.multiservice_runtime_states "+
			"where project_slug=$1 and environment=$2", project, environment)
	if err != nil || len(rows) == 0 {
		return RuntimeState{}, false
	}
	return scanRuntimeState(rows[0])
}

// GetRuntimeStateByDeployment implements Backend.
func (p *Postgres) GetRuntimeStateByDeployment(deploymentID string) (RuntimeState, bool) {
	rows, err := p.query(context.Background(),
		"select "+runtimeColumns+" from cloudiff_executor.multiservice_runtime_states "+
			"where deployment_id=$1 order by updated_at desc limit 1", deploymentID)
	if err != nil || len(rows) == 0 {
		return RuntimeState{}, false
	}
	return scanRuntimeState(rows[0])
}

// PutRuntimeState implements Backend.
func (p *Postgres) PutRuntimeState(value RuntimeState) error {
	return p.exec(context.Background(), `insert into cloudiff_executor.multiservice_runtime_states (
		project_slug, environment, deployment_id, status, config_revision, config_digest,
		toolchain_digest, build_environment_digest, runtime_environment_digest,
		environment_digest, build_job_id, variable_names_json, updated_at)
	values ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)
	on conflict (project_slug, environment) do update set
		deployment_id=excluded.deployment_id, status=excluded.status,
		config_revision=excluded.config_revision, config_digest=excluded.config_digest,
		toolchain_digest=excluded.toolchain_digest,
		build_environment_digest=excluded.build_environment_digest,
		runtime_environment_digest=excluded.runtime_environment_digest,
		environment_digest=excluded.environment_digest, build_job_id=excluded.build_job_id,
		variable_names_json=excluded.variable_names_json, updated_at=excluded.updated_at`,
		value.ProjectSlug, value.Environment, value.DeploymentID, value.Status,
		value.ConfigRevision, value.ConfigDigest, value.ToolchainDigest,
		value.BuildEnvironmentDigest, value.RuntimeEnvironmentDigest, value.EnvironmentDigest,
		value.BuildJobID, value.VariableNamesJSON, value.UpdatedAt)
}

// SetRuntimeStateStatus implements Backend.
func (p *Postgres) SetRuntimeStateStatus(deploymentID, status string, updatedAt int64) error {
	return p.exec(context.Background(),
		"update cloudiff_executor.multiservice_runtime_states set status=$2, updated_at=$3 where deployment_id=$1",
		deploymentID, status, updatedAt)
}

// SetRuntimeStateEnvironmentStatus implements Backend.
func (p *Postgres) SetRuntimeStateEnvironmentStatus(project, environment, status string, updatedAt int64) error {
	return p.exec(context.Background(),
		"update cloudiff_executor.multiservice_runtime_states set status=$3, updated_at=$4 "+
			"where project_slug=$1 and environment=$2", project, environment, status, updatedAt)
}

// DeleteRuntimeStateByDeployment implements Backend.
func (p *Postgres) DeleteRuntimeStateByDeployment(deploymentID string) error {
	return p.exec(context.Background(),
		"delete from cloudiff_executor.multiservice_runtime_states where deployment_id=$1", deploymentID)
}

// ---------------------------------------------------------------- snapshots ---

const snapshotColumns = `snapshot_id, project_slug, source_digest, snapshot_digest,
	source_commit, edge_service, edge_port, manifest_json, status, created_at`

func scanSnapshot(row []string) (ComposeSnapshot, bool) {
	if len(row) != 10 {
		return ComposeSnapshot{}, false
	}
	port, err := strconv.Atoi(row[6])
	if err != nil {
		return ComposeSnapshot{}, false
	}
	created, err := strconv.ParseInt(row[9], 10, 64)
	if err != nil {
		return ComposeSnapshot{}, false
	}
	return ComposeSnapshot{
		SnapshotID: row[0], ProjectSlug: row[1], SourceDigest: row[2],
		SnapshotDigest: row[3], SourceCommit: row[4], EdgeService: row[5],
		EdgePort: port, ManifestJSON: row[7], Status: row[8], CreatedAt: created,
	}, true
}

// GetSnapshot implements Backend.
func (p *Postgres) GetSnapshot(id string) (ComposeSnapshot, bool) {
	rows, err := p.query(context.Background(),
		"select "+snapshotColumns+" from cloudiff_executor.multiservice_compose_snapshots where snapshot_id=$1", id)
	if err != nil || len(rows) == 0 {
		return ComposeSnapshot{}, false
	}
	return scanSnapshot(rows[0])
}

// PutSnapshot implements Backend.
func (p *Postgres) PutSnapshot(value ComposeSnapshot) error {
	return p.exec(context.Background(), `insert into cloudiff_executor.multiservice_compose_snapshots (
		snapshot_id, project_slug, source_digest, snapshot_digest, source_commit,
		edge_service, edge_port, manifest_json, status, created_at)
	values ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)
	on conflict (snapshot_id) do update set
		project_slug=excluded.project_slug, source_digest=excluded.source_digest,
		snapshot_digest=excluded.snapshot_digest, source_commit=excluded.source_commit,
		edge_service=excluded.edge_service, edge_port=excluded.edge_port,
		manifest_json=excluded.manifest_json, status=excluded.status`,
		value.SnapshotID, value.ProjectSlug, value.SourceDigest, value.SnapshotDigest,
		value.SourceCommit, value.EdgeService, value.EdgePort, value.ManifestJSON,
		value.Status, value.CreatedAt)
}

// DeleteSnapshot implements Backend.
func (p *Postgres) DeleteSnapshot(id string) error {
	return p.exec(context.Background(),
		"delete from cloudiff_executor.multiservice_compose_snapshots where snapshot_id=$1", id)
}

// SnapshotsByStatus implements Backend.
func (p *Postgres) SnapshotsByStatus(status string) []ComposeSnapshot {
	rows, err := p.query(context.Background(),
		"select "+snapshotColumns+" from cloudiff_executor.multiservice_compose_snapshots "+
			"where status=$1 order by snapshot_id", status)
	if err != nil {
		return []ComposeSnapshot{}
	}
	out := make([]ComposeSnapshot, 0, len(rows))
	for _, row := range rows {
		if snapshot, ok := scanSnapshot(row); ok {
			out = append(out, snapshot)
		}
	}
	return out
}

// ProjectsWithSnapshots implements Backend.
func (p *Postgres) ProjectsWithSnapshots() map[string]bool {
	projects := map[string]bool{}
	rows, err := p.query(context.Background(),
		"select distinct project_slug from cloudiff_executor.multiservice_compose_snapshots where project_slug <> ''")
	if err != nil {
		return projects
	}
	for _, row := range rows {
		if len(row) == 1 && row[0] != "" {
			projects[row[0]] = true
		}
	}
	return projects
}

// --------------------------------------------------------------- promotions ---

// AddPromotion implements Backend.
func (p *Postgres) AddPromotion(value Promotion) error {
	return p.exec(context.Background(), `insert into cloudiff_executor.multiservice_promotions (
		deployment_id, project_slug, from_environment, to_environment,
		snapshot_id, container_identity_digest, promoted_at)
	values ($1,$2,$3,$4,$5,$6,$7)`,
		value.DeploymentID, value.ProjectSlug, value.FromEnvironment, value.ToEnvironment,
		value.SnapshotID, value.ContainerIdentityDigest, value.PromotedAt)
}

// Promotions implements Backend.
func (p *Postgres) Promotions() []Promotion {
	rows, err := p.query(context.Background(),
		"select deployment_id, project_slug, from_environment, to_environment, "+
			"snapshot_id, container_identity_digest, promoted_at "+
			"from cloudiff_executor.multiservice_promotions order by id")
	if err != nil {
		return []Promotion{}
	}
	out := make([]Promotion, 0, len(rows))
	for _, row := range rows {
		if len(row) != 7 {
			continue
		}
		promotedAt, err := strconv.ParseInt(row[6], 10, 64)
		if err != nil {
			continue
		}
		out = append(out, Promotion{
			DeploymentID: row[0], ProjectSlug: row[1], FromEnvironment: row[2],
			ToEnvironment: row[3], SnapshotID: row[4],
			ContainerIdentityDigest: row[5], PromotedAt: promotedAt,
		})
	}
	return out
}

// ---------------------------------------------------------------- utilities ---

func rawOr(value, fallback string) []byte {
	if value == "" {
		return []byte(fallback)
	}
	return []byte(value)
}

func jsonText(value []byte, fallback string) string {
	if len(value) == 0 || string(value) == "null" {
		return fallback
	}
	return string(value)
}
