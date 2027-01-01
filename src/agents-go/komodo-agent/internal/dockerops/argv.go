package dockerops

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"time"
)

// Bounds on slice-shaped and free-form inputs. They keep a single call from
// turning into an unbounded argv or log line.
const (
	maxLabels      = 32
	maxAliases     = 16
	maxEnvKeys     = 64
	maxEnvFiles    = 16
	maxMounts      = 16
	maxBuildArgs   = 32
	maxCommandArgs = 64
	maxArgLength   = 4096
	maxHealthCmd   = 1024
)

// Every builder below converts a validated call into the exact docker argv
// (without the "docker" binary). They are pure functions shared by HostOps and
// Fake so both enforce the same code path and tests can assert the argv.

func containerInspectArgs(p Policy, ref string) ([]string, error) {
	if err := p.checkContainerRef(ref); err != nil {
		return nil, err
	}
	return []string{"inspect", "--type=container", ref}, nil
}

func imageInspectArgs(p Policy, ref string) ([]string, error) {
	if _, err := p.checkImageRef(ref, true); err != nil {
		return nil, err
	}
	return []string{"image", "inspect", ref}, nil
}

func runArgs(p Policy, spec RunSpec) ([]string, error) {
	if err := p.checkContainerName("name", spec.Name); err != nil {
		return nil, err
	}
	if _, err := p.checkImageRef(spec.Image, false); err != nil {
		return nil, err
	}
	restart, err := validatedRestartPolicy(spec.RestartPolicy)
	if err != nil {
		return nil, err
	}

	args := []string{"run", "--detach", "--name", spec.Name}
	if restart != "" {
		args = append(args, "--restart", restart)
	}

	if spec.Network != "" {
		if err := p.checkNetwork(spec.Network); err != nil {
			return nil, err
		}
		args = append(args, "--network", spec.Network)
	}
	if len(spec.NetworkAliases) > maxAliases {
		return nil, &InputError{Field: "network_alias", Reason: "too many aliases", Err: ErrInvalid}
	}
	if len(spec.NetworkAliases) > 0 && spec.Network == "" {
		return nil, &InputError{Field: "network_alias", Reason: "aliases require a network", Err: ErrInvalid}
	}
	for _, alias := range spec.NetworkAliases {
		if err := p.checkContainerName("network_alias", alias); err != nil {
			return nil, err
		}
		args = append(args, "--network-alias", alias)
	}

	if len(spec.Labels) > maxLabels {
		return nil, &InputError{Field: "label", Reason: "too many labels", Err: ErrInvalid}
	}
	for _, key := range sortedKeys(spec.Labels) {
		if err := checkLabel(key, spec.Labels[key]); err != nil {
			return nil, err
		}
		args = append(args, "--label", key+"="+spec.Labels[key])
	}

	// EnvKeys are NAMES only: docker inherits the value from the agent
	// environment, so no value is ever placed in argv.
	if len(spec.EnvKeys) > maxEnvKeys {
		return nil, &InputError{Field: "env_key", Reason: "too many environment keys", Err: ErrInvalid}
	}
	for _, key := range spec.EnvKeys {
		if !reEnvKey.MatchString(key) {
			return nil, &InputError{Field: "env_key", Reason: "invalid environment variable name", Err: ErrInvalid}
		}
		args = append(args, "--env", key)
	}
	if len(spec.EnvFiles) > maxEnvFiles {
		return nil, &InputError{Field: "env_file", Reason: "too many env files", Err: ErrInvalid}
	}
	for _, file := range spec.EnvFiles {
		resolved, err := p.checkHostPath("env_file", p.hostPathRoots, file)
		if err != nil {
			return nil, err
		}
		info, err := os.Stat(resolved)
		if err != nil || !info.Mode().IsRegular() {
			return nil, &InputError{Field: "env_file", Reason: "env file must be a regular file", Err: ErrInvalid}
		}
		args = append(args, "--env-file", resolved)
	}

	if len(spec.Mounts) > maxMounts {
		return nil, &InputError{Field: "mount", Reason: "too many mounts", Err: ErrInvalid}
	}
	for _, mount := range spec.Mounts {
		source, err := p.checkHostPath("mount_source", p.hostPathRoots, mount.Source)
		if err != nil {
			return nil, err
		}
		if err := checkContainerPath("mount_target", mount.Target); err != nil {
			return nil, err
		}
		value := "type=bind,source=" + source + ",target=" + mount.Target
		if mount.ReadOnly {
			value += ",readonly"
		}
		args = append(args, "--mount", value)
	}

	if hc := spec.HealthCheck; hc != nil {
		if hc.Command == "" || len(hc.Command) > maxHealthCmd {
			return nil, &InputError{Field: "health_check", Reason: "invalid health command", Err: ErrInvalid}
		}
		if err := checkArgValue("health_check", hc.Command, maxHealthCmd); err != nil {
			return nil, err
		}
		args = append(args, "--health-cmd", hc.Command)
		for _, d := range []struct {
			flag  string
			value time.Duration
		}{
			{"--health-interval", hc.Interval},
			{"--health-timeout", hc.Timeout},
			{"--health-start-period", hc.StartPeriod},
		} {
			if d.value == 0 {
				continue
			}
			if d.value < time.Millisecond || d.value > 24*time.Hour {
				return nil, &InputError{Field: "health_check", Reason: "duration out of range", Err: ErrInvalid}
			}
			args = append(args, d.flag, d.value.String())
		}
		if hc.Retries < 0 || hc.Retries > 1000 {
			return nil, &InputError{Field: "health_check", Reason: "retries out of range", Err: ErrInvalid}
		}
		if hc.Retries > 0 {
			args = append(args, "--health-retries", strconv.Itoa(hc.Retries))
		}
	}

	if spec.Entrypoint != "" {
		if !reEntrypoint.MatchString(spec.Entrypoint) {
			return nil, &InputError{Field: "entrypoint", Reason: "invalid entrypoint", Err: ErrInvalid}
		}
		args = append(args, "--entrypoint", spec.Entrypoint)
	}
	if len(spec.Command) > maxCommandArgs {
		return nil, &InputError{Field: "command", Reason: "too many command arguments", Err: ErrInvalid}
	}
	for _, arg := range spec.Command {
		if err := checkArgValue("command", arg, maxArgLength); err != nil {
			return nil, err
		}
	}

	args = append(args, spec.Image)
	args = append(args, spec.Command...)
	return args, nil
}

func startArgs(p Policy, ref string) ([]string, error) {
	if err := p.checkContainerRef(ref); err != nil {
		return nil, err
	}
	return []string{"start", ref}, nil
}

func stopArgs(p Policy, ref string, graceSeconds int) ([]string, error) {
	if err := validateGrace(graceSeconds); err != nil {
		return nil, err
	}
	if err := p.checkContainerRef(ref); err != nil {
		return nil, err
	}
	args := []string{"stop"}
	if graceSeconds > 0 {
		args = append(args, "--time", strconv.Itoa(graceSeconds))
	}
	return append(args, ref), nil
}

func restartArgs(p Policy, ref string, graceSeconds int) ([]string, error) {
	if err := validateGrace(graceSeconds); err != nil {
		return nil, err
	}
	if err := p.checkContainerRef(ref); err != nil {
		return nil, err
	}
	args := []string{"restart"}
	if graceSeconds > 0 {
		args = append(args, "--time", strconv.Itoa(graceSeconds))
	}
	return append(args, ref), nil
}

func removeArgs(p Policy, ref string, opts RemoveOptions) ([]string, error) {
	if err := p.checkContainerRef(ref); err != nil {
		return nil, err
	}
	args := []string{"rm"}
	if opts.Force {
		args = append(args, "--force")
	}
	if opts.Volumes {
		args = append(args, "--volumes")
	}
	return append(args, ref), nil
}

func commitArgs(p Policy, spec CommitSpec) ([]string, error) {
	if err := p.checkContainerRef(spec.Container); err != nil {
		return nil, err
	}
	if _, err := p.checkImageTarget(spec.Image); err != nil {
		return nil, err
	}
	pause := "true"
	if spec.NoPause {
		pause = "false"
	}
	args := []string{"commit", "--pause=" + pause}
	if spec.HasEntrypoint || len(spec.Entrypoint) > 0 {
		change, err := commitChangeFlag("ENTRYPOINT", spec.Entrypoint)
		if err != nil {
			return nil, err
		}
		args = append(args, "--change", change)
	}
	if spec.HasCmd || len(spec.Cmd) > 0 {
		change, err := commitChangeFlag("CMD", spec.Cmd)
		if err != nil {
			return nil, err
		}
		args = append(args, "--change", change)
	}
	return append(args, spec.Container, spec.Image), nil
}

// commitChangeFlag renders one legacy `--change` value (for example
// `ENTRYPOINT ["node","app.js"]`). Every token is validated before encoding so
// a caller cannot inject control characters or an unbounded argv.
func commitChangeFlag(field string, values []string) (string, error) {
	if len(values) > maxCommandArgs {
		return "", &InputError{Field: "commit " + field, Reason: "too many arguments", Err: ErrInvalid}
	}
	if values == nil {
		values = []string{}
	}
	for _, value := range values {
		if err := checkArgValue("commit "+field, value, maxArgLength); err != nil {
			return "", err
		}
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(values); err != nil {
		return "", &InputError{Field: "commit " + field, Reason: "cannot encode arguments", Err: ErrInvalid}
	}
	return field + " " + string(bytes.TrimRight(buf.Bytes(), "\n")), nil
}

func buildArgs(p Policy, spec BuildSpec) ([]string, error) {
	if _, err := p.checkImageTarget(spec.Tag); err != nil {
		return nil, err
	}
	contextDir, err := p.checkHostPath("build_context", p.buildRoots, spec.ContextDir)
	if err != nil {
		return nil, err
	}
	if info, err := os.Stat(contextDir); err != nil || !info.IsDir() {
		return nil, &InputError{Field: "build_context", Reason: "must be a directory", Err: ErrInvalid}
	}
	dockerfile := spec.Dockerfile
	if dockerfile == "" {
		dockerfile = "Dockerfile"
	}
	if !validRelativePath(dockerfile) {
		return nil, &InputError{Field: "dockerfile", Reason: "must be a relative path inside the build context", Err: ErrInvalid}
	}
	dockerfilePath := filepath.Join(contextDir, filepath.FromSlash(dockerfile))
	if !withinRoot(contextDir, dockerfilePath) {
		return nil, &InputError{Field: "dockerfile", Reason: "must stay inside the build context", Err: ErrNotAllowed}
	}
	resolvedDockerfile, err := filepath.EvalSymlinks(dockerfilePath)
	if err != nil {
		return nil, &InputError{Field: "dockerfile", Reason: "is not accessible", Err: ErrInvalid}
	}
	resolvedDockerfile = filepath.Clean(resolvedDockerfile)
	if !withinRoot(contextDir, resolvedDockerfile) {
		return nil, &InputError{Field: "dockerfile", Reason: "resolves outside the build context", Err: ErrNotAllowed}
	}
	if info, err := os.Stat(resolvedDockerfile); err != nil || !info.Mode().IsRegular() {
		return nil, &InputError{Field: "dockerfile", Reason: "must be a regular file", Err: ErrInvalid}
	}

	args := []string{"build", "--quiet"}
	if spec.Pull {
		args = append(args, "--pull=true")
	} else {
		args = append(args, "--pull=false")
	}
	args = append(args, "--tag", spec.Tag, "--file", resolvedDockerfile)
	if spec.NoCache {
		args = append(args, "--no-cache")
	}
	// BuildArgKeys are NAMES only: BuildKit reads the value from the agent
	// environment, so no value is ever placed in argv.
	if len(spec.BuildArgKeys) > maxBuildArgs {
		return nil, &InputError{Field: "build_arg", Reason: "too many build args", Err: ErrInvalid}
	}
	for _, key := range spec.BuildArgKeys {
		if !reEnvKey.MatchString(key) {
			return nil, &InputError{Field: "build_arg", Reason: "invalid build argument name", Err: ErrInvalid}
		}
		args = append(args, "--build-arg", key)
	}
	if len(spec.Labels) > maxLabels {
		return nil, &InputError{Field: "label", Reason: "too many labels", Err: ErrInvalid}
	}
	for _, key := range sortedKeys(spec.Labels) {
		if err := checkLabel(key, spec.Labels[key]); err != nil {
			return nil, err
		}
		args = append(args, "--label", key+"="+spec.Labels[key])
	}
	if spec.Target != "" {
		if !reBuildTarget.MatchString(spec.Target) {
			return nil, &InputError{Field: "target", Reason: "invalid build target", Err: ErrInvalid}
		}
		args = append(args, "--target", spec.Target)
	}
	return append(args, contextDir), nil
}

func networkConnectArgs(p Policy, spec NetworkConnectSpec) ([]string, error) {
	if err := p.checkNetwork(spec.Network); err != nil {
		return nil, err
	}
	if err := p.checkContainerRef(spec.Container); err != nil {
		return nil, err
	}
	if len(spec.Aliases) > maxAliases {
		return nil, &InputError{Field: "network_alias", Reason: "too many aliases", Err: ErrInvalid}
	}
	args := []string{"network", "connect"}
	for _, alias := range spec.Aliases {
		if err := p.checkContainerName("network_alias", alias); err != nil {
			return nil, err
		}
		args = append(args, "--alias", alias)
	}
	return append(args, spec.Network, spec.Container), nil
}

func networkDisconnectArgs(p Policy, spec NetworkDisconnectSpec) ([]string, error) {
	if err := p.checkNetwork(spec.Network); err != nil {
		return nil, err
	}
	if err := p.checkContainerRef(spec.Container); err != nil {
		return nil, err
	}
	args := []string{"network", "disconnect"}
	if spec.Force {
		args = append(args, "--force")
	}
	return append(args, spec.Network, spec.Container), nil
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
