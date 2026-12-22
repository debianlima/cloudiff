// Package engine defines the container effects the preview executor needs.
// Docker is the only production implementation, but the executor depends on
// this interface so it can be tested without a daemon and so Komodo or a
// remote engine can be wired later.
package engine

import (
	"context"
	"errors"
)

// ErrNotFound means the requested image or container does not exist.
var ErrNotFound = errors.New("engine: not found")

// ErrPortNotAssigned means the container has no loopback host port binding.
var ErrPortNotAssigned = errors.New("engine: preview port not assigned")

// ImageInfo is the subset of docker image inspect used by the contract.
type ImageInfo struct {
	ID     string
	User   string
	Labels map[string]string
	// RepoDigests are the registry-qualified digests docker reports for the
	// image (name@sha256:...). The workspace bridge accepts the approved digest
	// either as the local image ID or through this list, because an image built
	// or pulled by tag may keep a different local ID.
	RepoDigests []string
}

// ContainerSpec is the fixed, hardened shape of one preview container.
type ContainerSpec struct {
	Name          string
	ImageID       string
	Network       string
	Alias         string
	ContainerPort int
	Labels        map[string]string
}

// ContainerInfo is the subset of docker container inspect used by the contract.
// HostPort is only assigned for preview containers; bridge containers publish
// no port and are read through InspectContainerState.
type ContainerInfo struct {
	ID       string
	Name     string
	HostPort int
	Running  bool
	// Image is the image ID the container was created from. The workspace
	// bridge compares it with the approved digest.
	Image string
	// Labels are the container config labels.
	Labels map[string]string
	// Networks are the names of the networks the container is attached to.
	Networks []string
}

// ExecResult is the outcome of one command executed inside a container.
type ExecResult struct {
	ExitCode int
	Stdout   string
	Stderr   string
}

// VolumeMount is one bind mount of a workspace bridge container.
type VolumeMount struct {
	Source   string
	Target   string
	ReadOnly bool
}

// BridgeContainerSpec is the fixed, hardened shape of the public workspace
// bridge container (u47 ensure_workspace_bridge): dual-homed on the
// publications network and the preview network, serving port 80 without
// publishing it, running as an unprivileged user with a read-only root and the
// rendered nginx.conf bind-mounted read-only.
type BridgeContainerSpec struct {
	Name          string
	ImageRef      string
	User          string
	Network       string
	NetworkAlias  string
	Labels        map[string]string
	Mounts        []VolumeMount
	Tmpfs         map[string]string
	CapDrop       []string
	CapAdd        []string
	PidsLimit     int64
	MemoryBytes   int64
	NanoCPUs      int64
	RestartPolicy string
}

// Engine performs the Docker operations needed by the executor.
type Engine interface {
	Ping(ctx context.Context) error
	InspectImage(ctx context.Context, ref string) (ImageInfo, error)
	CreateNetwork(ctx context.Context, name string, labels map[string]string) error
	CreateAndStartContainer(ctx context.Context, spec ContainerSpec) (string, error)
	InspectContainer(ctx context.Context, name string) (ContainerInfo, error)
	// InspectContainerState returns the container even when it publishes no
	// host port, which is the normal case for a workspace bridge.
	InspectContainerState(ctx context.Context, name string) (ContainerInfo, error)
	// RunBridgeContainer creates and starts one hardened workspace bridge.
	RunBridgeContainer(ctx context.Context, spec BridgeContainerSpec) (string, error)
	ConnectNetwork(ctx context.Context, network, container string) error
	DisconnectNetwork(ctx context.Context, network, container string) error
	ExecContainer(ctx context.Context, name string, argv []string) (ExecResult, error)
	// ListBridgeContainers returns the containers labelled as public workspace
	// bridges (org.cloudiff.preview-workspace-bridge=true), running or not.
	ListBridgeContainers(ctx context.Context) ([]string, error)
	ListContainerNames(ctx context.Context, all bool) ([]string, error)
	RemoveContainer(ctx context.Context, name string) error
	RemoveNetwork(ctx context.Context, name string) error
	Close() error
}
