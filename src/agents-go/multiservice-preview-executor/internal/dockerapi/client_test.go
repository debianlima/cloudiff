package dockerapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"cloudiff.local/agents/multiservice-preview-executor/internal/engine"
)

func newTestClient(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client, err := New(server.URL)
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	return client
}

func TestPing(t *testing.T) {
	client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/_ping" {
			t.Errorf("path = %q", r.URL.Path)
		}
		_, _ = w.Write([]byte("OK"))
	})
	if err := client.Ping(context.Background()); err != nil {
		t.Fatalf("ping: %v", err)
	}
}

func TestInspectImage(t *testing.T) {
	ref := "sha256:" + repeat("5", 64)
	client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/images/"+ref+"/json" {
			t.Errorf("path = %q", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"Id":%q,"Config":{"User":"65532:65532","Labels":{"org.cloudiff.kind":"application"}}}`, ref)
	})
	info, err := client.InspectImage(context.Background(), ref)
	if err != nil {
		t.Fatalf("inspect image: %v", err)
	}
	if info.ID != ref || info.User != "65532:65532" || info.Labels["org.cloudiff.kind"] != "application" {
		t.Fatalf("unexpected image info: %+v", info)
	}
}

func TestInspectImageNotFound(t *testing.T) {
	client := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"No such image: sha256:dead"}`))
	})
	_, err := client.InspectImage(context.Background(), "sha256:"+repeat("d", 64))
	if !errors.Is(err, engine.ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
}

func TestCreateNetworkRequest(t *testing.T) {
	var captured map[string]any
	var path string
	client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		raw, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(raw, &captured); err != nil {
			t.Errorf("decode body: %v", err)
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"Id":"net-1"}`))
	})
	err := client.CreateNetwork(context.Background(), "cloudif-pv-x", map[string]string{"org.cloudiff.preview": "pv_x"})
	if err != nil {
		t.Fatalf("create network: %v", err)
	}
	if path != "/networks/create" {
		t.Fatalf("path = %q", path)
	}
	if captured["Name"] != "cloudif-pv-x" || captured["Internal"] != true || captured["CheckDuplicate"] != true {
		t.Fatalf("unexpected network payload: %#v", captured)
	}
	labels, _ := captured["Labels"].(map[string]any)
	if labels["org.cloudiff.preview"] != "pv_x" {
		t.Fatalf("missing preview label: %#v", captured)
	}
}

func TestCreateNetworkRecoversMatchingExistingNetwork(t *testing.T) {
	client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/networks/create":
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"message":"network with name cloudif-pv-x already exists"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/networks/cloudif-pv-x":
			_, _ = w.Write([]byte(`{"Labels":{"org.cloudiff.preview":"pv_x"}}`))
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
	})
	if err := client.CreateNetwork(context.Background(), "cloudif-pv-x", map[string]string{"org.cloudiff.preview": "pv_x"}); err != nil {
		t.Fatalf("matching network should be reused: %v", err)
	}
}

func TestCreateNetworkDoesNotReuseForeignNetwork(t *testing.T) {
	client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost:
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"message":"network with name cloudif-pv-x already exists"}`))
		case r.Method == http.MethodGet:
			_, _ = w.Write([]byte(`{"Labels":{"org.cloudiff.preview":"pv_other"}}`))
		}
	})
	if err := client.CreateNetwork(context.Background(), "cloudif-pv-x", map[string]string{"org.cloudiff.preview": "pv_x"}); err == nil {
		t.Fatalf("foreign network must not be reused")
	}
}

func TestCreateAndStartContainerSpec(t *testing.T) {
	spec := engine.ContainerSpec{
		Name:          "cloudif-pv-x-web",
		ImageID:       "sha256:" + repeat("5", 64),
		Network:       "cloudif-pv-x",
		Alias:         "web",
		ContainerPort: 8080,
		Labels:        map[string]string{"org.cloudiff.preview": "pv_x", "org.cloudiff.service": "web"},
	}
	var captured map[string]any
	var createQuery string
	started := false
	client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/containers/create":
			createQuery = r.URL.Query().Get("name")
			raw, _ := io.ReadAll(r.Body)
			if err := json.Unmarshal(raw, &captured); err != nil {
				t.Errorf("decode create body: %v", err)
			}
			_, _ = w.Write([]byte(`{"Id":"abc123"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/containers/abc123/start":
			started = true
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
	})
	id, err := client.CreateAndStartContainer(context.Background(), spec)
	if err != nil {
		t.Fatalf("create container: %v", err)
	}
	if id != "abc123" || !started {
		t.Fatalf("id=%q started=%v", id, started)
	}
	if createQuery != "cloudif-pv-x-web" {
		t.Fatalf("name query = %q", createQuery)
	}
	if captured["Image"] != spec.ImageID {
		t.Fatalf("image = %#v", captured["Image"])
	}
	labels, _ := captured["Labels"].(map[string]any)
	if labels["org.cloudiff.service"] != "web" {
		t.Fatalf("labels = %#v", captured["Labels"])
	}
	exposed, _ := captured["ExposedPorts"].(map[string]any)
	if _, ok := exposed["8080/tcp"]; !ok {
		t.Fatalf("exposed ports = %#v", captured["ExposedPorts"])
	}
	hostConfig, _ := captured["HostConfig"].(map[string]any)
	if hostConfig["ReadonlyRootfs"] != true {
		t.Fatalf("rootfs is not read-only: %#v", hostConfig)
	}
	if hostConfig["NetworkMode"] != "cloudif-pv-x" {
		t.Fatalf("network mode = %#v", hostConfig["NetworkMode"])
	}
	if hostConfig["Memory"] != float64(512<<20) || hostConfig["NanoCpus"] != float64(1_000_000_000) || hostConfig["PidsLimit"] != float64(256) {
		t.Fatalf("resource limits = %#v", hostConfig)
	}
	capDrop, _ := hostConfig["CapDrop"].([]any)
	if len(capDrop) != 1 || capDrop[0] != "ALL" {
		t.Fatalf("cap drop = %#v", hostConfig["CapDrop"])
	}
	securityOpt, _ := hostConfig["SecurityOpt"].([]any)
	if len(securityOpt) != 1 || securityOpt[0] != "no-new-privileges" {
		t.Fatalf("security opt = %#v", hostConfig["SecurityOpt"])
	}
	restart, _ := hostConfig["RestartPolicy"].(map[string]any)
	if restart["Name"] != "no" {
		t.Fatalf("restart policy = %#v", hostConfig["RestartPolicy"])
	}
	tmpfs, _ := hostConfig["Tmpfs"].(map[string]any)
	if tmpfs["/tmp"] != "rw,noexec,nosuid,size=64m" {
		t.Fatalf("tmpfs = %#v", hostConfig["Tmpfs"])
	}
	portBindings, _ := hostConfig["PortBindings"].(map[string]any)
	bindings, _ := portBindings["8080/tcp"].([]any)
	if len(bindings) != 1 {
		t.Fatalf("port bindings = %#v", portBindings)
	}
	binding, _ := bindings[0].(map[string]any)
	if binding["HostIp"] != "127.0.0.1" || binding["HostPort"] != "" {
		t.Fatalf("binding = %#v", binding)
	}
	networking, _ := captured["NetworkingConfig"].(map[string]any)
	endpoints, _ := networking["EndpointsConfig"].(map[string]any)
	networkEndpoint, _ := endpoints["cloudif-pv-x"].(map[string]any)
	aliases, _ := networkEndpoint["Aliases"].([]any)
	if len(aliases) != 1 || aliases[0] != "web" {
		t.Fatalf("aliases = %#v", networkEndpoint)
	}
}

func TestCreateContainerStartFailureRemovesContainer(t *testing.T) {
	removed := false
	client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/containers/create":
			_, _ = w.Write([]byte(`{"Id":"abc123"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/containers/abc123/start":
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"message":"port is already allocated"}`))
		case r.Method == http.MethodDelete && r.URL.Path == "/containers/abc123":
			removed = true
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
	})
	_, err := client.CreateAndStartContainer(context.Background(), engine.ContainerSpec{
		Name: "cloudif-pv-x-web", ImageID: "sha256:" + repeat("5", 64), Network: "cloudif-pv-x", Alias: "web", ContainerPort: 8080,
	})
	if err == nil {
		t.Fatalf("start failure must be reported")
	}
	if !removed {
		t.Fatalf("created container was not removed")
	}
}

func TestInspectContainerLoopbackPort(t *testing.T) {
	client := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"Id":"abc","Name":"/cloudif-pv-x-web","State":{"Running":true},"NetworkSettings":{"Ports":{"8080/tcp":[{"HostIp":"0.0.0.0","HostPort":"1111"},{"HostIp":"127.0.0.1","HostPort":"49153"}]}}}`))
	})
	info, err := client.InspectContainer(context.Background(), "cloudif-pv-x-web")
	if err != nil {
		t.Fatalf("inspect: %v", err)
	}
	if info.HostPort != 49153 || !info.Running || info.Name != "cloudif-pv-x-web" {
		t.Fatalf("unexpected container info: %+v", info)
	}
}

func TestInspectContainerWithoutLoopbackPort(t *testing.T) {
	client := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"Id":"abc","Name":"/x","State":{"Running":true},"NetworkSettings":{"Ports":{"8080/tcp":[{"HostIp":"0.0.0.0","HostPort":"1111"}]}}}`))
	})
	_, err := client.InspectContainer(context.Background(), "x")
	if !errors.Is(err, engine.ErrPortNotAssigned) {
		t.Fatalf("expected ErrPortNotAssigned, got %v", err)
	}
}

func TestListContainerNames(t *testing.T) {
	client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/containers/json" || r.URL.Query().Get("all") != "1" {
			t.Errorf("unexpected request %s", r.URL.String())
		}
		_, _ = w.Write([]byte(`[{"Names":["/a","/b"]},{"Names":["/c"]}]`))
	})
	names, err := client.ListContainerNames(context.Background(), true)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(names) != 3 || names[0] != "a" || names[2] != "c" {
		t.Fatalf("unexpected names: %v", names)
	}
}

func TestListRunningContainerNamesOmitsAllQuery(t *testing.T) {
	client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/containers/json" || r.URL.Query().Get("all") != "" {
			t.Errorf("unexpected request %s", r.URL.String())
		}
		_, _ = w.Write([]byte(`[{"Names":["/a"]}]`))
	})
	names, err := client.ListContainerNames(context.Background(), false)
	if err != nil || len(names) != 1 || names[0] != "a" {
		t.Fatalf("list running: %v %v", names, err)
	}
}

func TestRemoveIgnoresNotFound(t *testing.T) {
	client := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"no such object"}`))
	})
	if err := client.RemoveContainer(context.Background(), "missing"); err != nil {
		t.Fatalf("remove container: %v", err)
	}
	if err := client.RemoveNetwork(context.Background(), "missing"); err != nil {
		t.Fatalf("remove network: %v", err)
	}
}

func TestAPIErrorSurfacesMessage(t *testing.T) {
	client := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"message":"driver failed programming external connectivity"}`))
	})
	err := client.CreateNetwork(context.Background(), "cloudif-pv-x", nil)
	if err == nil {
		t.Fatalf("expected error")
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusInternalServerError {
		t.Fatalf("unexpected error type: %v", err)
	}
	if !contains(err.Error(), "driver failed programming external connectivity") {
		t.Fatalf("message not surfaced: %v", err)
	}
}

func TestUnsupportedDockerHost(t *testing.T) {
	if _, err := New("npipe:////./pipe/docker_engine"); err == nil {
		t.Fatalf("windows npipe must be rejected")
	}
}

func TestInspectImageReportsRepoDigests(t *testing.T) {
	ref := "nginx@sha256:" + repeat("6", 64)
	client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/images/"+ref+"/json" {
			t.Errorf("path = %q", r.URL.Path)
		}
		_, _ = fmt.Fprintf(w, `{"Id":"sha256:%s","RepoDigests":[%q],"Config":{"User":"101:101"}}`, repeat("7", 64), ref)
	})
	info, err := client.InspectImage(context.Background(), ref)
	if err != nil {
		t.Fatalf("inspect image: %v", err)
	}
	if len(info.RepoDigests) != 1 || info.RepoDigests[0] != ref {
		t.Fatalf("repo digests not decoded: %+v", info.RepoDigests)
	}
}

func TestInspectContainerStateIncludesImageLabelsAndNetworks(t *testing.T) {
	client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/containers/cloudif-p1026-w1-preview-web/json" {
			t.Errorf("path = %q", r.URL.Path)
		}
		_, _ = w.Write([]byte(`{
			"Id":"abc",
			"Name":"/cloudif-p1026-w1-preview-web",
			"Image":"sha256:` + repeat("6", 64) + `",
			"State":{"Running":true},
			"Config":{"Labels":{"org.cloudiff.project":"project-a"}},
			"NetworkSettings":{"Networks":{"cloudif-publications":{},"cloudif-pv-x":{}}}
		}`))
	})
	info, err := client.InspectContainerState(context.Background(), "cloudif-p1026-w1-preview-web")
	if err != nil {
		t.Fatalf("inspect state: %v", err)
	}
	if info.Name != "cloudif-p1026-w1-preview-web" || !info.Running || info.Image != "sha256:"+repeat("6", 64) {
		t.Fatalf("unexpected container info: %+v", info)
	}
	if info.Labels["org.cloudiff.project"] != "project-a" {
		t.Fatalf("labels not decoded: %+v", info.Labels)
	}
	if len(info.Networks) != 2 || info.Networks[0] != "cloudif-publications" || info.Networks[1] != "cloudif-pv-x" {
		t.Fatalf("networks not decoded/sorted: %v", info.Networks)
	}
}

func TestInspectContainerStateNotFound(t *testing.T) {
	client := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"No such container"}`))
	})
	if _, err := client.InspectContainerState(context.Background(), "missing"); !errors.Is(err, engine.ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
}

func TestRunBridgeContainerRequest(t *testing.T) {
	spec := engine.BridgeContainerSpec{
		Name:          "cloudif-p1026-w1-preview-web",
		ImageRef:      "nginx@sha256:" + repeat("6", 64),
		User:          "101:101",
		Network:       "cloudif-publications",
		NetworkAlias:  "cloudif-p1026-w1-preview-web",
		Labels:        map[string]string{"org.cloudiff.preview-workspace-bridge": "true"},
		Mounts:        []engine.VolumeMount{{Source: "/srv/bridges/nginx.conf", Target: "/etc/nginx/nginx.conf", ReadOnly: true}},
		Tmpfs:         map[string]string{"/tmp": "rw,noexec,nosuid,size=32m,uid=101,gid=101,mode=1777"},
		CapDrop:       []string{"ALL"},
		CapAdd:        []string{"NET_BIND_SERVICE"},
		PidsLimit:     128,
		MemoryBytes:   128 << 20,
		NanoCPUs:      250_000_000,
		RestartPolicy: "unless-stopped",
	}
	var captured map[string]any
	var createQuery, startPath string
	client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/containers/create":
			createQuery = r.URL.RawQuery
			raw, _ := io.ReadAll(r.Body)
			if err := json.Unmarshal(raw, &captured); err != nil {
				t.Errorf("decode body: %v", err)
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"Id":"bridge-id"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/containers/bridge-id/start":
			startPath = r.URL.Path
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
	})
	id, err := client.RunBridgeContainer(context.Background(), spec)
	if err != nil {
		t.Fatalf("run bridge: %v", err)
	}
	if id != "bridge-id" || startPath != "/containers/bridge-id/start" {
		t.Fatalf("unexpected create/start: id=%q start=%q", id, startPath)
	}
	if createQuery != "name=cloudif-p1026-w1-preview-web" {
		t.Fatalf("create query = %q", createQuery)
	}
	if captured["Image"] != spec.ImageRef || captured["User"] != "101:101" {
		t.Fatalf("unexpected config: %#v", captured)
	}
	hostConfig, _ := captured["HostConfig"].(map[string]any)
	if hostConfig["NetworkMode"] != "cloudif-publications" || hostConfig["ReadonlyRootfs"] != true {
		t.Fatalf("unexpected host config: %#v", hostConfig)
	}
	for key, want := range map[string]float64{"PidsLimit": 128, "Memory": 128 << 20, "NanoCpus": 250_000_000} {
		if hostConfig[key] != want {
			t.Fatalf("%s = %#v, want %v", key, hostConfig[key], want)
		}
	}
	if tmpfs, _ := hostConfig["Tmpfs"].(map[string]any); tmpfs["/tmp"] != spec.Tmpfs["/tmp"] {
		t.Fatalf("unexpected tmpfs: %#v", hostConfig["Tmpfs"])
	}
	caps, _ := hostConfig["CapDrop"].([]any)
	if len(caps) != 1 || caps[0] != "ALL" {
		t.Fatalf("unexpected cap drop: %#v", hostConfig["CapDrop"])
	}
	caps, _ = hostConfig["CapAdd"].([]any)
	if len(caps) != 1 || caps[0] != "NET_BIND_SERVICE" {
		t.Fatalf("unexpected cap add: %#v", hostConfig["CapAdd"])
	}
	restart, _ := hostConfig["RestartPolicy"].(map[string]any)
	if restart["Name"] != "unless-stopped" {
		t.Fatalf("unexpected restart policy: %#v", hostConfig["RestartPolicy"])
	}
	mounts, _ := hostConfig["Mounts"].([]any)
	if len(mounts) != 1 {
		t.Fatalf("expected one mount: %#v", hostConfig["Mounts"])
	}
	mount, _ := mounts[0].(map[string]any)
	if mount["Type"] != "bind" || mount["Source"] != "/srv/bridges/nginx.conf" || mount["Target"] != "/etc/nginx/nginx.conf" || mount["ReadOnly"] != true {
		t.Fatalf("unexpected mount: %#v", mount)
	}
	networking, _ := captured["NetworkingConfig"].(map[string]any)
	endpoints, _ := networking["EndpointsConfig"].(map[string]any)
	endpoint, _ := endpoints["cloudif-publications"].(map[string]any)
	aliases, _ := endpoint["Aliases"].([]any)
	if len(aliases) != 1 || aliases[0] != spec.NetworkAlias {
		t.Fatalf("unexpected networking config: %#v", captured["NetworkingConfig"])
	}
}

func TestListBridgeContainersUsesLabelFilter(t *testing.T) {
	client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/containers/json" {
			t.Errorf("path = %q", r.URL.Path)
		}
		if r.URL.Query().Get("all") != "1" {
			t.Errorf("missing all=1: %s", r.URL.RawQuery)
		}
		if filters := r.URL.Query().Get("filters"); !contains(filters, "org.cloudiff.preview-workspace-bridge=true") {
			t.Errorf("missing bridge label filter: %s", filters)
		}
		_, _ = w.Write([]byte(`[{"Names":["/cloudif-p1026-w1-preview-web"]}]`))
	})
	names, err := client.ListBridgeContainers(context.Background())
	if err != nil {
		t.Fatalf("list bridges: %v", err)
	}
	if len(names) != 1 || names[0] != "cloudif-p1026-w1-preview-web" {
		t.Fatalf("unexpected bridges: %v", names)
	}
}

func TestConnectAndDisconnectNetworkRequests(t *testing.T) {
	var paths []string
	var bodies []map[string]any
	client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		var body map[string]any
		raw, _ := io.ReadAll(r.Body)
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &body); err != nil {
				t.Errorf("decode body: %v", err)
			}
		}
		bodies = append(bodies, body)
		w.WriteHeader(http.StatusOK)
	})
	if err := client.ConnectNetwork(context.Background(), "cloudif-pv-x", "bridge"); err != nil {
		t.Fatalf("connect: %v", err)
	}
	if err := client.DisconnectNetwork(context.Background(), "cloudif-pv-x", "bridge"); err != nil {
		t.Fatalf("disconnect: %v", err)
	}
	want := []string{"/networks/cloudif-pv-x/connect", "/networks/cloudif-pv-x/disconnect"}
	if len(paths) != 2 || paths[0] != want[0] || paths[1] != want[1] {
		t.Fatalf("unexpected paths: %v", paths)
	}
	if bodies[0]["Container"] != "bridge" {
		t.Fatalf("unexpected connect body: %#v", bodies[0])
	}
	if bodies[1]["Container"] != "bridge" || bodies[1]["Force"] != true {
		t.Fatalf("unexpected disconnect body: %#v", bodies[1])
	}
}

func TestExecContainerDemultiplexesStreamAndExitCode(t *testing.T) {
	client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/containers/cloudif-p1026-w1-preview-web/exec":
			raw, _ := io.ReadAll(r.Body)
			var body map[string]any
			if err := json.Unmarshal(raw, &body); err != nil {
				t.Errorf("decode exec create: %v", err)
			}
			cmd, _ := body["Cmd"].([]any)
			if len(cmd) != 3 || cmd[0] != "nginx" || cmd[1] != "-s" || cmd[2] != "reload" {
				t.Errorf("unexpected exec cmd: %#v", body["Cmd"])
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"Id":"exec-1"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/exec/exec-1/start":
			w.Header().Set("Content-Type", "application/vnd.docker.raw-stream")
			_, _ = w.Write(frame(1, `{"ok":true}`))
			_, _ = w.Write(frame(2, "warning"))
		case r.Method == http.MethodGet && r.URL.Path == "/exec/exec-1/json":
			_, _ = w.Write([]byte(`{"ExitCode":0,"Running":false}`))
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
	})
	result, err := client.ExecContainer(context.Background(), "cloudif-p1026-w1-preview-web", []string{"nginx", "-s", "reload"})
	if err != nil {
		t.Fatalf("exec: %v", err)
	}
	if result.ExitCode != 0 || result.Stdout != `{"ok":true}` || result.Stderr != "warning" {
		t.Fatalf("unexpected exec result: %+v", result)
	}
}

func TestDemuxStreamHandlesUnframedOutput(t *testing.T) {
	stdout, stderr := demuxStream([]byte(`plain text`))
	if stdout != "plain text" || stderr != "" {
		t.Fatalf("unframed output was not passed through: %q %q", stdout, stderr)
	}
	stdout, stderr = demuxStream(append(frame(1, "one"), frame(1, "two")...))
	if stdout != "onetwo" || stderr != "" {
		t.Fatalf("frames were not concatenated: %q %q", stdout, stderr)
	}
}

func TestExecContainerNotFound(t *testing.T) {
	client := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"No such container"}`))
	})
	if _, err := client.ExecContainer(context.Background(), "missing", []string{"true"}); !errors.Is(err, engine.ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
}

func frame(stream byte, payload string) []byte {
	buffer := make([]byte, 8+len(payload))
	buffer[0] = stream
	buffer[4] = byte(len(payload) >> 24)
	buffer[5] = byte(len(payload) >> 16)
	buffer[6] = byte(len(payload) >> 8)
	buffer[7] = byte(len(payload))
	copy(buffer[8:], payload)
	return buffer
}

func repeat(char string, count int) string {
	out := make([]byte, count)
	for i := range out {
		out[i] = char[0]
	}
	return string(out)
}

func contains(haystack, needle string) bool {
	return len(haystack) >= len(needle) && (func() bool {
		for i := 0; i+len(needle) <= len(haystack); i++ {
			if haystack[i:i+len(needle)] == needle {
				return true
			}
		}
		return false
	})()
}
