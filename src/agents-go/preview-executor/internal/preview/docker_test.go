package preview

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type dockerStub struct {
	mu sync.Mutex

	pingStatus    int
	imageStatus   int
	imageUser     string
	networkStatus int
	createStatus  int
	startStatus   int
	removeStatus  int
	inspectStatus int
	running       bool
	apiVersion    string
	minAPIVersion string
	lastPath      string

	createPayload map[string]any
	createName    string
	started       bool
	startPath     string
}

func newDockerStub() *dockerStub {
	return &dockerStub{
		pingStatus:    http.StatusOK,
		imageStatus:   http.StatusOK,
		imageUser:     ContainerUser,
		networkStatus: http.StatusOK,
		createStatus:  http.StatusCreated,
		startStatus:   http.StatusNoContent,
		removeStatus:  http.StatusNoContent,
		inspectStatus: http.StatusOK,
		running:       true,
		apiVersion:    "1.52",
		minAPIVersion: "1.44",
	}
}

func (d *dockerStub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	defer d.mu.Unlock()
	path := r.URL.Path
	d.lastPath = path
	if strings.HasPrefix(path, "/v1.") {
		if i := strings.Index(path[1:], "/"); i >= 0 {
			path = path[i+1:]
		}
	}
	switch {
	case path == "/_ping":
		w.WriteHeader(d.pingStatus)
		_, _ = w.Write([]byte("OK"))
	case path == "/version":
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ApiVersion":    d.apiVersion,
			"MinAPIVersion": d.minAPIVersion,
			"Version":       "29.10.1",
		})
	case r.Method == http.MethodGet && strings.HasPrefix(path, "/images/"):
		if d.imageStatus != http.StatusOK {
			w.WriteHeader(d.imageStatus)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"Id":     "sha256:inspected",
			"Config": map[string]any{"User": d.imageUser},
		})
	case r.Method == http.MethodGet && strings.HasPrefix(path, "/networks/"):
		w.WriteHeader(d.networkStatus)
	case r.Method == http.MethodPost && path == "/containers/create":
		d.createName = r.URL.Query().Get("name")
		raw, _ := io.ReadAll(r.Body)
		d.createPayload = map[string]any{}
		_ = json.Unmarshal(raw, &d.createPayload)
		w.WriteHeader(d.createStatus)
		_, _ = w.Write([]byte(`{"Id":"deadbeef","Warnings":[]}`))
	case r.Method == http.MethodPost && strings.HasSuffix(path, "/start"):
		d.started = true
		d.startPath = r.URL.Path
		w.WriteHeader(d.startStatus)
	case r.Method == http.MethodDelete && strings.HasPrefix(path, "/containers/"):
		w.WriteHeader(d.removeStatus)
	case r.Method == http.MethodGet && strings.HasPrefix(path, "/containers/"):
		if d.inspectStatus != http.StatusOK {
			w.WriteHeader(d.inspectStatus)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"Name": "/cloudif-prv-0123456789abcdef0123",
			"Config": map[string]any{
				"Image":  "sha256:" + hex64('a'),
				"User":   d.imageUser,
				"Labels": map[string]string{LabelKind: "preview"},
			},
			"HostConfig": map[string]any{
				"ReadonlyRootfs": true,
				"Tmpfs":          map[string]string{TmpfsPath: TmpfsOptions},
				"Memory":         ContainerMemoryBytes,
				"PidsLimit":      ContainerPidsLimit,
				"CapDrop":        []string{"ALL"},
				"SecurityOpt":    []string{"no-new-privileges"},
				"NetworkMode":    DefaultNetwork,
				"RestartPolicy":  map[string]string{"Name": "no"},
				"PortBindings":   map[string]any{},
			},
			"State": map[string]any{"Running": d.running},
			"NetworkSettings": map[string]any{
				"Networks": map[string]any{DefaultNetwork: map[string]any{}},
			},
		})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func TestDockerAPIPingAndInspect(t *testing.T) {
	stub := newDockerStub()
	srv := httptest.NewServer(stub)
	defer srv.Close()

	api, err := NewDockerAPI(srv.URL, time.Second, 2*time.Second)
	if err != nil {
		t.Fatalf("new api: %v", err)
	}
	ctx := context.Background()
	if err := api.Ping(ctx); err != nil {
		t.Fatalf("ping: %v", err)
	}

	info, err := api.ImageInspect(ctx, "sha256:"+hex64('a'))
	if err != nil || info.User != ContainerUser {
		t.Fatalf("inspect: info=%+v err=%v", info, err)
	}

	stub.imageStatus = http.StatusNotFound
	if _, err := api.ImageInspect(ctx, "sha256:"+hex64('a')); !errors.Is(err, ErrImageNotFound) {
		t.Fatalf("missing image error = %v", err)
	}

	stub.networkStatus = http.StatusOK
	if exists, err := api.NetworkExists(ctx, DefaultNetwork); err != nil || !exists {
		t.Fatalf("network exists: %v %v", exists, err)
	}
	stub.networkStatus = http.StatusNotFound
	if exists, err := api.NetworkExists(ctx, DefaultNetwork); err != nil || exists {
		t.Fatalf("network missing: %v %v", exists, err)
	}
}

func TestDockerAPIVersionAndInspect(t *testing.T) {
	stub := newDockerStub()
	srv := httptest.NewServer(stub)
	defer srv.Close()

	api, err := NewDockerAPI(srv.URL, time.Second, 2*time.Second)
	if err != nil {
		t.Fatalf("new api: %v", err)
	}
	version, err := api.Version(context.Background())
	if err != nil || version != "1.52" {
		t.Fatalf("version = %q err=%v", version, err)
	}
	if stub.lastPath != "/version" {
		t.Errorf("version path = %q, want unversioned /version", stub.lastPath)
	}
	facts, err := api.ContainerInspect(context.Background(), "cloudif-prv-0123456789abcdef0123")
	if err != nil {
		t.Fatalf("inspect: %v", err)
	}
	if !strings.HasPrefix(stub.lastPath, "/v1.52/containers/") {
		t.Errorf("inspect path = %q, want negotiated /v1.52 prefix", stub.lastPath)
	}
	if facts.Name != "cloudif-prv-0123456789abcdef0123" ||
		facts.User != ContainerUser ||
		!facts.ReadonlyRootfs ||
		facts.Memory != ContainerMemoryBytes ||
		facts.PidsLimit != ContainerPidsLimit ||
		facts.RestartPolicy != "no" ||
		facts.NetworkMode != DefaultNetwork ||
		facts.PublishedPorts != 0 ||
		!facts.Running {
		t.Errorf("facts = %+v", facts)
	}
	if len(facts.Networks) != 1 || facts.Networks[0] != DefaultNetwork {
		t.Errorf("networks = %v", facts.Networks)
	}
	stub.inspectStatus = http.StatusNotFound
	if _, err := api.ContainerInspect(context.Background(), "missing"); !errors.Is(err, ErrContainerNotFound) {
		t.Fatalf("missing container error = %v", err)
	}
}

func TestDockerAPIVersionFloor(t *testing.T) {
	stub := newDockerStub()
	stub.apiVersion = "1.41"
	stub.minAPIVersion = "1.24"
	srv := httptest.NewServer(stub)
	defer srv.Close()

	api, err := NewDockerAPI(srv.URL, time.Second, time.Second)
	if err != nil {
		t.Fatalf("new api: %v", err)
	}
	if _, err := api.Version(context.Background()); err == nil {
		t.Fatal("old daemon version must be rejected")
	}
	// A fresh client: Ping must fail readiness because the floor is not met.
	api2, _ := NewDockerAPI(srv.URL, time.Second, time.Second)
	if err := api2.Ping(context.Background()); err == nil {
		t.Fatal("Ping must fail on a daemon below the API floor")
	}
	if _, err := api2.ImageInspect(context.Background(), "sha256:"+hex64('a')); err == nil {
		t.Fatal("ImageInspect must fail before sending a versioned request")
	}
	if stub.lastPath != "/version" {
		t.Errorf("last path = %q, want /version only", stub.lastPath)
	}
}

func TestDockerAPIContainerLifecycle(t *testing.T) {
	stub := newDockerStub()
	srv := httptest.NewServer(stub)
	defer srv.Close()

	api, err := NewDockerAPI(srv.URL, time.Second, 2*time.Second)
	if err != nil {
		t.Fatalf("new api: %v", err)
	}
	ctx := context.Background()
	spec := ContainerSpec{
		Name:        "cloudif-prv-0123456789abcdef0123",
		Image:       "sha256:" + hex64('a'),
		User:        ContainerUser,
		Network:     DefaultNetwork,
		Readonly:    true,
		Tmpfs:       map[string]string{TmpfsPath: TmpfsOptions},
		Memory:      ContainerMemoryBytes,
		PidsLimit:   ContainerPidsLimit,
		CapDrop:     []string{"ALL"},
		SecurityOpt: []string{"no-new-privileges"},
		Labels:      map[string]string{LabelKind: "preview"},
	}
	if err := api.ContainerCreateStart(ctx, spec); err != nil {
		t.Fatalf("create: %v", err)
	}
	if !stub.started {
		t.Fatal("container start was not called")
	}
	if stub.createName != spec.Name {
		t.Errorf("create name query = %q", stub.createName)
	}
	payload := stub.createPayload
	if payload["Image"] != spec.Image || payload["User"] != ContainerUser {
		t.Errorf("payload image/user = %v/%v", payload["Image"], payload["User"])
	}
	host, ok := payload["HostConfig"].(map[string]any)
	if !ok {
		t.Fatalf("host config = %#v", payload["HostConfig"])
	}
	if host["NetworkMode"] != DefaultNetwork {
		t.Errorf("network = %v", host["NetworkMode"])
	}
	if host["ReadonlyRootfs"] != true {
		t.Errorf("readonly = %v", host["ReadonlyRootfs"])
	}
	tmpfs, _ := host["Tmpfs"].(map[string]any)
	if tmpfs[TmpfsPath] != TmpfsOptions {
		t.Errorf("tmpfs = %v", host["Tmpfs"])
	}
	if host["Memory"] != float64(ContainerMemoryBytes) || host["PidsLimit"] != float64(ContainerPidsLimit) {
		t.Errorf("limits = %v/%v", host["Memory"], host["PidsLimit"])
	}
	caps, _ := host["CapDrop"].([]any)
	if len(caps) != 1 || caps[0] != "ALL" {
		t.Errorf("cap drop = %v", host["CapDrop"])
	}
	sec, _ := host["SecurityOpt"].([]any)
	if len(sec) != 1 || sec[0] != "no-new-privileges" {
		t.Errorf("security opt = %v", host["SecurityOpt"])
	}
	restart, _ := host["RestartPolicy"].(map[string]any)
	if restart["Name"] != "no" {
		t.Errorf("restart policy = %v", host["RestartPolicy"])
	}

	running, err := api.ContainerRunning(ctx, spec.Name)
	if err != nil || !running {
		t.Fatalf("running = %v err=%v", running, err)
	}
	stub.inspectStatus = http.StatusNotFound
	if running, err = api.ContainerRunning(ctx, spec.Name); err != nil || running {
		t.Fatalf("missing container running = %v err=%v", running, err)
	}

	if err := api.ContainerRemove(ctx, spec.Name); err != nil {
		t.Fatalf("remove: %v", err)
	}
	stub.removeStatus = http.StatusNotFound
	if err := api.ContainerRemove(ctx, spec.Name); err != nil {
		t.Fatalf("remove missing must succeed: %v", err)
	}
}

func TestDockerAPIErrors(t *testing.T) {
	stub := newDockerStub()
	stub.pingStatus = http.StatusInternalServerError
	stub.createStatus = http.StatusConflict
	srv := httptest.NewServer(stub)
	defer srv.Close()

	api, err := NewDockerAPI(srv.URL, time.Second, 2*time.Second)
	if err != nil {
		t.Fatalf("new api: %v", err)
	}
	ctx := context.Background()
	if err := api.Ping(ctx); err == nil {
		t.Fatal("ping must fail on 500")
	}
	err = api.ContainerCreateStart(ctx, ContainerSpec{Name: "x", Image: "sha256:" + hex64('a')})
	var httpErr *DockerHTTPError
	if !errors.As(err, &httpErr) || httpErr.Status != http.StatusConflict {
		t.Fatalf("create error = %v", err)
	}
}

func TestDockerAPIEndpoints(t *testing.T) {
	if _, err := NewDockerAPI("", time.Second, time.Second); err != nil {
		t.Fatalf("default endpoint: %v", err)
	}
	if _, err := NewDockerAPI("unix://", time.Second, time.Second); err == nil {
		t.Fatal("empty unix path must fail")
	}
	if _, err := NewDockerAPI("npipe:////./pipe/docker_engine", time.Second, time.Second); err == nil {
		t.Fatal("unsupported endpoint must fail")
	}
	if _, err := NewDockerAPI("http://", time.Second, time.Second); err == nil {
		t.Fatal("empty http host must fail")
	}
}
