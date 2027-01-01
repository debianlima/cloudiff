// Package engine is the Docker port used by the executor.
//
// The Python original shells out to the docker CLI (subprocess). The Go version
// talks to the Docker Engine HTTP API instead, with a context and a timeout per
// call — see MIGRATION.md, "differences". This package holds only the port and
// its value types so the service can be tested without a daemon.
package engine

import (
	"context"
	"errors"
	"time"
)

var (
	// ErrNotFound reports that the object does not exist in the engine.
	ErrNotFound = errors.New("engine: object not found")
	// ErrConflict reports a state conflict (for example, a name already in use).
	ErrConflict = errors.New("engine: conflict")
)

// ImageInfo is the subset of `docker image inspect` the contract uses.
type ImageInfo struct {
	ID   string
	User string
}

// NetworkEndpoint is the per-network attachment view of a container.
type NetworkEndpoint struct {
	IPAddress string
	Aliases   []string
}

// ContainerInfo is the subset of `docker inspect` the contract uses.
type ContainerInfo struct {
	ID        string
	Name      string
	Running   bool
	CreatedAt time.Time
	Networks  map[string]NetworkEndpoint
	Labels    map[string]string
}

// ContainerSummary is the subset of `docker ps` the reconciler needs.
type ContainerSummary struct {
	ID        string
	Name      string
	CreatedAt time.Time
	Labels    map[string]string
}

// ContainerLister is the read-only listing surface used by the crash/orphan
// reconciler. It is deliberately separate from Engine: the deploy/rollback
// state machine has no reason to enumerate containers.
type ContainerLister interface {
	ListContainers(ctx context.Context, labels map[string]string) ([]ContainerSummary, error)
}

// ContainerSpec mirrors the `docker create` flags of the Python original:
//
//	--read-only --user 65532:65532
//	--tmpfs /tmp:rw,noexec,nosuid,size=16m,mode=1777
//	--memory 128m --pids-limit 128
//	--cap-drop ALL --security-opt no-new-privileges
type ContainerSpec struct {
	Name        string
	Image       string
	User        string
	ReadOnly    bool
	Tmpfs       map[string]string
	MemoryBytes int64
	PidsLimit   int64
	CapDrop     []string
	SecurityOpt []string
	Labels      map[string]string
}

// Engine is the Docker surface the executor depends on.
type Engine interface {
	Ping(ctx context.Context) error
	ImageInspect(ctx context.Context, ref string) (ImageInfo, error)
	ContainerInspect(ctx context.Context, name string) (ContainerInfo, error)
	ContainerRemove(ctx context.Context, name string, force bool) error
	ContainerCreate(ctx context.Context, spec ContainerSpec) (string, error)
	ContainerStart(ctx context.Context, name string) error
	NetworkConnect(ctx context.Context, network, container string, aliases []string) error
	NetworkDisconnect(ctx context.Context, network, container string) error
}
