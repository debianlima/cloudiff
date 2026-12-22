// Package state owns the durable canary release ledger.
//
// The Python original keeps two SQLite tables in
// /var/lib/cloudif/production-canary/state.sqlite3:
//
//	releases(id, execution_id UNIQUE, image_id, container_name, status,
//	         created_at, previous_release_id, body_sha256, result_json)
//	state(key PRIMARY KEY, value)   -- only key=current_release_id
//
// The Go executor deliberately keeps the same information without SQLite: a
// single JSON document written with fsync + atomic rename. The document is the
// source of truth; there is exactly one writer process (systemd unit), and the
// file is small (one record per canary execution).
//
// The wire-visible shape of a Release is the same as the Python row (including
// result_json being a JSON *string* when nested in /v1/status).
package state

import (
	"context"
	"errors"
	"fmt"
)

// Schema identifies the on-disk format.
const Schema = "cloudiff.production-canary.state/v1"

// Release lifecycle values, copied from the Python code.
const (
	StatusActive     = "active"
	StatusStandby    = "standby"
	StatusRolledBack = "rolled_back"
)

var (
	// ErrNotFound is returned when a release ID does not exist.
	ErrNotFound = errors.New("state: release not found")
	// ErrDuplicate is returned when an execution_id is committed twice.
	ErrDuplicate = errors.New("state: execution_id already recorded")
	// ErrInvariant reports an inconsistent transition.
	ErrInvariant = errors.New("state: invariant violated")
	// ErrCorrupt reports an unreadable state document.
	ErrCorrupt = errors.New("state: corrupt document")
)

// Release is one canary execution, mirroring the `releases` table.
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

// Snapshot is the full ledger: the `releases` table plus the single
// current_release_id row of the `state` table.
type Snapshot struct {
	Schema           string    `json:"schema"`
	NextReleaseID    int64     `json:"next_release_id"`
	CurrentReleaseID *int64    `json:"current_release_id"`
	Releases         []Release `json:"releases"`
}

// NewSnapshot returns an empty, valid snapshot.
func NewSnapshot() Snapshot {
	return Snapshot{Schema: Schema, NextReleaseID: 1, Releases: []Release{}}
}

// Current returns a copy of the active release, or nil.
func (s Snapshot) Current() *Release {
	if s.CurrentReleaseID == nil {
		return nil
	}
	return s.ByID(*s.CurrentReleaseID)
}

// ByID returns a copy of the release with the given ID, or nil.
func (s Snapshot) ByID(id int64) *Release {
	for i := range s.Releases {
		if s.Releases[i].ID == id {
			r := s.Releases[i]
			return &r
		}
	}
	return nil
}

// ByExecutionID returns a copy of the release with the given execution ID, or nil.
func (s Snapshot) ByExecutionID(executionID string) *Release {
	for i := range s.Releases {
		if s.Releases[i].ExecutionID == executionID {
			r := s.Releases[i]
			return &r
		}
	}
	return nil
}

// Clone returns a deep copy so callers cannot mutate stored state.
func (s Snapshot) Clone() Snapshot {
	out := Snapshot{
		Schema:           s.Schema,
		NextReleaseID:    s.NextReleaseID,
		CurrentReleaseID: cloneID(s.CurrentReleaseID),
		Releases:         make([]Release, len(s.Releases)),
	}
	copy(out.Releases, s.Releases)
	for i := range out.Releases {
		out.Releases[i].PreviousReleaseID = cloneID(out.Releases[i].PreviousReleaseID)
	}
	return out
}

func cloneID(id *int64) *int64 {
	if id == nil {
		return nil
	}
	v := *id
	return &v
}

// Validate checks structural invariants. It is applied on every load so a
// hand-edited or truncated document fails closed instead of corrupting history.
func (s *Snapshot) Validate() error {
	if s.Schema == "" {
		s.Schema = Schema
	}
	if s.Schema != Schema {
		return fmt.Errorf("%w: unsupported schema %q", ErrCorrupt, s.Schema)
	}
	if s.Releases == nil {
		s.Releases = []Release{}
	}
	if s.NextReleaseID < 1 {
		return fmt.Errorf("%w: next_release_id %d < 1", ErrCorrupt, s.NextReleaseID)
	}
	seenID := make(map[int64]struct{}, len(s.Releases))
	seenExec := make(map[string]struct{}, len(s.Releases))
	var maxID int64
	for i, r := range s.Releases {
		if r.ID < 1 {
			return fmt.Errorf("%w: release[%d] has id %d", ErrCorrupt, i, r.ID)
		}
		if _, dup := seenID[r.ID]; dup {
			return fmt.Errorf("%w: duplicate release id %d", ErrCorrupt, r.ID)
		}
		seenID[r.ID] = struct{}{}
		if r.ExecutionID == "" {
			return fmt.Errorf("%w: release %d has empty execution_id", ErrCorrupt, r.ID)
		}
		if _, dup := seenExec[r.ExecutionID]; dup {
			return fmt.Errorf("%w: duplicate execution_id %q", ErrCorrupt, r.ExecutionID)
		}
		seenExec[r.ExecutionID] = struct{}{}
		if r.PreviousReleaseID != nil {
			if _, ok := seenID[*r.PreviousReleaseID]; !ok {
				return fmt.Errorf("%w: release %d points to unknown previous_release_id %d", ErrCorrupt, r.ID, *r.PreviousReleaseID)
			}
		}
		if r.ID > maxID {
			maxID = r.ID
		}
	}
	if s.NextReleaseID <= maxID {
		return fmt.Errorf("%w: next_release_id %d does not exceed max id %d", ErrCorrupt, s.NextReleaseID, maxID)
	}
	if s.CurrentReleaseID != nil {
		if _, ok := seenID[*s.CurrentReleaseID]; !ok {
			return fmt.Errorf("%w: current_release_id %d does not exist", ErrCorrupt, *s.CurrentReleaseID)
		}
	}
	return nil
}

// Store is the persistence port used by the executor service.
type Store interface {
	// Load returns the current ledger.
	Load(ctx context.Context) (Snapshot, error)
	// CommitDeploy appends rel as the new active release, marks the previous
	// active release as standby (if any) and moves current_release_id.
	// It assigns rel.ID and returns the stored record.
	CommitDeploy(ctx context.Context, rel Release) (Release, error)
	// CommitRollback marks fromID as rolled_back, toID as active and moves
	// current_release_id to toID.
	CommitRollback(ctx context.Context, fromID, toID int64) error
}

// ApplyDeploy is the pure transition shared by every store implementation.
func ApplyDeploy(snap *Snapshot, rel Release) (Release, error) {
	if existing := snap.ByExecutionID(rel.ExecutionID); existing != nil {
		return Release{}, fmt.Errorf("%w: %q (release %d)", ErrDuplicate, rel.ExecutionID, existing.ID)
	}
	cur := snap.Current()
	switch {
	case cur == nil && rel.PreviousReleaseID != nil:
		return Release{}, fmt.Errorf("%w: no current release but previous_release_id=%d", ErrInvariant, *rel.PreviousReleaseID)
	case cur != nil && rel.PreviousReleaseID == nil:
		rel.PreviousReleaseID = cloneID(&cur.ID)
	case cur != nil && *rel.PreviousReleaseID != cur.ID:
		return Release{}, fmt.Errorf("%w: previous_release_id=%d but current is %d", ErrInvariant, *rel.PreviousReleaseID, cur.ID)
	}
	if rel.Status == "" {
		rel.Status = StatusActive
	}
	rel.ID = snap.NextReleaseID
	rel.PreviousReleaseID = cloneID(rel.PreviousReleaseID)
	if snap.Releases == nil {
		snap.Releases = []Release{}
	}
	if cur != nil {
		for i := range snap.Releases {
			if snap.Releases[i].ID == cur.ID {
				snap.Releases[i].Status = StatusStandby
			}
		}
	}
	snap.Releases = append(snap.Releases, rel)
	id := rel.ID
	snap.CurrentReleaseID = &id
	snap.NextReleaseID = rel.ID + 1
	return rel, nil
}

// ApplyRollback is the pure transition shared by every store implementation.
func ApplyRollback(snap *Snapshot, fromID, toID int64) error {
	if snap.CurrentReleaseID == nil {
		return fmt.Errorf("%w: no current release", ErrInvariant)
	}
	if *snap.CurrentReleaseID != fromID {
		return fmt.Errorf("%w: current is %d, not %d", ErrInvariant, *snap.CurrentReleaseID, fromID)
	}
	if fromID == toID {
		return fmt.Errorf("%w: cannot roll back release %d onto itself", ErrInvariant, fromID)
	}
	from := snap.ByID(fromID)
	if from == nil {
		return fmt.Errorf("%w: %d", ErrNotFound, fromID)
	}
	to := snap.ByID(toID)
	if to == nil {
		return fmt.Errorf("%w: %d", ErrNotFound, toID)
	}
	for i := range snap.Releases {
		switch snap.Releases[i].ID {
		case fromID:
			snap.Releases[i].Status = StatusRolledBack
		case toID:
			snap.Releases[i].Status = StatusActive
		}
	}
	id := toID
	snap.CurrentReleaseID = &id
	return nil
}
