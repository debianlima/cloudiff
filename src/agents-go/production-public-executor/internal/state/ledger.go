// Package state holds the durable release ledger used by the
// production-public executor. The ledger replaces the Python implementation's
// local SQLite database with an atomically replaced JSON document, so the Go
// agent introduces no new database engine.
package state

import (
	"errors"
	"fmt"
	"sort"
)

// LedgerVersion is the only state document version understood by this binary.
const LedgerVersion = 1

// Release is a successful publication. Its fields mirror the columns of the
// legacy `releases` table and the JSON object exposed by GET /v1/status.
type Release struct {
	ID                int64  `json:"id"`
	ExecutionID       string `json:"execution_id"`
	ImageID           string `json:"image_id"`
	ContainerName     string `json:"container_name"`
	Status            string `json:"status"`
	CreatedAt         int64  `json:"created_at"`
	PreviousReleaseID *int64 `json:"previous_release_id"`
	BodySHA256        string `json:"body_sha256"`
	ResultJSON        string `json:"result_json"`
}

// Pending is a deploy attempt that has reserved a container name but has not
// produced a visible release yet. Pending attempts are intentionally invisible
// to /v1/status: the Python contract only records successful releases. Keeping
// them separate preserves sequential release ids across failed attempts and
// lets startup reconciliation finalize an attempt that crashed after the alias
// switch.
type Pending struct {
	ExecutionID       string `json:"execution_id"`
	ContainerName     string `json:"container_name"`
	ImageID           string `json:"image_id"`
	CreatedAt         int64  `json:"created_at"`
	PreviousReleaseID *int64 `json:"previous_release_id,omitempty"`
}

// Ledger is the on-disk state document.
type Ledger struct {
	Version          int       `json:"version"`
	NextReleaseID    int64     `json:"next_release_id"`
	CurrentReleaseID *int64    `json:"current_release_id"`
	Releases         []Release `json:"releases"`
	Pending          []Pending `json:"pending,omitempty"`
}

// New returns an empty, valid ledger.
func New() *Ledger {
	return &Ledger{
		Version:       LedgerVersion,
		NextReleaseID: 1,
		Releases:      []Release{},
		Pending:       []Pending{},
	}
}

// Normalize repairs fields that are safe to derive. It does not hide
// contradictory data; Validate still rejects that.
func (l *Ledger) Normalize() {
	if l.Version == 0 {
		l.Version = LedgerVersion
	}
	if l.Releases == nil {
		l.Releases = []Release{}
	}
	if l.Pending == nil {
		l.Pending = []Pending{}
	}
	if max := l.MaxReleaseID(); l.NextReleaseID <= max {
		l.NextReleaseID = max + 1
	}
	if l.NextReleaseID < 1 {
		l.NextReleaseID = 1
	}
}

// Validate checks the ledger invariants that keep release ids and rollback
// deterministic.
func (l *Ledger) Validate() error {
	if l == nil {
		return errors.New("ledger is nil")
	}
	if l.Version != LedgerVersion {
		return fmt.Errorf("unsupported ledger version %d", l.Version)
	}
	if l.NextReleaseID < 1 {
		return errors.New("next_release_id must be >= 1")
	}
	ids := make(map[int64]struct{}, len(l.Releases))
	execIDs := make(map[string]struct{}, len(l.Releases)+len(l.Pending))
	for i, r := range l.Releases {
		if r.ID <= 0 {
			return fmt.Errorf("releases[%d]: id must be positive", i)
		}
		if _, dup := ids[r.ID]; dup {
			return fmt.Errorf("releases[%d]: duplicate id %d", i, r.ID)
		}
		ids[r.ID] = struct{}{}
		if r.ExecutionID == "" {
			return fmt.Errorf("releases[%d]: execution_id is empty", i)
		}
		if _, dup := execIDs[r.ExecutionID]; dup {
			return fmt.Errorf("releases[%d]: duplicate execution_id %q", i, r.ExecutionID)
		}
		execIDs[r.ExecutionID] = struct{}{}
		if r.ContainerName == "" {
			return fmt.Errorf("releases[%d]: container_name is empty", i)
		}
		if r.Status == "" {
			return fmt.Errorf("releases[%d]: status is empty", i)
		}
		if r.ID >= l.NextReleaseID {
			return fmt.Errorf("releases[%d]: id %d is not below next_release_id %d", i, r.ID, l.NextReleaseID)
		}
	}
	for i, p := range l.Pending {
		if p.ExecutionID == "" {
			return fmt.Errorf("pending[%d]: execution_id is empty", i)
		}
		if _, dup := execIDs[p.ExecutionID]; dup {
			return fmt.Errorf("pending[%d]: execution_id %q already recorded", i, p.ExecutionID)
		}
		execIDs[p.ExecutionID] = struct{}{}
		if p.ContainerName == "" {
			return fmt.Errorf("pending[%d]: container_name is empty", i)
		}
	}
	if l.CurrentReleaseID != nil {
		if _, ok := ids[*l.CurrentReleaseID]; !ok {
			return fmt.Errorf("current_release_id %d does not exist", *l.CurrentReleaseID)
		}
	}
	return nil
}

// MaxReleaseID returns the largest visible release id, or 0.
func (l *Ledger) MaxReleaseID() int64 {
	var max int64
	for _, r := range l.Releases {
		if r.ID > max {
			max = r.ID
		}
	}
	return max
}

// ReleaseByID returns a copy-search result pointer into the ledger, or nil.
func (l *Ledger) ReleaseByID(id int64) *Release {
	for i := range l.Releases {
		if l.Releases[i].ID == id {
			return &l.Releases[i]
		}
	}
	return nil
}

// ReleaseByExecutionID returns the release recorded for an execution id.
func (l *Ledger) ReleaseByExecutionID(executionID string) *Release {
	for i := range l.Releases {
		if l.Releases[i].ExecutionID == executionID {
			return &l.Releases[i]
		}
	}
	return nil
}

// PendingByExecutionID returns the in-flight attempt for an execution id.
func (l *Ledger) PendingByExecutionID(executionID string) *Pending {
	for i := range l.Pending {
		if l.Pending[i].ExecutionID == executionID {
			return &l.Pending[i]
		}
	}
	return nil
}

// CurrentRelease returns the release currently selected in the ledger, or nil.
func (l *Ledger) CurrentRelease() *Release {
	if l.CurrentReleaseID == nil {
		return nil
	}
	return l.ReleaseByID(*l.CurrentReleaseID)
}

// AddPending appends an attempt and reports whether it was added.
func (l *Ledger) AddPending(p Pending) error {
	if l.PendingByExecutionID(p.ExecutionID) != nil {
		return fmt.Errorf("pending execution_id %q already exists", p.ExecutionID)
	}
	l.Pending = append(l.Pending, p)
	return nil
}

// RemovePending deletes an attempt by execution id.
func (l *Ledger) RemovePending(executionID string) bool {
	for i := range l.Pending {
		if l.Pending[i].ExecutionID == executionID {
			l.Pending = append(l.Pending[:i], l.Pending[i+1:]...)
			return true
		}
	}
	return false
}

// AddRelease appends a successful release. The caller is responsible for
// assigning ID and advancing NextReleaseID through ReserveReleaseID.
func (l *Ledger) AddRelease(r Release) error {
	if l.ReleaseByID(r.ID) != nil {
		return fmt.Errorf("release id %d already exists", r.ID)
	}
	if l.ReleaseByExecutionID(r.ExecutionID) != nil {
		return fmt.Errorf("release execution_id %q already exists", r.ExecutionID)
	}
	l.Releases = append(l.Releases, r)
	return nil
}

// ReserveReleaseID allocates the next visible release id. Failed attempts must
// not call this, so visible ids stay sequential like SQLite AUTOINCREMENT.
func (l *Ledger) ReserveReleaseID() int64 {
	id := l.NextReleaseID
	if id < 1 {
		id = 1
	}
	l.NextReleaseID = id + 1
	return id
}

// History returns the most recent releases first, limited to limit entries.
func (l *Ledger) History(limit int) []Release {
	out := append([]Release(nil), l.Releases...)
	sort.Slice(out, func(i, j int) bool { return out[i].ID > out[j].ID })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	if out == nil {
		out = []Release{}
	}
	return out
}
