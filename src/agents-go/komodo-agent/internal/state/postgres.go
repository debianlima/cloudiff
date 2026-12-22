package state

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

const schemaName = "cloudiff_executor"

// DB is the subset of *sql.DB used by the PostgreSQL store. Keeping it small
// lets tests exercise the adapter with a fake driver.
type DB interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	BeginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error)
	PingContext(ctx context.Context) error
	Close() error
}

// Postgres is the authoritative audit/integration store.
type Postgres struct {
	db DB
}

// NewPostgresWithDB wraps an existing handle (tests, or an operator-provided
// database/sql pool).
func NewPostgresWithDB(db DB) *Postgres { return &Postgres{db: db} }

// OpenPostgres opens and verifies a PostgreSQL pool. The driver must be linked
// into the binary (for example github.com/jackc/pgx/v5/stdlib registered as
// "pgx"); when it is not, ErrDriverNotAvailable is returned explicitly instead
// of silently degrading.
func OpenPostgres(driver, dsn string) (*Postgres, error) {
	driver = strings.TrimSpace(driver)
	if driver == "" {
		driver = "pgx"
	}
	if strings.TrimSpace(dsn) == "" {
		return nil, errors.New("postgres DSN is empty")
	}
	db, err := sql.Open(driver, dsn)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "unknown driver") {
			return nil, fmt.Errorf("%w: %s", ErrDriverNotAvailable, driver)
		}
		return nil, fmt.Errorf("open postgres: %w", err)
	}
	db.SetMaxOpenConns(4)
	db.SetMaxIdleConns(2)
	db.SetConnMaxLifetime(30 * time.Minute)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("ping postgres: %w", err)
	}
	return &Postgres{db: db}, nil
}

// Mode implements Store.
func (p *Postgres) Mode() string { return "postgres" }

// Authoritative implements Store.
func (p *Postgres) Authoritative() bool { return true }

// Ping implements Store.
func (p *Postgres) Ping(ctx context.Context) error {
	rows, err := p.db.QueryContext(ctx, "select 1")
	if err != nil {
		return err
	}
	defer rows.Close()
	if !rows.Next() {
		return errors.New("postgres ping returned no row")
	}
	var one int
	if err := rows.Scan(&one); err != nil {
		return err
	}
	return rows.Err()
}

// ListDeployments implements Store.
func (p *Postgres) ListDeployments(ctx context.Context, project string, limit int) ([]Deployment, error) {
	limit = ClampLimit(limit)
	const cols = `id, created_at, project, tenant, actor, action, status,
		stack_id, stack_name, repo_id, repo_name, message, request_json, response_json`
	var (
		query string
		args  []any
	)
	if project != "" {
		query = "select " + cols + " from " + schemaName + ".deployments where project=$1 order by id desc limit $2"
		args = []any{project, limit}
	} else {
		query = "select " + cols + " from " + schemaName + ".deployments order by id desc limit $1"
		args = []any{limit}
	}
	rows, err := p.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]Deployment, 0, limit)
	for rows.Next() {
		var d Deployment
		var tenant, actor, stackID, stackName, repoID, repoName, message, request, response sql.NullString
		if err := rows.Scan(
			&d.ID, &d.CreatedAt, &d.Project, &tenant, &actor, &d.Action, &d.Status,
			&stackID, &stackName, &repoID, &repoName, &message, &request, &response,
		); err != nil {
			return nil, err
		}
		d.Tenant = tenant.String
		d.Actor = actor.String
		d.StackID = stackID.String
		d.StackName = stackName.String
		d.RepoID = repoID.String
		d.RepoName = repoName.String
		d.Message = message.String
		d.RequestJSON = request.String
		d.ResponseJSON = response.String
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// GetIntegration implements Store.
func (p *Postgres) GetIntegration(ctx context.Context, project string) (Integration, error) {
	const query = `select project, tenant, repo_name, repo_url, stack_name, stack_id,
		repo_id, server_id, server_name, status, message, updated_at,
		public_number, active_deploy, runtime_template, php_version
		from ` + schemaName + `.integrations where project=$1`
	rows, err := p.db.QueryContext(ctx, query, project)
	if err != nil {
		return Integration{}, err
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return Integration{}, err
		}
		return Integration{}, ErrNotFound
	}
	var i Integration
	var tenant, repoName, repoURL, stackName, stackID, repoID, serverID, serverName, status, message, updatedAt sql.NullString
	var publicNumber, activeDeploy sql.NullInt64
	var runtimeTemplate, phpVersion sql.NullString
	if err := rows.Scan(&i.Project, &tenant, &repoName, &repoURL, &stackName, &stackID,
		&repoID, &serverID, &serverName, &status, &message, &updatedAt,
		&publicNumber, &activeDeploy, &runtimeTemplate, &phpVersion); err != nil {
		return Integration{}, err
	}
	i.Tenant = tenant.String
	i.RepoName = repoName.String
	i.RepoURL = repoURL.String
	i.StackName = stackName.String
	i.StackID = stackID.String
	i.RepoID = repoID.String
	i.ServerID = serverID.String
	i.ServerName = serverName.String
	i.Status = status.String
	i.Message = message.String
	i.UpdatedAt = updatedAt.String
	i.PublicNumber = int(publicNumber.Int64)
	i.ActiveDeploy = int(activeDeploy.Int64)
	i.RuntimeTemplate = runtimeTemplate.String
	i.PHPVersion = phpVersion.String
	return i, nil
}

// UpsertIntegration writes a legacy integration binding into PostgreSQL. It is
// used only by the one-shot backfill command, never on the request path.
func (p *Postgres) UpsertIntegration(ctx context.Context, i Integration) error {
	const query = `insert into ` + schemaName + `.integrations
		(project, tenant, repo_name, repo_url, stack_name, stack_id, repo_id,
		 server_id, server_name, status, message, updated_at,
		 public_number, active_deploy, runtime_template, php_version)
		values ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16)
		on conflict (project) do update set
		 tenant=excluded.tenant, repo_name=excluded.repo_name, repo_url=excluded.repo_url,
		 stack_name=excluded.stack_name, stack_id=excluded.stack_id, repo_id=excluded.repo_id,
		 server_id=excluded.server_id, server_name=excluded.server_name, status=excluded.status,
		 message=excluded.message, updated_at=excluded.updated_at,
		 public_number=excluded.public_number, active_deploy=excluded.active_deploy,
		 runtime_template=excluded.runtime_template, php_version=excluded.php_version`
	_, err := p.db.ExecContext(ctx, query,
		i.Project, i.Tenant, i.RepoName, i.RepoURL, i.StackName, i.StackID,
		i.RepoID, i.ServerID, i.ServerName, i.Status, i.Message, i.UpdatedAt,
		i.PublicNumber, i.ActiveDeploy, i.RuntimeTemplate, i.PHPVersion)
	return err
}

// AppendDeployment implements Store.
func (p *Postgres) AppendDeployment(ctx context.Context, d Deployment) (int64, error) {
	if d.CreatedAt == "" {
		d.CreatedAt = Now()
	}
	const query = `insert into ` + schemaName + `.deployments
		(created_at, project, tenant, actor, action, status, stack_id, stack_name,
		 repo_id, repo_name, message, request_json, response_json)
		values ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13) returning id`
	rows, err := p.db.QueryContext(ctx, query,
		d.CreatedAt, d.Project, d.Tenant, d.Actor, d.Action, d.Status, d.StackID,
		d.StackName, d.RepoID, d.RepoName, d.Message, d.RequestJSON, d.ResponseJSON)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return 0, err
		}
		return 0, errors.New("insert deployment returned no id")
	}
	var id int64
	if err := rows.Scan(&id); err != nil {
		return 0, err
	}
	return id, nil
}

// Close implements Store.
func (p *Postgres) Close() error { return p.db.Close() }

// Open selects the configured backend.
func Open(mode string, dsn, driver, auditPath string) (Store, error) {
	switch StateMode(mode) {
	case StateMemory, "":
		return NewMemory(), nil
	case StateJSONL:
		return OpenJSONL(auditPath, 0)
	case StatePostgres:
		return OpenPostgres(driver, dsn)
	case StateAuto:
		if strings.TrimSpace(dsn) != "" {
			return OpenPostgres(driver, dsn)
		}
		return OpenJSONL(auditPath, 0)
	default:
		return nil, fmt.Errorf("unknown state mode %q", mode)
	}
}

// StateMode avoids importing config from state (keeps the packages acyclic).
type StateMode string

const (
	StateAuto     StateMode = "auto"
	StateMemory   StateMode = "memory"
	StateJSONL    StateMode = "jsonl"
	StatePostgres StateMode = "postgres"
)
