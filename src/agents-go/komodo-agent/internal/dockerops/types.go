package dockerops

import "time"

// ContainerInspect is the typed subset of `docker inspect --type=container`
// consumed by the agent. Config.Env is deliberately absent: docker inspect
// returns environment values verbatim and they may contain secrets.
type ContainerInspect struct {
	ID              string                   `json:"Id"`
	Name            string                   `json:"Name"`
	Created         string                   `json:"Created"`
	Image           string                   `json:"Image"`
	State           ContainerState           `json:"State"`
	RestartCount    int                      `json:"RestartCount"`
	Config          ContainerConfig          `json:"Config"`
	NetworkSettings ContainerNetworkSettings `json:"NetworkSettings"`
	Mounts          []Mount                  `json:"Mounts"`
}

// ContainerState is the subset of .State used for reconciliation. Health is
// nil when the container defines no health check.
type ContainerState struct {
	Status     string       `json:"Status"`
	Running    bool         `json:"Running"`
	Paused     bool         `json:"Paused"`
	Restarting bool         `json:"Restarting"`
	OOMKilled  bool         `json:"OOMKilled"`
	Dead       bool         `json:"Dead"`
	Pid        int          `json:"Pid"`
	ExitCode   int          `json:"ExitCode"`
	Error      string       `json:"Error"`
	StartedAt  string       `json:"StartedAt"`
	FinishedAt string       `json:"FinishedAt"`
	Health     *HealthState `json:"Health,omitempty"`
}

// HealthState is the health marker docker renders for a container.
type HealthState struct {
	Status        string `json:"Status"`
	FailingStreak int    `json:"FailingStreak"`
}

// ContainerConfig is the safe subset of .Config. Env is intentionally omitted.
type ContainerConfig struct {
	Image      string            `json:"Image"`
	Labels     map[string]string `json:"Labels"`
	Cmd        []string          `json:"Cmd,omitempty"`
	Entrypoint []string          `json:"Entrypoint,omitempty"`
	WorkingDir string            `json:"WorkingDir,omitempty"`
}

// ContainerNetworkSettings is the subset of .NetworkSettings used by the agent.
type ContainerNetworkSettings struct {
	Networks map[string]ContainerNetwork `json:"Networks"`
	Ports    map[string][]PortBinding    `json:"Ports"`
}

// ContainerNetwork is one network attachment of a container.
type ContainerNetwork struct {
	NetworkID  string   `json:"NetworkID"`
	IPAddress  string   `json:"IPAddress"`
	Gateway    string   `json:"Gateway"`
	MacAddress string   `json:"MacAddress"`
	Aliases    []string `json:"Aliases"`
}

// PortBinding is one published port mapping.
type PortBinding struct {
	HostIP   string `json:"HostIp"`
	HostPort string `json:"HostPort"`
}

// Mount is one container mount.
type Mount struct {
	Type        string `json:"Type"`
	Source      string `json:"Source"`
	Destination string `json:"Destination"`
	RW          bool   `json:"RW"`
	Mode        string `json:"Mode,omitempty"`
}

// ImageInspect is the typed subset of `docker image inspect`. Config.Env is
// deliberately absent for the same reason as ContainerInspect.Config.Env.
type ImageInspect struct {
	ID           string      `json:"Id"`
	RepoTags     []string    `json:"RepoTags"`
	RepoDigests  []string    `json:"RepoDigests"`
	Created      string      `json:"Created"`
	Size         int64       `json:"Size"`
	Architecture string      `json:"Architecture"`
	OS           string      `json:"Os"`
	Config       ImageConfig `json:"Config"`
}

// ImageConfig is the safe subset of an image config. Entrypoint and Cmd are
// the container startup argv; Env is deliberately absent.
type ImageConfig struct {
	Labels     map[string]string `json:"Labels"`
	Entrypoint []string          `json:"Entrypoint,omitempty"`
	Cmd        []string          `json:"Cmd,omitempty"`
}

// RestartPolicy is the allowlisted set of docker restart policies.
type RestartPolicy string

// Restart policies accepted by RunSpec.RestartPolicy.
const (
	RestartNo            RestartPolicy = "no"
	RestartOnFailure     RestartPolicy = "on-failure"
	RestartAlways        RestartPolicy = "always"
	RestartUnlessStopped RestartPolicy = "unless-stopped"
)

// RunResult is the outcome of a successful Run.
type RunResult struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// RunSpec describes a detached container. Every field is validated before the
// argv is built. Secret values cannot be passed: EnvKeys carries variable
// names whose values come from the agent environment, and EnvFiles carries
// paths whose contents docker reads itself.
type RunSpec struct {
	// Name is the container name; it must be a full name matching the
	// container allowlist (never an ID).
	Name string
	// Image is the repository[:tag][@digest] reference.
	Image string
	// Network is the optional network to attach on start.
	Network string
	// NetworkAliases are DNS aliases on that network; each must match the
	// container-name allowlist.
	NetworkAliases []string
	// RestartPolicy is empty (docker default) or one of the Restart* values.
	RestartPolicy RestartPolicy
	// Labels are passed as --label key=value. Keys and values are regexp
	// validated; values are not secrets.
	Labels map[string]string
	// Mounts are bind mounts whose sources must live under the host path
	// allowlist roots.
	Mounts []BindMount
	// EnvKeys are environment variable NAMES emitted as --env KEY, so docker
	// inherits the value from the agent environment. Values are never argv.
	EnvKeys []string
	// EnvFiles are env-file paths under the host path allowlist roots,
	// emitted as --env-file PATH. File contents never reach argv or logs.
	EnvFiles []string
	// HealthCheck, when set, configures docker's container health check.
	HealthCheck *HealthCheck
	// Entrypoint overrides the image entrypoint (single executable token).
	Entrypoint string
	// Command is appended as separate argv entries after the image, never
	// through a shell. Individual arguments are bounded and control-character
	// free. These entries are visible in the host process table, so secrets
	// must never be placed here; use EnvKeys or EnvFiles instead.
	Command []string
}

// BindMount is one bind mount. Source is a host path under the allowlisted
// host path roots; Target is an absolute container path.
type BindMount struct {
	Source   string
	Target   string
	ReadOnly bool
}

// HealthCheck configures docker's container health check flags. Zero
// durations/retries are omitted.
type HealthCheck struct {
	Command     string
	Interval    time.Duration
	Timeout     time.Duration
	StartPeriod time.Duration
	Retries     int
}

// RemoveOptions selects `docker rm` flags.
type RemoveOptions struct {
	Force   bool
	Volumes bool
}

// CommitSpec snapshots Container into Image (repository:tag with an explicit
// tag, no digest). NoPause=true emits --pause=false; the zero value keeps the
// safe default of pausing the container during the snapshot.
type CommitSpec struct {
	Container     string
	Image         string
	NoPause       bool
	Entrypoint    []string
	Cmd           []string
	HasEntrypoint bool
	HasCmd        bool
}

// BuildSpec builds Tag (repository:tag with an explicit tag) from ContextDir,
// which must be an absolute directory under the allowlisted build roots.
// Dockerfile is an optional path relative to the context (default
// "Dockerfile"). BuildArgKeys holds build-arg NAMES emitted as
// --build-arg KEY (value inherited from the agent environment); values are
// never accepted.
type BuildSpec struct {
	Tag          string
	ContextDir   string
	Dockerfile   string
	Pull         bool
	NoCache      bool
	BuildArgKeys []string
	Labels       map[string]string
	Target       string
}

// NetworkConnectSpec attaches Container (name or allowlisted ID) to Network
// with optional aliases.
type NetworkConnectSpec struct {
	Network   string
	Container string
	Aliases   []string
}

// NetworkDisconnectSpec detaches Container from Network. Force emits
// --force.
type NetworkDisconnectSpec struct {
	Network   string
	Container string
	Force     bool
}
