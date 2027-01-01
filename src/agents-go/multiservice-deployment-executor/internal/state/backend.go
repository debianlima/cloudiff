package state

// Backend is the storage surface the executor depends on.
//
// The JSON document (Store) is the offline/rollback implementation; Postgres is
// the shared, authoritative one. Keeping the interface small and explicit is
// what makes the cutover reversible: the engine never learns which backend it
// is talking to.
type Backend interface {
	// Mode names the backend implementation for logs/health operators.
	Mode() string

	GetDeployment(id string) (Deployment, bool)
	PutDeployment(value Deployment) error
	DeleteDeployment(id string) error
	ListDeployments() []Deployment
	CountByStatus() map[string]int
	RunningBySnapshot(snapshotID string) []Deployment

	GetRuntimeState(project, environment string) (RuntimeState, bool)
	GetRuntimeStateByDeployment(deploymentID string) (RuntimeState, bool)
	PutRuntimeState(value RuntimeState) error
	SetRuntimeStateStatus(deploymentID, status string, updatedAt int64) error
	SetRuntimeStateEnvironmentStatus(project, environment, status string, updatedAt int64) error
	DeleteRuntimeStateByDeployment(deploymentID string) error

	GetSnapshot(id string) (ComposeSnapshot, bool)
	PutSnapshot(value ComposeSnapshot) error
	DeleteSnapshot(id string) error
	SnapshotsByStatus(status string) []ComposeSnapshot
	ProjectsWithSnapshots() map[string]bool

	AddPromotion(value Promotion) error
	Promotions() []Promotion
}

// Backend identification used by /health operators and the startup log.
const (
	ModeJSON     = "json"
	ModePostgres = "postgres"
)

// Mode names the JSON document backend.
func (s *Store) Mode() string { return ModeJSON }

var _ Backend = (*Store)(nil)
