// Package testkit provides in-memory test doubles for the Docker runtime and
// the state store. It is never imported by production code.
package testkit

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"cloudiff.dev/agents/production-homologation-executor/internal/domain"
	"cloudiff.dev/agents/production-homologation-executor/internal/runtime"
)

// FakeRuntime records every call and simulates container/network state.
type FakeRuntime struct {
	mu sync.Mutex

	ImageProof  runtime.ImageProof
	PingErr     error
	ProveErr    error
	RemoveErr   error
	CreateErr   error
	StartErr    error
	ConnectErr  error
	DiscErr     error
	NetworksErr error
	SmokeErr    error

	RunningByName  map[string]bool
	Stopped        map[string]bool
	SmokeByName    map[string]domain.SmokeProof
	NetworksByName map[string]map[string]struct{}
	AliasByName    map[string]string

	Calls   []string
	Created []runtime.ContainerSpec
}

// NewFakeRuntime returns a runtime where every container is running, every
// smoke returns a fixed digest, and no container is attached to a network.
func NewFakeRuntime() *FakeRuntime {
	return &FakeRuntime{
		ImageProof: runtime.ImageProof{
			ID:   "sha256:" + strings.Repeat("a", 64),
			User: "65532:65532",
		},
		RunningByName:  make(map[string]bool),
		Stopped:        make(map[string]bool),
		SmokeByName:    make(map[string]domain.SmokeProof),
		NetworksByName: make(map[string]map[string]struct{}),
		AliasByName:    make(map[string]string),
	}
}

func (f *FakeRuntime) record(format string, args ...any) {
	f.Calls = append(f.Calls, fmt.Sprintf(format, args...))
}

// CallsSnapshot returns a copy of the recorded call list.
func (f *FakeRuntime) CallsSnapshot() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.Calls...)
}

// Ping implements runtime.Runtime.
func (f *FakeRuntime) Ping(ctx context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("ping")
	return f.PingErr
}

// ProveImage implements runtime.Runtime.
func (f *FakeRuntime) ProveImage(ctx context.Context, imageID string) (runtime.ImageProof, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("prove %s", imageID)
	if f.ProveErr != nil {
		return runtime.ImageProof{}, f.ProveErr
	}
	return f.ImageProof, nil
}

// Remove implements runtime.Runtime.
func (f *FakeRuntime) Remove(ctx context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("remove %s", name)
	return f.RemoveErr
}

// Create implements runtime.Runtime.
func (f *FakeRuntime) Create(ctx context.Context, spec runtime.ContainerSpec) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("create %s %s", spec.Name, spec.ImageID)
	f.Created = append(f.Created, spec)
	return f.CreateErr
}

// Start implements runtime.Runtime.
func (f *FakeRuntime) Start(ctx context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("start %s", name)
	if f.StartErr == nil {
		f.RunningByName[name] = true
	}
	return f.StartErr
}

// Running implements runtime.Runtime.
func (f *FakeRuntime) Running(ctx context.Context, name string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("running %s", name)
	if f.Stopped[name] {
		return false, nil
	}
	if v, ok := f.RunningByName[name]; ok {
		return v, nil
	}
	return true, nil
}

// Connect implements runtime.Runtime.
func (f *FakeRuntime) Connect(ctx context.Context, network, name, alias string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("connect %s %s alias=%q", network, name, alias)
	if f.ConnectErr != nil {
		return f.ConnectErr
	}
	if f.NetworksByName[name] == nil {
		f.NetworksByName[name] = make(map[string]struct{})
	}
	f.NetworksByName[name][network] = struct{}{}
	f.AliasByName[name] = alias
	return nil
}

// Disconnect implements runtime.Runtime.
func (f *FakeRuntime) Disconnect(ctx context.Context, network, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("disconnect %s %s", network, name)
	if f.DiscErr != nil {
		return f.DiscErr
	}
	delete(f.NetworksByName[name], network)
	f.AliasByName[name] = ""
	return nil
}

// Networks implements runtime.Runtime.
func (f *FakeRuntime) Networks(ctx context.Context, name string) (map[string]struct{}, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("networks %s", name)
	if f.NetworksErr != nil {
		return nil, f.NetworksErr
	}
	out := make(map[string]struct{}, len(f.NetworksByName[name]))
	for k := range f.NetworksByName[name] {
		out[k] = struct{}{}
	}
	return out, nil
}

// Smoke implements runtime.Runtime.
func (f *FakeRuntime) Smoke(ctx context.Context, name string) (domain.SmokeProof, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("smoke %s", name)
	if f.SmokeErr != nil {
		return domain.SmokeProof{}, f.SmokeErr
	}
	if proof, ok := f.SmokeByName[name]; ok {
		return proof, nil
	}
	return domain.SmokeProof{Status: 200, SHA256: strings.Repeat("b", 64), Size: 16}, nil
}

// FakeStore is an in-memory state.Store with error injection.
type FakeStore struct {
	mu      sync.Mutex
	State   domain.State
	LoadErr error
	SaveErr error
	Saves   int
}

// NewFakeStore returns an empty store.
func NewFakeStore() *FakeStore {
	return &FakeStore{State: domain.NewState()}
}

// Load implements state.Store. The returned state is deep-copied so a service
// that mutates it before a failed Save cannot silently update the fake.
func (f *FakeStore) Load(ctx context.Context) (domain.State, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.LoadErr != nil {
		return domain.State{}, f.LoadErr
	}
	out := f.State
	out.Releases = make([]domain.Release, len(f.State.Releases))
	for i := range f.State.Releases {
		out.Releases[i] = f.State.Releases[i].Clone()
	}
	return out, nil
}

// Save implements state.Store.
func (f *FakeStore) Save(ctx context.Context, st domain.State) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.SaveErr != nil {
		return f.SaveErr
	}
	f.State = st
	f.Saves++
	return nil
}

// ExecID builds a valid deploy execution id from a single byte.
func ExecID(b byte) string { return "exe_" + strings.Repeat(fmt.Sprintf("%02x", b), 12) }

// RollbackID builds a valid rollback execution id from a single byte.
func RollbackID(b byte) string { return "rbk_" + strings.Repeat(fmt.Sprintf("%02x", b), 12) }
