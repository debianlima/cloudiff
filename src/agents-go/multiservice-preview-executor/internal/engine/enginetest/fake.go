// Package enginetest provides a deterministic in-memory Engine for tests of
// the preview service and HTTP API.
package enginetest

import (
	"context"
	"errors"
	"sort"
	"sync"

	"cloudiff.local/agents/multiservice-preview-executor/internal/engine"
)

// Fake is an engine.Engine test double.
type Fake struct {
	mu sync.Mutex

	Images   map[string]engine.ImageInfo
	ImageErr error

	NetworkErr    error
	PingErr       error
	ListErr       error
	RemoveErr     error
	CreateErr     error
	RunBridgeErr  error
	ConnectErr    error
	DisconnectErr error
	ExecErr       error
	InspectErrs   map[string]error
	FailCreate    map[string]error
	HostPorts     map[string]int

	// ExecFunc overrides the default exec behaviour (healthy wget output, zero
	// exit for everything else), e.g. to simulate nginx -s reload failing.
	ExecFunc func(name string, argv []string) (engine.ExecResult, error)

	BlockCreate   chan struct{}
	CreateStarted chan struct{}
	startOnce     sync.Once

	networksCreated []string
	networksRemoved []string
	specs           []engine.ContainerSpec
	bridgeSpecs     []engine.BridgeContainerSpec
	containers      map[string]engine.ContainerInfo
	removed         []string
	execCalls       []ExecCall
	connectCalls    int
	disconnectCalls int
}

// ExecCall is one recorded container exec.
type ExecCall struct {
	Container string
	Argv      []string
}

// New builds an empty fake.
func New() *Fake {
	return &Fake{
		Images:      map[string]engine.ImageInfo{},
		InspectErrs: map[string]error{},
		FailCreate:  map[string]error{},
		HostPorts:   map[string]int{},
		containers:  map[string]engine.ContainerInfo{},
	}
}

// Ping implements engine.Engine.
func (f *Fake) Ping(context.Context) error { return f.PingErr }

// InspectImage implements engine.Engine.
func (f *Fake) InspectImage(_ context.Context, ref string) (engine.ImageInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.ImageErr != nil {
		return engine.ImageInfo{}, f.ImageErr
	}
	info, ok := f.Images[ref]
	if !ok {
		return engine.ImageInfo{}, engine.ErrNotFound
	}
	return info, nil
}

// CreateNetwork implements engine.Engine.
func (f *Fake) CreateNetwork(_ context.Context, name string, _ map[string]string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.NetworkErr != nil {
		return f.NetworkErr
	}
	f.networksCreated = append(f.networksCreated, name)
	return nil
}

// CreateAndStartContainer implements engine.Engine.
func (f *Fake) CreateAndStartContainer(_ context.Context, spec engine.ContainerSpec) (string, error) {
	f.mu.Lock()
	if f.CreateStarted != nil {
		f.startOnce.Do(func() { close(f.CreateStarted) })
	}
	block := f.BlockCreate
	err := f.CreateErr
	if err == nil {
		err = f.FailCreate[spec.Alias]
	}
	f.mu.Unlock()

	if block != nil {
		<-block
	}
	if err != nil {
		return "", err
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	hostPort, ok := f.HostPorts[spec.Alias]
	if !ok {
		hostPort = 41000 + len(f.specs)
	}
	id := "ctr-" + spec.Name
	f.specs = append(f.specs, spec)
	f.containers[spec.Name] = engine.ContainerInfo{
		ID:       id,
		Name:     spec.Name,
		HostPort: hostPort,
		Running:  true,
		Image:    spec.ImageID,
		Labels:   cloneLabels(spec.Labels),
		Networks: []string{spec.Network},
	}
	return id, nil
}

// InspectContainer implements engine.Engine.
func (f *Fake) InspectContainer(_ context.Context, name string) (engine.ContainerInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err, ok := f.InspectErrs[name]; ok {
		return engine.ContainerInfo{}, err
	}
	info, ok := f.containers[name]
	if !ok {
		return engine.ContainerInfo{}, engine.ErrNotFound
	}
	return cloneContainerInfo(info), nil
}

// InspectContainerState implements engine.Engine. The fake keeps no host-port
// requirement here either, so a bridge (port 0) is inspectable.
func (f *Fake) InspectContainerState(_ context.Context, name string) (engine.ContainerInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err, ok := f.InspectErrs[name]; ok {
		return engine.ContainerInfo{}, err
	}
	info, ok := f.containers[name]
	if !ok {
		return engine.ContainerInfo{}, engine.ErrNotFound
	}
	return cloneContainerInfo(info), nil
}

// RunBridgeContainer implements engine.Engine. The container image is recorded
// as the local image ID registered for the reference, mirroring docker inspect.
func (f *Fake) RunBridgeContainer(_ context.Context, spec engine.BridgeContainerSpec) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.RunBridgeErr != nil {
		return "", f.RunBridgeErr
	}
	if _, exists := f.containers[spec.Name]; exists {
		return "", errors.New("enginetest: container name already in use")
	}
	image := spec.ImageRef
	if info, ok := f.Images[spec.ImageRef]; ok && info.ID != "" {
		image = info.ID
	}
	id := "bridge-" + spec.Name
	f.bridgeSpecs = append(f.bridgeSpecs, spec)
	f.containers[spec.Name] = engine.ContainerInfo{
		ID:       id,
		Name:     spec.Name,
		Running:  true,
		Image:    image,
		Labels:   cloneLabels(spec.Labels),
		Networks: []string{spec.Network},
	}
	return id, nil
}

// ConnectNetwork implements engine.Engine.
func (f *Fake) ConnectNetwork(_ context.Context, network, container string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.connectCalls++
	if f.ConnectErr != nil {
		return f.ConnectErr
	}
	info, ok := f.containers[container]
	if !ok {
		return engine.ErrNotFound
	}
	for _, existing := range info.Networks {
		if existing == network {
			return nil
		}
	}
	info.Networks = append(info.Networks, network)
	f.containers[container] = info
	return nil
}

// DisconnectNetwork implements engine.Engine.
func (f *Fake) DisconnectNetwork(_ context.Context, network, container string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.disconnectCalls++
	if f.DisconnectErr != nil {
		return f.DisconnectErr
	}
	info, ok := f.containers[container]
	if !ok {
		return engine.ErrNotFound
	}
	kept := info.Networks[:0]
	for _, existing := range info.Networks {
		if existing != network {
			kept = append(kept, existing)
		}
	}
	info.Networks = kept
	f.containers[container] = info
	return nil
}

// ExecContainer implements engine.Engine. Without ExecFunc, the bridge health
// command reports a healthy nginx and every other command exits 0.
func (f *Fake) ExecContainer(_ context.Context, name string, argv []string) (engine.ExecResult, error) {
	f.mu.Lock()
	f.execCalls = append(f.execCalls, ExecCall{Container: name, Argv: append([]string(nil), argv...)})
	_, exists := f.containers[name]
	execErr := f.ExecErr
	fn := f.ExecFunc
	f.mu.Unlock()
	if execErr != nil {
		return engine.ExecResult{}, execErr
	}
	if !exists {
		return engine.ExecResult{}, engine.ErrNotFound
	}
	if fn != nil {
		return fn(name, argv)
	}
	if len(argv) > 0 && argv[0] == "wget" {
		return engine.ExecResult{ExitCode: 0, Stdout: `{"ok":true,"service":"cloudif-preview-workspace-bridge"}`}, nil
	}
	return engine.ExecResult{ExitCode: 0}, nil
}

// ListContainerNames implements engine.Engine.
func (f *Fake) ListContainerNames(_ context.Context, all bool) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.ListErr != nil {
		return nil, f.ListErr
	}
	names := make([]string, 0, len(f.containers))
	for name, info := range f.containers {
		if all || info.Running {
			names = append(names, name)
		}
	}
	return names, nil
}

// ListBridgeContainers implements engine.Engine: containers carrying the bridge
// label, which is how the preview cleanup finds bridges to detach.
func (f *Fake) ListBridgeContainers(_ context.Context) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.ListErr != nil {
		return nil, f.ListErr
	}
	names := []string{}
	for name, info := range f.containers {
		if info.Labels["org.cloudiff.preview-workspace-bridge"] == "true" {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names, nil
}

// RemoveContainer implements engine.Engine.
func (f *Fake) RemoveContainer(_ context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.RemoveErr != nil {
		return f.RemoveErr
	}
	delete(f.containers, name)
	f.removed = append(f.removed, name)
	return nil
}

// RemoveNetwork implements engine.Engine.
func (f *Fake) RemoveNetwork(_ context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.networksRemoved = append(f.networksRemoved, name)
	return nil
}

// Close implements engine.Engine.
func (f *Fake) Close() error { return nil }

// DeleteContainer removes a container without recording a removal, simulating
// a crashed or externally removed preview service.
func (f *Fake) DeleteContainer(name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.containers, name)
}

// StopContainer marks a container as stopped but keeps it visible to ps -a.
func (f *Fake) StopContainer(name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	info, ok := f.containers[name]
	if !ok {
		return
	}
	info.Running = false
	f.containers[name] = info
}

// SeedContainer injects a container as if it were left behind by a crash.
func (f *Fake) SeedContainer(name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.containers[name] = engine.ContainerInfo{ID: "stale-" + name, Name: name, Running: true, HostPort: 1}
}

// NetworksCreated returns the created network names.
func (f *Fake) NetworksCreated() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.networksCreated...)
}

// NetworksRemoved returns the removed network names.
func (f *Fake) NetworksRemoved() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.networksRemoved...)
}

// Specs returns the containers requested so far.
func (f *Fake) Specs() []engine.ContainerSpec {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]engine.ContainerSpec(nil), f.specs...)
}

// Removed returns the container names removed so far.
func (f *Fake) Removed() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.removed...)
}

// BridgeSpecs returns the bridge containers requested so far.
func (f *Fake) BridgeSpecs() []engine.BridgeContainerSpec {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]engine.BridgeContainerSpec, len(f.bridgeSpecs))
	copy(out, f.bridgeSpecs)
	return out
}

// ExecCalls returns the exec calls recorded so far, in order.
func (f *Fake) ExecCalls() []ExecCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]ExecCall, len(f.execCalls))
	for i, call := range f.execCalls {
		out[i] = ExecCall{Container: call.Container, Argv: append([]string(nil), call.Argv...)}
	}
	return out
}

// ConnectCalls returns how many network connects were attempted.
func (f *Fake) ConnectCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.connectCalls
}

// DisconnectCalls returns how many network disconnects were attempted.
func (f *Fake) DisconnectCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.disconnectCalls
}

// RegisterImageInfo registers an image with an explicit local ID and repo
// digests, as docker reports for a pulled reference.
func (f *Fake) RegisterImageInfo(ref string, info engine.ImageInfo) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Images[ref] = info
}

// SeedBridgeContainer injects a container as if a previous bridge (or a
// conflicting workload) already owned the name.
func (f *Fake) SeedBridgeContainer(name, image string, labels map[string]string, networks []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.containers[name] = engine.ContainerInfo{
		ID:       "seeded-" + name,
		Name:     name,
		Running:  true,
		Image:    image,
		Labels:   cloneLabels(labels),
		Networks: append([]string(nil), networks...),
	}
}

// Container returns the current state of a container.
func (f *Fake) Container(name string) (engine.ContainerInfo, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	info, ok := f.containers[name]
	if !ok {
		return engine.ContainerInfo{}, false
	}
	return cloneContainerInfo(info), true
}

func cloneLabels(labels map[string]string) map[string]string {
	if labels == nil {
		return nil
	}
	out := make(map[string]string, len(labels))
	for key, value := range labels {
		out[key] = value
	}
	return out
}

func cloneContainerInfo(info engine.ContainerInfo) engine.ContainerInfo {
	info.Labels = cloneLabels(info.Labels)
	info.Networks = append([]string(nil), info.Networks...)
	return info
}

// RegisterImage registers an image whose labels satisfy the payload built by
// the tests' DefaultPayload helper.
func (f *Fake) RegisterImage(ref, user string, labels map[string]string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Images[ref] = engine.ImageInfo{ID: ref, User: user, Labels: labels}
}

// Ensure Fake satisfies the interface at compile time.
var _ engine.Engine = (*Fake)(nil)
