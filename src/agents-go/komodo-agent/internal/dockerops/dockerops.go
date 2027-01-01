// Package dockerops defines the Docker write operations the komodo-agent is
// allowed to perform and implements them on top of the hostcmd runner.
//
// Every operation maps to a fixed `docker` argv assembled from constants and
// validated fields: no shell, no interpolation, no caller-supplied flags. Each
// command runs through hostcmd.Runner with a bounded timeout and an empty
// stdin.
//
// Safety rules enforced by this package:
//
//   - Container references (names or IDs), image repositories/tags, networks
//     and host paths must pass both a syntax regexp and the compiled Policy
//     allowlist. The zero Policy allows nothing (fail closed).
//   - Rejected inputs are never echoed in errors, so a secret accidentally
//     passed as a name cannot leak through an error string or a log line.
//   - Secret values are never accepted as fields. Run can forward environment
//     variable names (--env KEY, value inherited from the agent environment)
//     or env files (--env-file PATH); Build can forward build-arg names
//     (--build-arg KEY) only. The optional logger records just the operation,
//     exit code and duration, never argv, refs or process output.
package dockerops

import "context"

// Binary is the only executable this package invokes.
const Binary = "docker"

// MaxGraceSeconds bounds the stop/restart grace period accepted by Stop and
// Restart.
const MaxGraceSeconds = 300

// Operation names used in errors, logs and Fake failure injection.
const (
	OpInspectContainer  = "InspectContainer"
	OpInspectImage      = "InspectImage"
	OpRun               = "Run"
	OpStart             = "Start"
	OpStop              = "Stop"
	OpRestart           = "Restart"
	OpRemove            = "Remove"
	OpCommit            = "Commit"
	OpBuild             = "Build"
	OpNetworkConnect    = "NetworkConnect"
	OpNetworkDisconnect = "NetworkDisconnect"
)

// DockerOps is the Docker write surface shared by the host implementation
// (HostOps) and the in-memory test double (Fake).
type DockerOps interface {
	// InspectContainer returns the typed inspect view of one container.
	InspectContainer(ctx context.Context, ref string) (ContainerInspect, error)
	// InspectImage returns the typed inspect view of one image.
	InspectImage(ctx context.Context, ref string) (ImageInspect, error)
	// Run starts a detached container and returns its ID.
	Run(ctx context.Context, spec RunSpec) (RunResult, error)
	// Start starts a stopped container.
	Start(ctx context.Context, ref string) error
	// Stop stops a container after at most graceSeconds (0 keeps the docker
	// default grace period).
	Stop(ctx context.Context, ref string, graceSeconds int) error
	// Restart restarts a container after at most graceSeconds (0 keeps the
	// docker default grace period).
	Restart(ctx context.Context, ref string, graceSeconds int) error
	// Remove deletes a container.
	Remove(ctx context.Context, ref string, opts RemoveOptions) error
	// Commit snapshots a container into an explicit image tag and returns the
	// image ID (sha256:<64 hex>).
	Commit(ctx context.Context, spec CommitSpec) (string, error)
	// Build builds an explicit image tag from an allowlisted host context
	// directory and returns the image ID (sha256:<64 hex>).
	Build(ctx context.Context, spec BuildSpec) (string, error)
	// NetworkConnect attaches a container to a network, optionally with
	// network aliases.
	NetworkConnect(ctx context.Context, spec NetworkConnectSpec) error
	// NetworkDisconnect detaches a container from a network.
	NetworkDisconnect(ctx context.Context, spec NetworkDisconnectSpec) error
}
