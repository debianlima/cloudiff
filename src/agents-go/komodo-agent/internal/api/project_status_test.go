package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"cloudiff.local/agents/komodo-agent/internal/docker"
)

func TestProjectStatusReadOnlyShape(t *testing.T) {
	env := newTestEnv(t, nil)
	rec := env.do(http.MethodGet, "/komodo/project/status?project=demo", "", agentAuth())
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body)
	}
	body := decodeBody(t, rec)
	if body["ok"] != true || body["project"] != "demo" {
		t.Fatalf("body = %#v", body)
	}
	if body["repo_id"] != testRepoID || body["stack_id"] != testStackID {
		t.Fatalf("ids = %#v", body)
	}
	if body["deploy_status"] != "completed" {
		t.Fatalf("deploy_status = %v", body["deploy_status"])
	}
	runtime, _ := body["runtime"].(map[string]any)
	if runtime["running"] != true || runtime["container_name"] != "cloudif-demo-web-1" || runtime["service"] != "web" {
		t.Fatalf("runtime = %#v", runtime)
	}
	repo, _ := body["repo"].(map[string]any)
	if repo["name"] != "cloudif-demo" || repo["latest_hash"] != "abc123" {
		t.Fatalf("repo = %#v", repo)
	}
	stack, _ := body["stack"].(map[string]any)
	if stack["name"] != "cloudif-demo" || stack["deployed_hash"] != "abc123" {
		t.Fatalf("stack = %#v", stack)
	}
	lookup, _ := body["lookup"].(map[string]any)
	if lookup["repo_attempts_count"] == float64(0) {
		t.Fatalf("lookup = %#v", lookup)
	}
}

func TestProjectStatusPostPayload(t *testing.T) {
	env := newTestEnv(t, nil)
	rec := env.do(http.MethodPost, "/komodo/project/status", `{"project_slug":"cloudif-demo"}`, agentAuth())
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body)
	}
	body := decodeBody(t, rec)
	if body["project"] != "demo" || body["ok"] != true {
		t.Fatalf("body = %#v", body)
	}
}

func TestProjectStatusAliasKomodoStatus(t *testing.T) {
	env := newTestEnv(t, nil)
	for _, path := range []string{"/komodo/status", "/komodo/project/status"} {
		rec := env.do(http.MethodGet, path+"?project=demo", "", agentAuth())
		if rec.Code != http.StatusOK {
			t.Fatalf("%s = %d body=%s", path, rec.Code, rec.Body)
		}
	}
}

func TestProjectStatusFailsExplicitlyWhenKomodoIsDown(t *testing.T) {
	env := newTestEnv(t, nil)
	env.komodo.mu.Lock()
	env.komodo.force = http.StatusInternalServerError
	env.komodo.forceRaw = `{"error":"down"}`
	env.komodo.mu.Unlock()
	rec := env.do(http.MethodGet, "/komodo/project/status?project=demo", "", agentAuth())
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body)
	}
	body := decodeBody(t, rec)
	if body["error"] != "komodo_unavailable" || body["ok"] != false {
		t.Fatalf("body = %#v", body)
	}
}

func TestProjectStatusNotFoundIsReadyNotFailure(t *testing.T) {
	env := newTestEnv(t, nil)
	env.komodo.mu.Lock()
	env.komodo.override = func(op string, params map[string]any) (int, string) {
		switch op {
		case "GetRepo", "GetStack":
			return http.StatusNotFound, `{"error":"not found"}`
		case "ListRepos", "ListStacks":
			return http.StatusOK, `[]`
		case "ListServers":
			return http.StatusOK, `[{"_id":"srv","name":"Local"}]`
		default:
			return http.StatusOK, `{}`
		}
	}
	env.komodo.mu.Unlock()
	rec := env.do(http.MethodGet, "/komodo/project/status?project=ghost", "", agentAuth())
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body)
	}
	body := decodeBody(t, rec)
	if body["deploy_status"] != "ready" || body["ok"] != true {
		t.Fatalf("body = %#v", body)
	}
	if body["repo_id"] != "" || body["stack_id"] != "" {
		t.Fatalf("ids = %#v", body)
	}
}

func TestProjectStatusUsesReadOnlyDockerFallback(t *testing.T) {
	env := newTestEnv(t, nil)
	env.komodo.mu.Lock()
	env.komodo.override = func(op string, params map[string]any) (int, string) {
		switch op {
		case "ListStackServices", "ListAllDockerContainers":
			return http.StatusOK, `[]`
		default:
			return http.StatusOK, defaultKomodoResponse(op)
		}
	}
	env.komodo.mu.Unlock()

	dockerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/containers/json" {
			t.Errorf("unexpected docker path %s", r.URL.Path)
		}
		_, _ = w.Write([]byte(`[{"Id":"c1","Names":["/cloudif-demo-web-1"],"Image":"nginx",
			"State":"running","Status":"Up (healthy)",
			"Labels":{"com.docker.compose.project":"cloudif-demo","com.docker.compose.service":"web"}}]`))
	}))
	defer dockerSrv.Close()
	dc, err := docker.New(dockerSrv.URL)
	if err != nil {
		t.Fatal(err)
	}
	env.api.docker = dc

	rec := env.do(http.MethodGet, "/komodo/project/status?project=demo", "", agentAuth())
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body)
	}
	body := decodeBody(t, rec)
	runtime, _ := body["runtime"].(map[string]any)
	if runtime["running"] != true || runtime["container_name"] != "cloudif-demo-web-1" || runtime["service"] != "web" {
		t.Fatalf("runtime = %#v", runtime)
	}
	if runtime["services_count"] != float64(1) {
		t.Fatalf("services_count = %#v", runtime["services_count"])
	}
}

func TestProjectStatusBodyLimit(t *testing.T) {
	env := newTestEnv(t, nil)
	env.cfg.Limits.MaxBody = 64
	big := `{"project":"demo","x":"` + strings.Repeat("a", 200) + `"}`
	rec := env.do(http.MethodPost, "/komodo/project/status", big, agentAuth())
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body)
	}
}
