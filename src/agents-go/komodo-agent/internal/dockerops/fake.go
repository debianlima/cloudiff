package dockerops

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"
)

// FakeCall is one recorded Fake method invocation.
type FakeCall struct {
	Op string `json:"op"`
	// Argv is the full command line Fake validated and would have executed,
	// including the "docker" binary at index 0.
	Argv []string `json:"argv"`
}

// Fake is an in-memory DockerOps for tests. It applies the same validation
// and argv construction as HostOps (so a caller cannot bypass the allowlist
// while under test), records every executed call with its argv, and keeps
// container/image state so tests can assert transitions.
type Fake struct {
	mu         sync.Mutex
	policy     Policy
	calls      []FakeCall
	containers []ContainerInspect
	images     []ImageInspect
	failures   map[string]error
	counter    uint64
}

var _ DockerOps = (*Fake)(nil)

// NewFake builds an empty Fake enforcing policy.
func NewFake(policy Policy) *Fake {
	return &Fake{policy: policy, failures: map[string]error{}}
}

var knownFakeOps = map[string]bool{
	OpInspectContainer:  true,
	OpInspectImage:      true,
	OpRun:               true,
	OpStart:             true,
	OpStop:              true,
	OpRestart:           true,
	OpRemove:            true,
	OpCommit:            true,
	OpBuild:             true,
	OpNetworkConnect:    true,
	OpNetworkDisconnect: true,
}

// SetError makes every subsequent call of op fail with err. Passing a nil err
// clears the injection. op must be one of the Op* constants; an unknown name
// panics so a typo cannot silently disable a test's failure injection.
func (f *Fake) SetError(op string, err error) {
	if !knownFakeOps[op] {
		panic("dockerops: unknown Fake op " + op)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if err == nil {
		delete(f.failures, op)
		return
	}
	f.failures[op] = err
}

// SeedContainer adds or replaces a container in the Fake state. Seeding does
// not require the container to be allowlisted; validation applies to calls.
func (f *Fake) SeedContainer(inspect ContainerInspect) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := cloneContainer(inspect)
	if c.Name != "" && !strings.HasPrefix(c.Name, "/") {
		c.Name = "/" + c.Name
	}
	name := strings.TrimPrefix(c.Name, "/")
	for i := range f.containers {
		if (c.ID != "" && f.containers[i].ID == c.ID) || (name != "" && strings.TrimPrefix(f.containers[i].Name, "/") == name) {
			f.containers[i] = c
			return
		}
	}
	f.containers = append(f.containers, c)
}

// SeedImage adds or replaces an image in the Fake state.
func (f *Fake) SeedImage(inspect ImageInspect) {
	f.mu.Lock()
	defer f.mu.Unlock()
	img := cloneImage(inspect)
	for i := range f.images {
		if (img.ID != "" && f.images[i].ID == img.ID) || sharesTag(f.images[i].RepoTags, img.RepoTags) {
			f.images[i] = img
			return
		}
	}
	f.images = append(f.images, img)
}

// Calls returns a copy of every executed call in order. Calls rejected by
// validation are not recorded, matching HostOps, which never runs docker for
// invalid input.
func (f *Fake) Calls() []FakeCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]FakeCall, len(f.calls))
	for i, c := range f.calls {
		out[i] = FakeCall{Op: c.Op, Argv: append([]string(nil), c.Argv...)}
	}
	return out
}

// Container returns the current state for a name or ID (any prefix length).
func (f *Fake) Container(nameOrID string) (ContainerInspect, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	i := f.findContainerLocked(nameOrID)
	if i < 0 {
		return ContainerInspect{}, false
	}
	return cloneContainer(f.containers[i]), true
}

// Image returns the current state for a name, tag or ID.
func (f *Fake) Image(ref string) (ImageInspect, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	i := f.findImageLocked(ref)
	if i < 0 {
		return ImageInspect{}, false
	}
	return cloneImage(f.images[i]), true
}

// Reset clears state, calls and failure injections.
func (f *Fake) Reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = nil
	f.containers = nil
	f.images = nil
	f.failures = map[string]error{}
	f.counter = 0
}

// --- DockerOps ------------------------------------------------------------

// InspectContainer implements DockerOps.
func (f *Fake) InspectContainer(ctx context.Context, ref string) (ContainerInspect, error) {
	argv, err := containerInspectArgs(f.policy, ref)
	if err != nil {
		return ContainerInspect{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := contextErr(ctx); err != nil {
		return ContainerInspect{}, err
	}
	if err := f.recordLocked(OpInspectContainer, argv); err != nil {
		return ContainerInspect{}, err
	}
	i := f.findContainerLocked(ref)
	if i < 0 {
		return ContainerInspect{}, &NotFoundError{Kind: "container"}
	}
	return cloneContainer(f.containers[i]), nil
}

// InspectImage implements DockerOps.
func (f *Fake) InspectImage(ctx context.Context, ref string) (ImageInspect, error) {
	argv, err := imageInspectArgs(f.policy, ref)
	if err != nil {
		return ImageInspect{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := contextErr(ctx); err != nil {
		return ImageInspect{}, err
	}
	if err := f.recordLocked(OpInspectImage, argv); err != nil {
		return ImageInspect{}, err
	}
	i := f.findImageLocked(ref)
	if i < 0 {
		return ImageInspect{}, &NotFoundError{Kind: "image"}
	}
	return cloneImage(f.images[i]), nil
}

// Run implements DockerOps.
func (f *Fake) Run(ctx context.Context, spec RunSpec) (RunResult, error) {
	argv, err := runArgs(f.policy, spec)
	if err != nil {
		return RunResult{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := contextErr(ctx); err != nil {
		return RunResult{}, err
	}
	if err := f.recordLocked(OpRun, argv); err != nil {
		return RunResult{}, err
	}
	if f.findContainerLocked(spec.Name) >= 0 {
		return RunResult{}, fmt.Errorf("%w: container name is already in use", ErrConflict)
	}
	f.counter++
	id := fmt.Sprintf("%064x", f.counter)
	image := spec.Image
	if i := f.findImageLocked(spec.Image); i >= 0 {
		image = f.images[i].ID
	}
	c := ContainerInspect{
		ID:    id,
		Name:  "/" + spec.Name,
		Image: image,
		State: ContainerState{Status: "running", Running: true, Pid: 1},
		Config: ContainerConfig{
			Image:  spec.Image,
			Labels: cloneLabels(spec.Labels),
			Cmd:    append([]string(nil), spec.Command...),
		},
	}
	if spec.Entrypoint != "" {
		c.Config.Entrypoint = []string{spec.Entrypoint}
	}
	if spec.Network != "" {
		c.NetworkSettings.Networks = map[string]ContainerNetwork{
			spec.Network: {Aliases: append([]string(nil), spec.NetworkAliases...)},
		}
	}
	for _, mount := range spec.Mounts {
		c.Mounts = append(c.Mounts, Mount{
			Type:        "bind",
			Source:      mount.Source,
			Destination: mount.Target,
			RW:          !mount.ReadOnly,
		})
	}
	f.containers = append(f.containers, c)
	return RunResult{ID: id, Name: spec.Name}, nil
}

// Start implements DockerOps.
func (f *Fake) Start(ctx context.Context, ref string) error {
	argv, err := startArgs(f.policy, ref)
	if err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := contextErr(ctx); err != nil {
		return err
	}
	if err := f.recordLocked(OpStart, argv); err != nil {
		return err
	}
	i := f.findContainerLocked(ref)
	if i < 0 {
		return &NotFoundError{Kind: "container"}
	}
	f.containers[i].State.Running = true
	f.containers[i].State.Status = "running"
	f.containers[i].State.Pid = 1
	return nil
}

// Stop implements DockerOps.
func (f *Fake) Stop(ctx context.Context, ref string, graceSeconds int) error {
	argv, err := stopArgs(f.policy, ref, graceSeconds)
	if err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := contextErr(ctx); err != nil {
		return err
	}
	if err := f.recordLocked(OpStop, argv); err != nil {
		return err
	}
	i := f.findContainerLocked(ref)
	if i < 0 {
		return &NotFoundError{Kind: "container"}
	}
	f.containers[i].State.Running = false
	f.containers[i].State.Status = "exited"
	f.containers[i].State.Pid = 0
	return nil
}

// Restart implements DockerOps.
func (f *Fake) Restart(ctx context.Context, ref string, graceSeconds int) error {
	argv, err := restartArgs(f.policy, ref, graceSeconds)
	if err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := contextErr(ctx); err != nil {
		return err
	}
	if err := f.recordLocked(OpRestart, argv); err != nil {
		return err
	}
	i := f.findContainerLocked(ref)
	if i < 0 {
		return &NotFoundError{Kind: "container"}
	}
	f.containers[i].State.Running = true
	f.containers[i].State.Status = "running"
	f.containers[i].State.Pid = 1
	f.containers[i].RestartCount++
	return nil
}

// Remove implements DockerOps.
func (f *Fake) Remove(ctx context.Context, ref string, opts RemoveOptions) error {
	argv, err := removeArgs(f.policy, ref, opts)
	if err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := contextErr(ctx); err != nil {
		return err
	}
	if err := f.recordLocked(OpRemove, argv); err != nil {
		return err
	}
	i := f.findContainerLocked(ref)
	if i < 0 {
		return &NotFoundError{Kind: "container"}
	}
	if f.containers[i].State.Running && !opts.Force {
		return fmt.Errorf("%w: container is running (use force)", ErrConflict)
	}
	f.containers = append(f.containers[:i], f.containers[i+1:]...)
	return nil
}

// Commit implements DockerOps.
func (f *Fake) Commit(ctx context.Context, spec CommitSpec) (string, error) {
	argv, err := commitArgs(f.policy, spec)
	if err != nil {
		return "", err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := contextErr(ctx); err != nil {
		return "", err
	}
	if err := f.recordLocked(OpCommit, argv); err != nil {
		return "", err
	}
	i := f.findContainerLocked(spec.Container)
	if i < 0 {
		return "", &NotFoundError{Kind: "container"}
	}
	f.counter++
	id := "sha256:" + fmt.Sprintf("%064x", f.counter)
	entrypoint := append([]string(nil), spec.Entrypoint...)
	if len(entrypoint) == 0 && !spec.HasEntrypoint {
		entrypoint = append([]string(nil), f.containers[i].Config.Entrypoint...)
	}
	cmd := append([]string(nil), spec.Cmd...)
	if len(cmd) == 0 && !spec.HasCmd {
		cmd = append([]string(nil), f.containers[i].Config.Cmd...)
	}
	f.addImageLocked(ImageInspect{
		ID:       id,
		RepoTags: []string{spec.Image},
		Created:  time.Now().UTC().Format(time.RFC3339),
		Config: ImageConfig{
			Labels:     cloneLabels(f.containers[i].Config.Labels),
			Entrypoint: entrypoint,
			Cmd:        cmd,
		},
	})
	return id, nil
}

// Build implements DockerOps.
func (f *Fake) Build(ctx context.Context, spec BuildSpec) (string, error) {
	argv, err := buildArgs(f.policy, spec)
	if err != nil {
		return "", err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := contextErr(ctx); err != nil {
		return "", err
	}
	if err := f.recordLocked(OpBuild, argv); err != nil {
		return "", err
	}
	f.counter++
	id := "sha256:" + fmt.Sprintf("%064x", f.counter)
	f.addImageLocked(ImageInspect{
		ID:       id,
		RepoTags: []string{spec.Tag},
		Created:  time.Now().UTC().Format(time.RFC3339),
		Config:   ImageConfig{Labels: cloneLabels(spec.Labels)},
	})
	return id, nil
}

// NetworkConnect implements DockerOps.
func (f *Fake) NetworkConnect(ctx context.Context, spec NetworkConnectSpec) error {
	argv, err := networkConnectArgs(f.policy, spec)
	if err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := contextErr(ctx); err != nil {
		return err
	}
	if err := f.recordLocked(OpNetworkConnect, argv); err != nil {
		return err
	}
	i := f.findContainerLocked(spec.Container)
	if i < 0 {
		return &NotFoundError{Kind: "container"}
	}
	if f.containers[i].NetworkSettings.Networks == nil {
		f.containers[i].NetworkSettings.Networks = map[string]ContainerNetwork{}
	}
	if _, exists := f.containers[i].NetworkSettings.Networks[spec.Network]; exists {
		return fmt.Errorf("%w: container is already connected to the network", ErrConflict)
	}
	f.containers[i].NetworkSettings.Networks[spec.Network] = ContainerNetwork{
		Aliases: append([]string(nil), spec.Aliases...),
	}
	return nil
}

// NetworkDisconnect implements DockerOps.
func (f *Fake) NetworkDisconnect(ctx context.Context, spec NetworkDisconnectSpec) error {
	argv, err := networkDisconnectArgs(f.policy, spec)
	if err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := contextErr(ctx); err != nil {
		return err
	}
	if err := f.recordLocked(OpNetworkDisconnect, argv); err != nil {
		return err
	}
	i := f.findContainerLocked(spec.Container)
	if i < 0 {
		return &NotFoundError{Kind: "container"}
	}
	if _, exists := f.containers[i].NetworkSettings.Networks[spec.Network]; !exists {
		return &NotFoundError{Kind: "network attachment"}
	}
	delete(f.containers[i].NetworkSettings.Networks, spec.Network)
	return nil
}

// --- internals ------------------------------------------------------------

// recordLocked appends the call and returns any injected failure. Callers
// must hold f.mu.
func (f *Fake) recordLocked(op string, args []string) error {
	f.calls = append(f.calls, FakeCall{Op: op, Argv: append([]string{Binary}, args...)})
	return f.failures[op]
}

// findContainerLocked resolves a name, full ID or ID prefix. Callers must
// hold f.mu.
func (f *Fake) findContainerLocked(ref string) int {
	if ref == "" {
		return -1
	}
	for i := range f.containers {
		c := &f.containers[i]
		if strings.TrimPrefix(c.Name, "/") == ref || c.ID == ref {
			return i
		}
		if reContainerID.MatchString(ref) && len(ref) < len(c.ID) && strings.HasPrefix(c.ID, ref) {
			return i
		}
	}
	return -1
}

// findImageLocked resolves an image ID, repo:tag, repo@digest or untagged repo
// (implicit :latest). Callers must hold f.mu.
func (f *Fake) findImageLocked(ref string) int {
	if ref == "" {
		return -1
	}
	candidates := []string{ref}
	if parts, err := parseImageRef(ref); err == nil && parts.tag == "" && parts.digest == "" && parts.imageID == "" {
		candidates = append(candidates, ref+":latest")
	}
	for i := range f.images {
		img := &f.images[i]
		if reImageIDRef.MatchString(ref) && strings.HasPrefix(img.ID, ref) {
			return i
		}
		for _, candidate := range candidates {
			if img.ID == candidate {
				return i
			}
			for _, tag := range img.RepoTags {
				if tag == candidate {
					return i
				}
			}
			for _, digest := range img.RepoDigests {
				if digest == candidate {
					return i
				}
			}
		}
	}
	return -1
}

// addImageLocked stores a new image and removes repoTag from any previous
// image, mirroring docker's retag behaviour. Callers must hold f.mu.
func (f *Fake) addImageLocked(img ImageInspect) {
	if len(img.RepoTags) > 0 {
		repoTag := img.RepoTags[0]
		for i := range f.images {
			kept := f.images[i].RepoTags[:0]
			for _, tag := range f.images[i].RepoTags {
				if tag != repoTag {
					kept = append(kept, tag)
				}
			}
			f.images[i].RepoTags = kept
		}
	}
	f.images = append(f.images, img)
}

func contextErr(ctx context.Context) error {
	if ctx == nil {
		return nil
	}
	return ctx.Err()
}

func sharesTag(a, b []string) bool {
	for _, x := range a {
		for _, y := range b {
			if x == y {
				return true
			}
		}
	}
	return false
}

func cloneLabels(in map[string]string) map[string]string {
	if in == nil {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func cloneContainer(in ContainerInspect) ContainerInspect {
	out := in
	out.Config.Labels = cloneLabels(in.Config.Labels)
	out.Config.Cmd = append([]string(nil), in.Config.Cmd...)
	out.Config.Entrypoint = append([]string(nil), in.Config.Entrypoint...)
	if in.State.Health != nil {
		h := *in.State.Health
		out.State.Health = &h
	}
	if in.NetworkSettings.Networks != nil {
		out.NetworkSettings.Networks = make(map[string]ContainerNetwork, len(in.NetworkSettings.Networks))
		for name, net := range in.NetworkSettings.Networks {
			net.Aliases = append([]string(nil), net.Aliases...)
			out.NetworkSettings.Networks[name] = net
		}
	}
	if in.NetworkSettings.Ports != nil {
		out.NetworkSettings.Ports = make(map[string][]PortBinding, len(in.NetworkSettings.Ports))
		for port, bindings := range in.NetworkSettings.Ports {
			out.NetworkSettings.Ports[port] = append([]PortBinding(nil), bindings...)
		}
	}
	out.Mounts = append([]Mount(nil), in.Mounts...)
	return out
}

func cloneImage(in ImageInspect) ImageInspect {
	out := in
	out.RepoTags = append([]string(nil), in.RepoTags...)
	out.RepoDigests = append([]string(nil), in.RepoDigests...)
	out.Config.Labels = cloneLabels(in.Config.Labels)
	out.Config.Entrypoint = append([]string(nil), in.Config.Entrypoint...)
	out.Config.Cmd = append([]string(nil), in.Config.Cmd...)
	return out
}
