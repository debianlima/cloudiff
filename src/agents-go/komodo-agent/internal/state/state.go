// Package state defines the durable audit interface used by the agent.
//
// The legacy agent kept a multi-gigabyte SQLite file. The Go agent never opens
// it and never creates another SQLite database: the production implementation
// is PostgreSQL (schema cloudiff_executor) and the only local option is an
// append-only JSONL audit sink explicitly marked non-authoritative.
package state

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Common store errors.
var (
	// ErrNotFound is returned when a row does not exist.
	ErrNotFound = errors.New("state: not found")
	// ErrUnsupported is returned when a store cannot serve an operation.
	ErrUnsupported = errors.New("state: operation not supported by this backend")
	// ErrDriverNotAvailable means the configured database/sql driver was not
	// linked into the binary.
	ErrDriverNotAvailable = errors.New("state: database/sql driver not available in this build")
)

// Integration mirrors the legacy `integrations` row. It is the project ->
// Komodo resource binding.
type Integration struct {
	Project    string `json:"project"`
	Tenant     string `json:"tenant"`
	RepoName   string `json:"repo_name"`
	RepoURL    string `json:"repo_url"`
	StackName  string `json:"stack_name"`
	StackID    string `json:"stack_id"`
	RepoID     string `json:"repo_id"`
	ServerID   string `json:"server_id"`
	ServerName string `json:"server_name"`
	Status     string `json:"status"`
	Message    string `json:"message"`
	UpdatedAt  string `json:"updated_at"`
	// Legacy integration extensions. They are nullable in SQLite and defaulted
	// in PostgreSQL so the status/ensure routes can preserve the same view.
	PublicNumber    int    `json:"public_number"`
	ActiveDeploy    int    `json:"active_deploy"`
	RuntimeTemplate string `json:"runtime_template"`
	PHPVersion      string `json:"php_version"`
}

// Deployment mirrors the legacy `deployments` audit row. request_json and
// response_json stay as strings on purpose: the legacy contract exposed them
// that way.
type Deployment struct {
	ID           int64  `json:"id"`
	CreatedAt    string `json:"created_at"`
	Project      string `json:"project"`
	Tenant       string `json:"tenant"`
	Actor        string `json:"actor"`
	Action       string `json:"action"`
	Status       string `json:"status"`
	StackID      string `json:"stack_id"`
	StackName    string `json:"stack_name"`
	RepoID       string `json:"repo_id"`
	RepoName     string `json:"repo_name"`
	Message      string `json:"message"`
	RequestJSON  string `json:"request_json"`
	ResponseJSON string `json:"response_json"`
}

// Store is the audit/state surface used by handlers.
type Store interface {
	// Mode is the configured backend name.
	Mode() string
	// Authoritative reports whether the backend is a source of truth.
	Authoritative() bool
	// Ping verifies the backend is usable.
	Ping(ctx context.Context) error
	// ListDeployments returns newest-first audit rows.
	ListDeployments(ctx context.Context, project string, limit int) ([]Deployment, error)
	// GetIntegration returns the binding for a project.
	GetIntegration(ctx context.Context, project string) (Integration, error)
	// AppendDeployment writes an audit row and returns its id.
	AppendDeployment(ctx context.Context, d Deployment) (int64, error)
	// Close releases resources.
	Close() error

	// ProjectRuntimeStore covers the six tables added by
	// sql/0003_project_runtime_state.sql. JSONL returns ErrUnsupported for
	// every method so handlers answer 503 instead of faking state.
	ProjectRuntimeStore
}

// UnavailableError wraps a backend failure so handlers can answer 503 with a
// typed, non-secret reason.
type UnavailableError struct {
	Mode string
	Op   string
	Err  error
}

func (e *UnavailableError) Error() string {
	return fmt.Sprintf("state %s unavailable during %s: %v", e.Mode, e.Op, e.Err)
}

func (e *UnavailableError) Unwrap() error { return e.Err }

// Classify returns a short, safe error class for JSON responses.
func Classify(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, ErrNotFound):
		return "not_found"
	case errors.Is(err, ErrUnsupported):
		return "unsupported"
	case errors.Is(err, ErrConflict):
		return "conflict"
	case errors.Is(err, ErrInvalid):
		return "invalid_argument"
	case errors.Is(err, ErrDriverNotAvailable):
		return "driver_not_available"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	default:
		return "unavailable"
	}
}

// ClampLimit keeps audit queries inside the legacy 1..100 window.
func ClampLimit(limit int) int {
	if limit <= 0 {
		return 100
	}
	if limit > 100 {
		return 100
	}
	return limit
}

// Now returns the legacy timestamp format used in audit rows.
func Now() string { return time.Now().Format("2006-01-02T15:04:05-0700") }

// NormalizeProject applies the legacy safe_slug transformation.
func NormalizeProject(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), ".-_")
	if len(out) > 80 {
		out = out[:80]
	}
	if out == "" {
		return "unknown"
	}
	return out
}
