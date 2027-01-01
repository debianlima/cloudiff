// Package docker isolates every Docker side effect behind an interface so the
// executor can be tested without a daemon. The production implementation shells
// out to the docker CLI; no daemon SDK or cgo is required.
package docker

import "context"

// Label keys written on containers created by this executor. They follow the
// platform convention already used by the Komodo agent (`cloudif.*`).
const (
	LabelProject           = "cloudif.project"
	LabelStage             = "cloudif.stage"
	LabelRole              = "cloudif.role"
	LabelExecutionID       = "cloudif.execution_id"
	LabelImageID           = "cloudif.image_id"
	LabelPreviousReleaseID = "cloudif.previous_release_id"
	LabelCreatedAt         = "cloudif.created_at"
	LabelManagedBy         = "cloudif.managed_by"

	StageProductionPublic = "production-public"
	RoleProductionPublic  = "production-public-web"
	ManagedBy             = "cloudif-production-public-executor-go"
)

// Endpoint is a container's attachment to one Docker network.
type Endpoint struct {
	IPAddress string
	Aliases   []string
	Connected bool
}

// Container is the subset of `docker inspect` the executor needs.
type Container struct {
	ID        string
	Name      string
	Image     string
	ImageID   string
	State     string
	Running   bool
	Labels    map[string]string
	Endpoints map[string]Endpoint
}

// Image is the subset of `docker image inspect` the executor needs.
type Image struct {
	ID   string
	User string
}

// CreateSpec describes the hardened container created for a release. The
// executor fills every field; nothing is inherited from the image.
type CreateSpec struct {
	Name         string
	Image        string
	User         string
	ReadOnly     bool
	Tmpfs        []string
	Memory       string
	PidsLimit    int
	CapDrop      []string
	SecurityOpts []string
	Labels       map[string]string
}

// Runtime is the complete Docker surface used by the service. Read-only calls
// are idempotent and may be retried by implementations; mutating calls must
// not be retried automatically.
type Runtime interface {
	Ping(ctx context.Context) error
	InspectImage(ctx context.Context, imageID string) (Image, error)
	InspectContainer(ctx context.Context, name string) (Container, error)
	ListContainers(ctx context.Context, filters map[string]string) ([]Container, error)
	CreateContainer(ctx context.Context, spec CreateSpec) error
	StartContainer(ctx context.Context, name string) error
	RemoveContainer(ctx context.Context, name string) error
	ConnectNetwork(ctx context.Context, network, container string, aliases []string) error
	DisconnectNetwork(ctx context.Context, network, container string) error
}
