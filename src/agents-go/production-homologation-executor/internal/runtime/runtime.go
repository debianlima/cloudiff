// Package runtime is the Docker boundary of the executor. Every effect on
// containers goes through Runtime; the production implementation shells out
// to the docker CLI and never uses a shell.
package runtime

import (
	"context"

	"cloudiff.dev/agents/production-homologation-executor/internal/domain"
)

// ImageProof is the result of proving that an artifact image exists and runs
// rootless. ID is the image digest reported by the daemon.
type ImageProof struct {
	ID   string
	User string
}

// ContainerSpec is the hardened, fixed shape of a homologation candidate.
type ContainerSpec struct {
	Name    string
	ImageID string
	User    string
	Tmpfs   string
	Memory  string
	PIDs    int
	CapDrop []string
}

// Runtime is the port the service uses. Implementations must be safe for
// concurrent use: deploy and rollback are serialized by the service, but
// readiness probes call Ping in parallel.
type Runtime interface {
	// Ping verifies the Docker daemon answers.
	Ping(ctx context.Context) error
	// ProveImage inspects the image and rejects non-rootless runtime users.
	ProveImage(ctx context.Context, imageID string) (ImageProof, error)
	// Remove force-removes a container; a missing container is not an error.
	Remove(ctx context.Context, name string) error
	// Create creates (but does not start) the candidate container.
	Create(ctx context.Context, spec ContainerSpec) error
	// Start starts a created container.
	Start(ctx context.Context, name string) error
	// Running reports the container state.
	Running(ctx context.Context, name string) (bool, error)
	// Connect attaches the container to network, optionally with an alias.
	Connect(ctx context.Context, network, name, alias string) error
	// Disconnect detaches the container from network.
	Disconnect(ctx context.Context, network, name string) error
	// Networks lists the networks a container is attached to.
	Networks(ctx context.Context, name string) (map[string]struct{}, error)
	// Smoke fetches the candidate's health endpoint over the publication
	// network and returns its digest.
	Smoke(ctx context.Context, name string) (domain.SmokeProof, error)
}
