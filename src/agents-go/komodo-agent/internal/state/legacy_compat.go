package state

import (
	"context"
	"database/sql"
	"errors"
)

// Legacy readers/writer contracts used by the Komodo handlers ported from the
// Python sidecar. The full runtime store is the authoritative surface; these
// interfaces keep the handlers narrow and testable.
type BaseStateReader interface {
	GetProjectBaseState(ctx context.Context, project string) (ProjectBaseState, error)
}

type PreviewStateReader interface {
	GetProjectPreviewState(ctx context.Context, project string) (ProjectPreviewState, error)
}

type ProductionReleaseReader interface {
	GetProductionRelease(ctx context.Context, project string, publicationNumber int) (ProductionRelease, error)
}

type IntegrationBindingWriter interface {
	UpsertIntegrationBinding(ctx context.Context, i Integration) error
}

// ProductionRelease is the read projection expected by the legacy release
// status route. The full row lives in StageProductionRelease.
type ProductionRelease struct {
	Project           string `json:"project"`
	PublicNumber      int    `json:"public_number"`
	PublicationNumber int    `json:"publication_number"`
	DeployNumber      int    `json:"deploy_number"`
	Container         string `json:"container"`
	Status            string `json:"status"`
	IsActive          bool   `json:"is_active"`
}

func (m *Memory) SeedBaseState(row ProjectBaseState) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.baseStates == nil {
		m.baseStates = map[string]ProjectBaseState{}
	}
	m.baseStates[row.Project] = row
}

func (m *Memory) SeedPreviewState(row ProjectPreviewState) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.previewStates == nil {
		m.previewStates = map[string]ProjectPreviewState{}
	}
	m.previewStates[row.Project] = row
}

func (m *Memory) SeedProductionRelease(row ProductionRelease) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.stageReleases == nil {
		m.stageReleases = map[stageReleaseKey]StageProductionRelease{}
	}
	rel := StageProductionRelease{
		Project: row.Project, PublicNumber: row.PublicNumber,
		PublicationNumber: row.PublicationNumber, Container: row.Container,
		Status: row.Status,
	}
	if row.IsActive {
		rel.IsActive = 1
	}
	if row.DeployNumber != 0 {
		d := row.DeployNumber
		rel.DeployNumber = &d
	}
	m.stageReleases[stageReleaseKey{Project: row.Project, PublicationNumber: row.PublicationNumber}] = rel
}

func (m *Memory) GetProductionRelease(_ context.Context, project string, publicationNumber int) (ProductionRelease, error) {
	rel, err := m.GetStageProductionRelease(context.Background(), project, publicationNumber)
	if err != nil {
		return ProductionRelease{}, err
	}
	if rel.Status != "ready" {
		return ProductionRelease{}, ErrNotFound
	}
	out := ProductionRelease{
		Project: rel.Project, PublicNumber: rel.PublicNumber,
		PublicationNumber: rel.PublicationNumber, Container: rel.Container,
		Status: rel.Status, IsActive: rel.IsActive == 1,
	}
	if rel.DeployNumber != nil {
		out.DeployNumber = *rel.DeployNumber
	}
	return out, nil
}

// UpsertIntegrationBinding updates only the legacy binding columns, preserving
// the runtime extension columns on an existing row.
func (m *Memory) UpsertIntegrationBinding(_ context.Context, i Integration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.integrations == nil {
		m.integrations = map[string]Integration{}
	}
	cur := m.integrations[i.Project]
	cur.Project = i.Project
	cur.Tenant = i.Tenant
	cur.RepoName = i.RepoName
	cur.RepoURL = i.RepoURL
	cur.StackName = i.StackName
	cur.StackID = i.StackID
	cur.RepoID = i.RepoID
	cur.ServerID = i.ServerID
	cur.ServerName = i.ServerName
	cur.Status = i.Status
	cur.Message = i.Message
	cur.UpdatedAt = i.UpdatedAt
	m.integrations[i.Project] = cur
	return nil
}

func (p *Postgres) GetProductionRelease(ctx context.Context, project string, publicationNumber int) (ProductionRelease, error) {
	rel, err := p.GetStageProductionRelease(ctx, project, publicationNumber)
	if err != nil {
		return ProductionRelease{}, err
	}
	if rel.Status != "ready" {
		return ProductionRelease{}, ErrNotFound
	}
	out := ProductionRelease{
		Project: rel.Project, PublicNumber: rel.PublicNumber,
		PublicationNumber: rel.PublicationNumber, Container: rel.Container,
		Status: rel.Status, IsActive: rel.IsActive == 1,
	}
	if rel.DeployNumber != nil {
		out.DeployNumber = *rel.DeployNumber
	}
	return out, nil
}

func (p *Postgres) UpsertIntegrationBinding(ctx context.Context, i Integration) error {
	const query = `insert into ` + schemaName + `.integrations
		(project, tenant, repo_name, repo_url, stack_name, stack_id, repo_id,
		 server_id, server_name, status, message, updated_at)
		values ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)
		on conflict (project) do update set
		 tenant=excluded.tenant, repo_name=excluded.repo_name, repo_url=excluded.repo_url,
		 stack_name=excluded.stack_name, stack_id=excluded.stack_id, repo_id=excluded.repo_id,
		 server_id=excluded.server_id, server_name=excluded.server_name, status=excluded.status,
		 message=excluded.message, updated_at=excluded.updated_at`
	_, err := p.db.ExecContext(ctx, query,
		i.Project, i.Tenant, i.RepoName, i.RepoURL, i.StackName, i.StackID,
		i.RepoID, i.ServerID, i.ServerName, i.Status, i.Message, i.UpdatedAt)
	if err != nil && errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	return err
}
