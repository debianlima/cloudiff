// Package state persists preview metadata. The legacy executor kept this in
// SQLite (previews.db); the Go migration is forbidden from adding a new
// SQLite database, so the same rows are stored as a single atomic JSON
// document behind this interface. Docker remains the source of truth for
// whether a preview is actually alive.
package state

import (
	"context"
	"sync"
)

// Route is one path prefix mapping of a preview.
type Route struct {
	PathPrefix  string `json:"pathPrefix"`
	Service     string `json:"service"`
	StripPrefix bool   `json:"stripPrefix"`
}

// Service is one container of a preview. HostPort and ImageValidation are
// internal fields: the legacy API strips them from every JSON response.
type Service struct {
	Service           string         `json:"service"`
	ImageID           string         `json:"image_id"`
	ApplicationDigest string         `json:"application_digest"`
	Port              int            `json:"port"`
	Healthcheck       string         `json:"healthcheck"`
	ContainerName     string         `json:"container_name"`
	ContainerID       string         `json:"container_id"`
	HostPort          int            `json:"host_port"`
	ImageValidation   map[string]any `json:"image_validation,omitempty"`
}

// Preview mirrors one row of the legacy previews table.
type Preview struct {
	PreviewID      string         `json:"preview_id"`
	ProjectSlug    string         `json:"project_slug"`
	BuildJobID     string         `json:"build_job_id"`
	PlanDigest     string         `json:"plan_digest"`
	ConfigRevision int            `json:"config_revision"`
	ArchiveSHA256  string         `json:"archive_sha256"`
	Status         string         `json:"status"`
	Services       []Service      `json:"services_json"`
	Routes         []Route        `json:"routes_json"`
	Error          map[string]any `json:"error_json"`
	CreatedAt      int64          `json:"created_at"`
	ExpiresAt      int64          `json:"expires_at"`
	UpdatedAt      int64          `json:"updated_at"`
}

// Clone returns a deep copy so callers can never mutate stored rows.
func (p Preview) Clone() Preview {
	out := p
	out.Services = append([]Service(nil), p.Services...)
	for i := range out.Services {
		if p.Services[i].ImageValidation != nil {
			out.Services[i].ImageValidation = cloneMap(p.Services[i].ImageValidation)
		}
	}
	out.Routes = append([]Route(nil), p.Routes...)
	out.Error = cloneMap(p.Error)
	return out
}

func cloneMap(in map[string]any) map[string]any {
	if in == nil {
		return nil
	}
	out := make(map[string]any, len(in))
	for k, v := range in {
		if nested, ok := v.(map[string]any); ok {
			out[k] = cloneMap(nested)
			continue
		}
		out[k] = v
	}
	return out
}

// Store is the persistence contract used by the preview service.
type Store interface {
	Get(ctx context.Context, previewID string) (Preview, bool, error)
	Put(ctx context.Context, preview Preview) error
	// ListExpired returns previews with status=running and expires_at <= now.
	ListExpired(ctx context.Context, now int64) ([]Preview, error)
	// PruneTerminal removes non-running previews with updated_at < before.
	PruneTerminal(ctx context.Context, before int64) (int, error)
	// Counts returns the number of previews per status.
	Counts(ctx context.Context) (map[string]int, error)
	Close() error
}

// Memory is an in-memory Store used by tests and by the shadow phase.
type Memory struct {
	mu   sync.RWMutex
	rows map[string]Preview
}

// NewMemory creates an empty in-memory store.
func NewMemory() *Memory { return &Memory{rows: map[string]Preview{}} }

// Get implements Store.
func (m *Memory) Get(_ context.Context, previewID string) (Preview, bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	row, ok := m.rows[previewID]
	if !ok {
		return Preview{}, false, nil
	}
	return row.Clone(), true, nil
}

// Put implements Store.
func (m *Memory) Put(_ context.Context, preview Preview) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.rows[preview.PreviewID] = preview.Clone()
	return nil
}

// ListExpired implements Store.
func (m *Memory) ListExpired(_ context.Context, now int64) ([]Preview, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []Preview
	for _, row := range m.rows {
		if row.Status == "running" && row.ExpiresAt <= now {
			out = append(out, row.Clone())
		}
	}
	return out, nil
}

// PruneTerminal implements Store.
func (m *Memory) PruneTerminal(_ context.Context, before int64) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	removed := 0
	for id, row := range m.rows {
		if row.Status != "running" && row.UpdatedAt < before {
			delete(m.rows, id)
			removed++
		}
	}
	return removed, nil
}

// Counts implements Store.
func (m *Memory) Counts(_ context.Context) (map[string]int, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return countLocked(m.rows), nil
}

// Close implements Store.
func (m *Memory) Close() error { return nil }

func countLocked(rows map[string]Preview) map[string]int {
	counts := map[string]int{}
	for _, row := range rows {
		counts[row.Status]++
	}
	return counts
}
