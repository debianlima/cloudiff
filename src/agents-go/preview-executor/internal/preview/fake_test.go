package preview

import (
	"context"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"
)

// fakeDocker implements the effect boundary. Every field is guarded so the
// concurrency tests are race-free.
type fakeDocker struct {
	mu sync.Mutex

	imageUser string
	imageErr  error

	networkExists bool
	networkErr    error

	createErr  error
	running    bool
	runningErr error
	removeErr  error
	pingErr    error

	created []ContainerSpec
	removed []string
	pings   int

	createStarted chan struct{}
	createBlock   chan struct{}
}

func newFakeDocker() *fakeDocker {
	return &fakeDocker{
		imageUser:     ContainerUser,
		networkExists: true,
		running:       true,
	}
}

func (f *fakeDocker) Ping(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pings++
	return f.pingErr
}

func (f *fakeDocker) ImageInspect(context.Context, string) (ImageInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.imageErr != nil {
		return ImageInfo{}, f.imageErr
	}
	return ImageInfo{ID: "sha256:inspected", User: f.imageUser}, nil
}

func (f *fakeDocker) NetworkExists(context.Context, string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.networkErr != nil {
		return false, f.networkErr
	}
	return f.networkExists, nil
}

func (f *fakeDocker) ContainerRemove(_ context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removed = append(f.removed, name)
	return f.removeErr
}

func (f *fakeDocker) ContainerCreateStart(_ context.Context, spec ContainerSpec) error {
	if f.createStarted != nil {
		f.createStarted <- struct{}{}
	}
	if f.createBlock != nil {
		<-f.createBlock
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.createErr != nil {
		return f.createErr
	}
	f.created = append(f.created, spec)
	return nil
}

func (f *fakeDocker) ContainerRunning(context.Context, string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.running, f.runningErr
}

func (f *fakeDocker) createdSpecs() []ContainerSpec {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]ContainerSpec(nil), f.created...)
}

func (f *fakeDocker) removedNames() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.removed...)
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func testConfig() Config {
	return Config{
		Addr:                  "127.0.0.1:0",
		Token:                 "test-token-0123456789",
		DockerEndpoint:        "unix:///var/run/docker.sock",
		Network:               DefaultNetwork,
		PublicBaseURL:         DefaultPublicBaseURL,
		Projects:              append([]string(nil), DefaultProjects...),
		MaxBodyBytes:          DefaultMaxBodyBytes,
		MaxConcurrentPreviews: DefaultMaxConcurrentPreviews,
		ShutdownTimeout:       DefaultShutdownTimeout,
		ReadHeaderTimeout:     DefaultReadHeaderTimeout,
		DockerCreateTimeout:   DefaultDockerCreateTimeout,
		DockerQueryTimeout:    DefaultDockerQueryTimeout,
	}
}

type testRig struct {
	cfg     Config
	docker  *fakeDocker
	store   Store
	metrics *Metrics
	svc     *Service
}

func newTestRig(t *testing.T) *testRig {
	t.Helper()
	cfg := testConfig()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("test config invalid: %v", err)
	}
	docker := newFakeDocker()
	store := NewMemoryStore()
	metrics := newMetrics()
	svc := NewService(cfg, docker, store, metrics, discardLogger())
	svc.now = func() time.Time { return time.Unix(1_700_000_000, 0) }
	return &testRig{cfg: cfg, docker: docker, store: store, metrics: metrics, svc: svc}
}

func validCreate() CreateRequest {
	return CreateRequest{
		PreviewID:             "prv_0123456789abcdef0123",
		ProjectSlug:           DefaultProjects[0],
		TTLSeconds:            DefaultTTLSeconds,
		ArtifactImageID:       "sha256:" + hex64('a'),
		ImmutableSourceDigest: hex64('b'),
		SourceCommit:          hex40('c'),
	}
}

func hex64(c byte) string { return repeatByte(c, 64) }
func hex40(c byte) string { return repeatByte(c, 40) }

func repeatByte(c byte, n int) string {
	out := make([]byte, n)
	for i := range out {
		out[i] = c
	}
	return string(out)
}
