package domain

import (
	"encoding/json"
	"fmt"
	"regexp"
)

// Contract identities. The executor is single-tenant by design: one fixed
// slug, one Docker network and one network alias.
const (
	ServiceName = "production-homologation-executor"
	Role        = "homologation"

	DefaultProjectSlug = "atalhos-cloudif-iff1860746"
	DefaultNetwork     = "cloudif-publications"
	DefaultAlias       = "cloudif-prod-homologation"

	ContainerUser   = "65532:65532"
	ContainerPrefix = "cloudif-prod-h-"
	SmokePath       = "/__cloudif_health"
	PublicPathBase  = "/production-homologation/"

	StateVersion = 1

	StatusActive     = "active"
	StatusStandby    = "standby"
	StatusRolledBack = "rolled_back"
)

var (
	// ExecutionIDPattern accepts deploy execution ids: exe_ + 24 lowercase hex.
	ExecutionIDPattern = regexp.MustCompile(`^exe_[0-9a-f]{24}$`)
	// RollbackIDPattern accepts rollback execution ids: rbk_ + 24 lowercase hex.
	RollbackIDPattern = regexp.MustCompile(`^rbk_[0-9a-f]{24}$`)
	// ImageIDPattern accepts immutable image references: sha256: + 64 lowercase hex.
	ImageIDPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
)

// ContainerName derives the disposable container name from the execution id,
// exactly as the Python executor does (last 12 characters).
func ContainerName(executionID string) string {
	suffix := executionID
	if len(suffix) > 12 {
		suffix = suffix[len(suffix)-12:]
	}
	return ContainerPrefix + suffix
}

// Release is one row of the durable release log. It is the on-disk shape of
// state.json and the source of idempotency and rollback decisions.
type Release struct {
	ID                int64           `json:"id"`
	ExecutionID       string          `json:"execution_id"`
	ProjectSlug       string          `json:"project_slug"`
	ImageID           string          `json:"image_id"`
	ContainerName     string          `json:"container_name"`
	Status            string          `json:"status"`
	CreatedAt         int64           `json:"created_at"`
	ActivatedAt       int64           `json:"activated_at"`
	RemovedAt         int64           `json:"removed_at"`
	PreviousReleaseID *int64          `json:"previous_release_id"`
	HealthSHA256      string          `json:"health_sha256"`
	Result            json.RawMessage `json:"result"`
}

// Clone returns a deep-enough copy: the Result slice is cloned so callers can
// never mutate state through an accessor.
func (r Release) Clone() Release {
	out := r
	if r.PreviousReleaseID != nil {
		id := *r.PreviousReleaseID
		out.PreviousReleaseID = &id
	}
	if r.Result != nil {
		out.Result = append(json.RawMessage(nil), r.Result...)
	}
	return out
}

// State is the whole durable state of the executor: the release log plus the
// pointer to the release currently owning the network alias.
type State struct {
	Version          int       `json:"version"`
	CurrentReleaseID *int64    `json:"current_release_id"`
	Releases         []Release `json:"releases"`
}

// NewState returns an empty, valid state.
func NewState() State {
	return State{Version: StateVersion, Releases: []Release{}}
}

// Current returns the active release, or nil when nothing was ever deployed.
func (s *State) Current() *Release {
	if s.CurrentReleaseID == nil {
		return nil
	}
	r := s.ByID(*s.CurrentReleaseID)
	if r == nil {
		return nil
	}
	c := r.Clone()
	return &c
}

// ByID returns a copy of the release with the given id, or nil.
func (s *State) ByID(id int64) *Release {
	for i := range s.Releases {
		if s.Releases[i].ID == id {
			c := s.Releases[i].Clone()
			return &c
		}
	}
	return nil
}

// ByExecutionID returns a copy of the release with the given execution id, or
// nil. This is the idempotency key of POST /v1/deploy.
func (s *State) ByExecutionID(executionID string) *Release {
	for i := range s.Releases {
		if s.Releases[i].ExecutionID == executionID {
			c := s.Releases[i].Clone()
			return &c
		}
	}
	return nil
}

// History returns up to limit releases, newest first.
func (s *State) History(limit int) []Release {
	out := make([]Release, 0, len(s.Releases))
	for i := len(s.Releases) - 1; i >= 0 && len(out) < limit; i-- {
		out = append(out, s.Releases[i].Clone())
	}
	return out
}

// Add appends a release, assigning the next sequential id, and returns the
// stored copy.
func (s *State) Add(r Release) Release {
	var max int64
	for i := range s.Releases {
		if s.Releases[i].ID > max {
			max = s.Releases[i].ID
		}
	}
	r.ID = max + 1
	if len(r.Result) == 0 {
		r.Result = json.RawMessage(`{}`)
	}
	s.Releases = append(s.Releases, r)
	return r.Clone()
}

// SetStatus updates the status of a release.
func (s *State) SetStatus(id int64, status string) bool {
	for i := range s.Releases {
		if s.Releases[i].ID == id {
			s.Releases[i].Status = status
			return true
		}
	}
	return false
}

// SetActivatedAt stamps the activation time of a release.
func (s *State) SetActivatedAt(id, at int64) bool {
	for i := range s.Releases {
		if s.Releases[i].ID == id {
			s.Releases[i].ActivatedAt = at
			return true
		}
	}
	return false
}

// SetRemovedAt stamps the removal time of a release.
func (s *State) SetRemovedAt(id, at int64) bool {
	for i := range s.Releases {
		if s.Releases[i].ID == id {
			s.Releases[i].RemovedAt = at
			return true
		}
	}
	return false
}

// SetCurrent points the state at the given release id.
func (s *State) SetCurrent(id int64) { s.CurrentReleaseID = &id }

// Validate enforces the invariants the service and the file store rely on.
func (s *State) Validate() error {
	if s.Version != StateVersion {
		return fmt.Errorf("unsupported state version %d", s.Version)
	}
	ids := make(map[int64]struct{}, len(s.Releases))
	executions := make(map[string]struct{}, len(s.Releases))
	for i := range s.Releases {
		r := &s.Releases[i]
		if r.ID <= 0 {
			return fmt.Errorf("release at index %d has invalid id %d", i, r.ID)
		}
		if _, dup := ids[r.ID]; dup {
			return fmt.Errorf("duplicate release id %d", r.ID)
		}
		ids[r.ID] = struct{}{}
		if r.ExecutionID == "" {
			return fmt.Errorf("release %d has empty execution_id", r.ID)
		}
		if _, dup := executions[r.ExecutionID]; dup {
			return fmt.Errorf("duplicate execution_id %q", r.ExecutionID)
		}
		executions[r.ExecutionID] = struct{}{}
		switch r.Status {
		case StatusActive, StatusStandby, StatusRolledBack:
		default:
			return fmt.Errorf("release %d has invalid status %q", r.ID, r.Status)
		}
	}
	// References may point to any row; validate them after collecting ids.
	for i := range s.Releases {
		r := &s.Releases[i]
		if r.PreviousReleaseID != nil {
			if _, ok := ids[*r.PreviousReleaseID]; !ok {
				return fmt.Errorf("release %d references unknown previous_release_id %d", r.ID, *r.PreviousReleaseID)
			}
		}
	}
	if s.CurrentReleaseID != nil {
		if _, ok := ids[*s.CurrentReleaseID]; !ok {
			return fmt.Errorf("current_release_id %d not found", *s.CurrentReleaseID)
		}
	}
	return nil
}
