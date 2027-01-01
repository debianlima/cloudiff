// Package enginetest provides a scriptable engine.Fake for tests. It is a
// normal package (not _test.go) so both the executor and the HTTP contract tests
// can share it.
package enginetest

import (
	"context"
	"strconv"
	"sync"

	"cloudiff.local/production-canary-executor/internal/engine"
)

// Call records one engine invocation.
type Call struct {
	Op      string
	Name    string
	Network string
	Aliases []string
	Force   bool
	Spec    engine.ContainerSpec
}

// Fake implements engine.Engine. Every operation is recorded. The optional
// Hook runs before the operation and can block (used to test lock contention).
type Fake struct {
	mu    sync.Mutex
	calls []Call
	ips   map[string]string

	Hook func(op string)

	ImageFn    func(ctx context.Context, ref string) (engine.ImageInfo, error)
	InspectFn  func(ctx context.Context, name string) (engine.ContainerInfo, error)
	RemoveFn   func(ctx context.Context, name string, force bool) error
	CreateFn   func(ctx context.Context, spec engine.ContainerSpec) (string, error)
	StartFn    func(ctx context.Context, name string) error
	ConnectFn  func(ctx context.Context, network, container string, aliases []string) error
	Disconnect func(ctx context.Context, network, container string) error
	PingFn     func(ctx context.Context) error
	ListFn     func(ctx context.Context, labels map[string]string) ([]engine.ContainerSummary, error)

	// Containers is the canned `docker ps` answer used by ListContainers when
	// ListFn is nil.
	Containers []engine.ContainerSummary
}

// New returns a Fake with permissive defaults: images are rootless, containers
// get deterministic IPs in 10.9.1.0/24, and every mutation succeeds.
func New() *Fake {
	return &Fake{ips: map[string]string{}}
}

func (f *Fake) record(c Call) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.calls == nil {
		f.calls = []Call{}
	}
	f.calls = append(f.calls, c)
}

// Calls returns a copy of every recorded call.
func (f *Fake) Calls() []Call {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]Call, len(f.calls))
	copy(out, f.calls)
	return out
}

// CallsOf returns the calls for one operation, in order.
func (f *Fake) CallsOf(op string) []Call {
	var out []Call
	for _, c := range f.Calls() {
		if c.Op == op {
			out = append(out, c)
		}
	}
	return out
}

// Count returns how many times op was invoked.
func (f *Fake) Count(op string) int {
	n := 0
	for _, c := range f.Calls() {
		if c.Op == op {
			n++
		}
	}
	return n
}

func (f *Fake) hook(op string) {
	if f.Hook != nil {
		f.Hook(op)
	}
}

func (f *Fake) ipFor(name string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if ip, ok := f.ips[name]; ok {
		return ip
	}
	ip := "10.9.1." + strconv.Itoa(10+len(f.ips))
	f.ips[name] = ip
	return ip
}

// SetIP pins the IP address returned for a container name.
func (f *Fake) SetIP(name, ip string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ips[name] = ip
}

// Ping implements engine.Engine.
func (f *Fake) Ping(ctx context.Context) error {
	f.hook("ping")
	f.record(Call{Op: "ping"})
	if f.PingFn != nil {
		return f.PingFn(ctx)
	}
	return nil
}

// ImageInspect implements engine.Engine.
func (f *Fake) ImageInspect(ctx context.Context, ref string) (engine.ImageInfo, error) {
	f.hook("image_inspect")
	f.record(Call{Op: "image_inspect", Name: ref})
	if f.ImageFn != nil {
		return f.ImageFn(ctx, ref)
	}
	return engine.ImageInfo{ID: ref, User: "65532:65532"}, nil
}

// ContainerInspect implements engine.Engine.
func (f *Fake) ContainerInspect(ctx context.Context, name string) (engine.ContainerInfo, error) {
	f.hook("container_inspect")
	f.record(Call{Op: "container_inspect", Name: name})
	if f.InspectFn != nil {
		return f.InspectFn(ctx, name)
	}
	ip := f.ipFor(name)
	return engine.ContainerInfo{
		ID:      "cid-" + name,
		Name:    name,
		Running: true,
		Networks: map[string]engine.NetworkEndpoint{
			NetworkName: {IPAddress: ip},
		},
	}, nil
}

// NetworkName is the network the default fake reports in ContainerInspect.
const NetworkName = "cloudif-production-canary"

// ListContainers implements engine.ContainerLister.
func (f *Fake) ListContainers(ctx context.Context, labels map[string]string) ([]engine.ContainerSummary, error) {
	f.hook("container_list")
	f.record(Call{Op: "container_list"})
	if f.ListFn != nil {
		return f.ListFn(ctx, labels)
	}
	out := make([]engine.ContainerSummary, 0, len(f.Containers))
	for _, c := range f.Containers {
		match := true
		for k, v := range labels {
			if c.Labels[k] != v {
				match = false
				break
			}
		}
		if match {
			out = append(out, c)
		}
	}
	return out, nil
}

// ContainerRemove implements engine.Engine.
func (f *Fake) ContainerRemove(ctx context.Context, name string, force bool) error {
	f.hook("container_remove")
	f.record(Call{Op: "container_remove", Name: name, Force: force})
	if f.RemoveFn != nil {
		return f.RemoveFn(ctx, name, force)
	}
	return nil
}

// ContainerCreate implements engine.Engine.
func (f *Fake) ContainerCreate(ctx context.Context, spec engine.ContainerSpec) (string, error) {
	f.hook("container_create")
	f.record(Call{Op: "container_create", Name: spec.Name, Spec: spec})
	if f.CreateFn != nil {
		return f.CreateFn(ctx, spec)
	}
	return "cid-" + spec.Name, nil
}

// ContainerStart implements engine.Engine.
func (f *Fake) ContainerStart(ctx context.Context, name string) error {
	f.hook("container_start")
	f.record(Call{Op: "container_start", Name: name})
	if f.StartFn != nil {
		return f.StartFn(ctx, name)
	}
	return nil
}

// NetworkConnect implements engine.Engine.
func (f *Fake) NetworkConnect(ctx context.Context, network, container string, aliases []string) error {
	cp := append([]string(nil), aliases...)
	f.hook("network_connect")
	f.record(Call{Op: "network_connect", Name: container, Network: network, Aliases: cp})
	if f.ConnectFn != nil {
		return f.ConnectFn(ctx, network, container, aliases)
	}
	return nil
}

// NetworkDisconnect implements engine.Engine.
func (f *Fake) NetworkDisconnect(ctx context.Context, network, container string) error {
	f.hook("network_disconnect")
	f.record(Call{Op: "network_disconnect", Name: container, Network: network})
	if f.Disconnect != nil {
		return f.Disconnect(ctx, network, container)
	}
	return nil
}
