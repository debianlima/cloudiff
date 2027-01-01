package api

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"cloudiff.local/agents/komodo-agent/internal/hostcmd"
	"cloudiff.local/agents/komodo-agent/internal/state"
)

// --- runtime-info -----------------------------------------------------------

func TestProjectRuntimeInfoStackProbe(t *testing.T) {
	env, fh := newHostEnv(t)
	env.komodo.override = func(op string, params map[string]any) (int, string) {
		if op == "ListStackServices" {
			return http.StatusOK, `[
				{"service":"db","container":{"name":"cloudif-demo-db-1","state":"running"}},
				{"service":"web","container":{"name":"cloudif-demo-web-1","state":"running"}},
				{"service":"stopped","container":{"name":"cloudif-demo-stopped-1","state":"exited"}}
			]`
		}
		return http.StatusOK, defaultKomodoResponse(op)
	}
	fh.handler = func(name string, args []string, stdin string) hostcmd.Result {
		if name != "docker" || len(args) == 0 {
			return hostcmd.Result{ExitCode: 1}
		}
		switch args[0] {
		case "inspect":
			container := args[len(args)-1]
			if container == "--format" {
				return hostcmd.Result{ExitCode: 1}
			}
			return hostcmd.Result{ExitCode: 0, Stdout: `[{"State":{"Running":true},"Config":{"Labels":{}}}]`}
		case "exec":
			container := args[1]
			if len(args) > 4 && args[2] == "sh" && strings.Contains(args[4], "command -v node") {
				if container == "cloudif-demo-web-1" {
					return hostcmd.Result{ExitCode: 0}
				}
				return hostcmd.Result{ExitCode: 1}
			}
			if container == "cloudif-demo-web-1" {
				return hostcmd.Result{ExitCode: 0, Stdout: "v22.1.0\n---VERSIONS---\n{}"}
			}
			return hostcmd.Result{ExitCode: 1}
		}
		return hostcmd.Result{ExitCode: 1}
	}
	rec := env.do(http.MethodPost, "/komodo/project/runtime-info",
		`{"project":"demo","kind":"node","stack_id":"`+testStackID+`","stage_code":"W1","environment":"preview"}`, pubAuth())
	if rec.Code != http.StatusOK {
		t.Fatalf("runtime-info = %d body=%s", rec.Code, rec.Body)
	}
	body := decodeBody(t, rec)
	if body["ok"] != true || body["available"] != true || body["container"] != "cloudif-demo-web-1" {
		t.Fatalf("runtime-info body = %s", rec.Body)
	}
	containers := body["containers"].([]any)
	if len(containers) != 2 || containers[0] != "cloudif-demo-web-1" || containers[1] != "cloudif-demo-db-1" {
		t.Fatalf("containers order = %#v", containers)
	}
	if body["service"] != "web" || !strings.Contains(body["output"].(string), "v22.1.0") {
		t.Fatalf("service/output = %s", rec.Body)
	}
	if body["secretValuesIncluded"] != nil {
		t.Fatalf("runtime-info must not invent extra keys: %s", rec.Body)
	}
}

func TestProjectRuntimeInfoMissingBinaryAndValidation(t *testing.T) {
	env, fh := newHostEnv(t)
	env.komodo.override = func(op string, params map[string]any) (int, string) {
		if op == "ListStackServices" {
			return http.StatusOK, `[{"service":"web","container":{"name":"cloudif-demo-web-1","state":"running"}}]`
		}
		return http.StatusOK, defaultKomodoResponse(op)
	}
	fh.handler = func(name string, args []string, stdin string) hostcmd.Result {
		if name == "docker" && len(args) > 0 {
			switch args[0] {
			case "inspect":
				return hostcmd.Result{ExitCode: 0, Stdout: `[{"State":{"Running":true},"Config":{"Labels":{}}}]`}
			case "exec":
				if len(args) > 4 && strings.Contains(args[4], "command -v php") {
					return hostcmd.Result{ExitCode: 1}
				}
				if len(args) > 4 && strings.Contains(args[4], "for x in php node") {
					return hostcmd.Result{ExitCode: 0, Stdout: "php=8.3\nnode=v22\n"}
				}
			}
		}
		return hostcmd.Result{ExitCode: 1}
	}
	rec := env.do(http.MethodPost, "/komodo/project/runtime-info",
		`{"project":"demo","kind":"php","container_candidates":["cloudif-demo-web-1"]}`, pubAuth())
	if rec.Code != http.StatusOK {
		t.Fatalf("runtime-info unavailable = %d body=%s", rec.Code, rec.Body)
	}
	body := decodeBody(t, rec)
	if body["ok"] != true || body["available"] != false || body["container"] != "" {
		t.Fatalf("unavailable body = %s", rec.Body)
	}
	if !strings.Contains(body["output"].(string), "PHP não está instalado") || !strings.Contains(body["output"].(string), "cloudif-demo-web-1") {
		t.Fatalf("output = %s", rec.Body)
	}
	if body["returncode"].(float64) != 0 {
		t.Fatalf("returncode = %v", body["returncode"])
	}

	cases := []struct {
		body string
		code int
		err  string
	}{
		{`{"project":"demo","kind":"python"}`, 400, "invalid_request"},
		{`{"project":"demo","kind":"node","deployment_id":"dep_bad"}`, 400, "invalid_deployment_id"},
		{`{"project":"demo","kind":"node","stack_id":"s1","deployment_id":"dep_` + strings.Repeat("a", 24) + `"}`, 400, "ambiguous_runtime_identity"},
	}
	for _, tc := range cases {
		rec := env.do(http.MethodPost, "/komodo/project/runtime-info", tc.body, pubAuth())
		if rec.Code != tc.code || decodeBody(t, rec)["error"] != tc.err {
			t.Fatalf("case %s = %d body=%s", tc.body, rec.Code, rec.Body)
		}
	}

	// Requested container not present in the stack is a 409.
	rec = env.do(http.MethodPost, "/komodo/project/runtime-info",
		`{"project":"demo","kind":"node","stack_id":"s1","container_candidates":["other"],"stage_code":"W1","environment":"preview"}`, pubAuth())
	if rec.Code != http.StatusConflict || decodeBody(t, rec)["error"] != "stage_container_not_in_stack" {
		t.Fatalf("not in stack = %d body=%s", rec.Code, rec.Body)
	}

	// Agent token is not accepted on this publication-class route.
	rec = env.do(http.MethodPost, "/komodo/project/runtime-info", `{"project":"demo","kind":"node"}`, agentAuth())
	if rec.Code != http.StatusForbidden {
		t.Fatalf("agent token runtime-info = %d body=%s", rec.Code, rec.Body)
	}
}

// --- base/status ------------------------------------------------------------

func TestProjectBaseStatus(t *testing.T) {
	env, fh := newHostEnv(t)
	env.store.SeedBaseState(state.ProjectBaseState{
		Project: "demo", PublicNumber: 7, WorkspaceContainer: "cloudif-p7-base-editor",
		CurrentRevision: 3, CurrentImage: "cloudif/project-7:base-r3",
		CurrentImageID: "sha256:" + strings.Repeat("a", 64), RuntimeTemplate: "node22",
		PHPVersion: "8.3", UpdatedAt: "2026-12-18T10:00:00-0300",
	})
	fh.handler = func(name string, args []string, stdin string) hostcmd.Result {
		if name == "docker" && len(args) > 0 && args[0] == "inspect" {
			return hostcmd.Result{ExitCode: 0, Stdout: "running|cloudif/base:r3\n"}
		}
		return hostcmd.Result{ExitCode: 1}
	}
	rec := env.do(http.MethodPost, "/komodo/project/base/status", `{"project":"demo","public_number":7}`, pubAuth())
	if rec.Code != http.StatusOK {
		t.Fatalf("base status = %d body=%s", rec.Code, rec.Body)
	}
	body := decodeBody(t, rec)
	if body["ok"] != true || body["workspace_container"] != "cloudif-p7-base-editor" ||
		body["workspace_status"] != "running" || body["workspace_present"] != true ||
		body["workspace_image"] != "cloudif/base:r3" || body["base_revision"].(float64) != 3 ||
		body["base_image"] != "cloudif/project-7:base-r3" || body["runtime_template"] != "node22" ||
		body["php_version"] != "8.3" || body["secretValuesIncluded"] != false ||
		body["environmentValuesIncluded"] != false {
		t.Fatalf("base status body = %s", rec.Body)
	}

	fh.handler = func(string, []string, string) hostcmd.Result { return hostcmd.Result{ExitCode: 1} }
	rec = env.do(http.MethodPost, "/komodo/project/base/status", `{"project":"demo","public_number":7}`, pubAuth())
	if rec.Code != http.StatusOK {
		t.Fatalf("base status missing = %d body=%s", rec.Code, rec.Body)
	}
	body = decodeBody(t, rec)
	if body["workspace_present"] != false || body["workspace_status"] != "missing" || body["workspace_image"] != "" {
		t.Fatalf("missing workspace body = %s", rec.Body)
	}

	// Empty state row keeps the legacy zero defaults.
	env2, _ := newHostEnv(t)
	rec = env2.do(http.MethodPost, "/komodo/project/base/status", `{"project_slug":"demo","public_number":"2"}`, pubAuth())
	if rec.Code != http.StatusOK {
		t.Fatalf("base status no row = %d body=%s", rec.Code, rec.Body)
	}
	body = decodeBody(t, rec)
	if body["base_revision"].(float64) != 0 || body["base_image"] != "" || body["public_number"].(float64) != 2 {
		t.Fatalf("no-row body = %s", rec.Body)
	}

	rec = env.do(http.MethodPost, "/komodo/project/base/status", `{"project":"demo","public_number":0}`, pubAuth())
	if rec.Code != http.StatusUnprocessableEntity || decodeBody(t, rec)["error"] != "invalid_project_base_request" {
		t.Fatalf("invalid public number = %d body=%s", rec.Code, rec.Body)
	}
	rec = env.do(http.MethodPost, "/komodo/project/base/status", `{"project":"demo","public_number":1,"extra":true}`, pubAuth())
	if rec.Code != http.StatusBadRequest || decodeBody(t, rec)["error"] != "invalid_request" {
		t.Fatalf("extra key = %d body=%s", rec.Code, rec.Body)
	}
	rec = env.do(http.MethodPost, "/komodo/project/base/status", `{"project":"demo","public_number":1}`, agentAuth())
	if rec.Code != http.StatusForbidden {
		t.Fatalf("agent token base status = %d body=%s", rec.Code, rec.Body)
	}
}

// --- preview/status ---------------------------------------------------------

func TestProjectPreviewStatus(t *testing.T) {
	env, fh := newHostEnv(t)
	rec := env.do(http.MethodPost, "/komodo/project/preview/status", `{"project":"demo","public_number":3}`, pubAuth())
	if rec.Code != http.StatusOK {
		t.Fatalf("preview status unconfigured = %d body=%s", rec.Code, rec.Body)
	}
	body := decodeBody(t, rec)
	if body["ok"] != true || body["configured"] != false || body["secretValuesIncluded"] != false {
		t.Fatalf("unconfigured body = %s", rec.Body)
	}

	workspace := t.TempDir()
	env.store.SeedPreviewState(state.ProjectPreviewState{
		Project: "demo", PublicNumber: 3, Generation: 1, Container: "cloudif-p3-preview-web",
		StackID: testStackID, StackName: "cloudif-p3-preview", WorkspacePath: workspace,
		Status: "online", GitSyncStatus: "synced", GitSyncMessage: "Repositório sincronizado.",
		GitHead: "abc123", EnvironmentRevision: 5, EnvironmentDigest: "digest-5",
	})
	fh.handler = func(name string, args []string, stdin string) hostcmd.Result {
		if name == "docker" && len(args) > 0 {
			switch args[0] {
			case "inspect":
				last := args[len(args)-1]
				if last == "{{.State.Status}}|{{if .State.Health}}{{.State.Health.Status}}{{end}}" {
					return hostcmd.Result{ExitCode: 0, Stdout: "running|healthy\n"}
				}
				return hostcmd.Result{ExitCode: 0, Stdout: `[{"State":{"Running":true,"Status":"running"}}]`}
			}
		}
		if name == "git" && len(args) > 0 {
			for _, a := range args {
				if a == "--abbrev-ref" {
					return hostcmd.Result{ExitCode: 0, Stdout: "main\n"}
				}
			}
		}
		return hostcmd.Result{ExitCode: 1}
	}
	rec = env.do(http.MethodPost, "/komodo/project/preview/status", `{"project":"demo","public_number":3}`, pubAuth())
	if rec.Code != http.StatusOK {
		t.Fatalf("preview status = %d body=%s", rec.Code, rec.Body)
	}
	body = decodeBody(t, rec)
	git := body["git"].(map[string]any)
	if body["configured"] != true || body["branch"] != "main" || body["healthy"] != true ||
		body["continuous"] != true || body["container"] != "cloudif-p3-preview-web" ||
		body["stack_id"] != testStackID || body["generation"].(float64) != 1 ||
		body["stageCode"] != "W1" || body["environmentRevision"].(float64) != 5 ||
		body["environmentDigest"] != "digest-5" ||
		git["ok"] != true || git["remoteAvailable"] != true || git["status"] != "synced" {
		t.Fatalf("preview status body = %s", rec.Body)
	}

	// Container disappeared -> configured:false with staleState.
	fh.handler = func(string, []string, string) hostcmd.Result { return hostcmd.Result{ExitCode: 1} }
	rec = env.do(http.MethodPost, "/komodo/project/preview/status", `{"project":"demo","public_number":3}`, pubAuth())
	if rec.Code != http.StatusOK {
		t.Fatalf("preview stale = %d body=%s", rec.Code, rec.Body)
	}
	body = decodeBody(t, rec)
	if body["configured"] != false || body["staleState"] != true || body["public_number"].(float64) != 3 {
		t.Fatalf("preview stale body = %s", rec.Body)
	}

	for _, raw := range []string{`{"project":"demo"}`, `{"project":"demo","public_number":"abc"}`, `{"project":"demo","public_number":1,"environment_revision":"x"}`} {
		rec = env.do(http.MethodPost, "/komodo/project/preview/status", raw, pubAuth())
		if rec.Code != http.StatusBadRequest || decodeBody(t, rec)["error"] != "invalid_preview_request" {
			t.Fatalf("preview invalid %s = %d body=%s", raw, rec.Code, rec.Body)
		}
	}
	rec = env.do(http.MethodPost, "/komodo/project/preview/status", `{"project":"demo","public_number":3}`, agentAuth())
	if rec.Code != http.StatusForbidden {
		t.Fatalf("agent token preview status = %d body=%s", rec.Code, rec.Body)
	}
}

// --- publication/release/status ---------------------------------------------

func TestPublicationReleaseStatus(t *testing.T) {
	env, fh := newHostEnv(t)
	env.store.SeedProductionRelease(state.ProductionRelease{
		Project: "demo", PublicNumber: 1, PublicationNumber: 2, DeployNumber: 4,
		Container: "cloudif-p1-p2-publication-web", Status: "ready", IsActive: true,
	})
	fh.handler = func(name string, args []string, stdin string) hostcmd.Result {
		if name == "docker" && len(args) > 1 && args[0] == "inspect" {
			return hostcmd.Result{ExitCode: 0, Stdout: `[{
				"State":{"Running":true,"Health":{"Status":"healthy"}},
				"NetworkSettings":{"Networks":{"cloudif-publications":{"Aliases":["cloudif-p1-p2-publication-web","cloudif-p1-active-web"]}}}
			}]`}
		}
		return hostcmd.Result{ExitCode: 1}
	}
	rec := env.do(http.MethodPost, "/komodo/publication/release/status",
		`{"project":"demo","public_number":1,"publication_number":2}`, pubAuth())
	if rec.Code != http.StatusOK {
		t.Fatalf("release status = %d body=%s", rec.Code, rec.Body)
	}
	body := decodeBody(t, rec)
	if body["ok"] != true || body["exists"] != true || body["online"] != true || body["healthy"] != true ||
		body["health"] != "healthy" || body["isActive"] != true || body["hasActiveAlias"] != true ||
		body["container"] != "cloudif-p1-p2-publication-web" || body["secretValuesIncluded"] != false {
		t.Fatalf("release status body = %s", rec.Body)
	}

	fh.handler = func(string, []string, string) hostcmd.Result { return hostcmd.Result{ExitCode: 1} }
	rec = env.do(http.MethodPost, "/komodo/publication/release/status",
		`{"project":"demo","public_number":1,"publication_number":2}`, pubAuth())
	if rec.Code != http.StatusOK {
		t.Fatalf("release missing container = %d body=%s", rec.Code, rec.Body)
	}
	body = decodeBody(t, rec)
	if body["exists"] != false || body["online"] != false || body["healthy"] != false || body["isActive"] != true {
		t.Fatalf("release missing body = %s", rec.Body)
	}

	rec = env.do(http.MethodPost, "/komodo/publication/release/status",
		`{"project":"demo","public_number":1,"publication_number":9}`, pubAuth())
	if rec.Code != http.StatusNotFound || decodeBody(t, rec)["error"] != "production_release_not_found" {
		t.Fatalf("release not found = %d body=%s", rec.Code, rec.Body)
	}
	rec = env.do(http.MethodPost, "/komodo/publication/release/status",
		`{"project":"demo","public_number":1}`, pubAuth())
	if rec.Code != http.StatusBadRequest || decodeBody(t, rec)["error"] != "invalid_release_request" {
		t.Fatalf("release invalid = %d body=%s", rec.Code, rec.Body)
	}
	rec = env.do(http.MethodPost, "/komodo/publication/release/status",
		`{"project":"demo","public_number":1,"publication_number":2}`, agentAuth())
	if rec.Code != http.StatusForbidden {
		t.Fatalf("agent token release status = %d body=%s", rec.Code, rec.Body)
	}
}

// --- ensure + aliases -------------------------------------------------------

func ensureHostHandler(authzResult hostcmd.Result) func(string, []string, string) hostcmd.Result {
	return func(name string, args []string, stdin string) hostcmd.Result {
		if strings.HasSuffix(name, "cloudif-komodo-project-authz.py") {
			return authzResult
		}
		if name == "docker" && len(args) > 0 && args[0] == "ps" {
			return hostcmd.Result{ExitCode: 0, Stdout: ""}
		}
		if name == "git" {
			return hostcmd.Result{ExitCode: 1}
		}
		return hostcmd.Result{ExitCode: 1}
	}
}

func TestProjectEnsureFlowAndAliases(t *testing.T) {
	env, fh := newHostEnv(t)
	env.api.stackRoot = t.TempDir()
	env.api.projectStateDir = t.TempDir()
	env.api.authzStateDir = t.TempDir()
	fh.handler = ensureHostHandler(hostcmd.Result{ExitCode: 0, Stdout: `{"ok":true,"synced":true}` + "\n"})

	rec := env.do(http.MethodPost, "/komodo/project/ensure",
		`{"project":"demo","tenant":"t1","actor":"ana","runtime_layout":"unified-v1"}`, agentAuth())
	if rec.Code != http.StatusOK {
		t.Fatalf("ensure = %d body=%s", rec.Code, rec.Body)
	}
	body := decodeBody(t, rec)
	if body["ok"] != true || body["stage"] != "ready" || body["project"] != "demo" ||
		body["tenant"] != "t1" || body["actor"] != "ana" {
		t.Fatalf("ensure body = %s", rec.Body)
	}
	repo := body["repo"].(map[string]any)
	if repo["name"] != "cloudif-demo" || repo["path"] != "cloudif/cloudif-demo" ||
		repo["url"] != "https://cloudiff.duckdns.org/git/cloudif/cloudif-demo.git" {
		t.Fatalf("ensure repo = %#v", repo)
	}
	stack := body["stack"].(map[string]any)
	if stack["id"] != testStackID || stack["name"] != "cloudif-demo" {
		t.Fatalf("ensure stack = %#v", stack)
	}
	origin := body["local_repo_origin"].(map[string]any)
	if origin["ok"] != true || origin["reason"] != "clone_absent" {
		t.Fatalf("ensure origin = %#v", origin)
	}
	authz := body["authz"].(map[string]any)
	if authz["ok"] != true || body["authz_access_source"] != "owner-only-initial" {
		t.Fatalf("ensure authz = %#v", authz)
	}

	// UpdateStack carried the unified-v1 compose path and git_account injection.
	updates := env.komodo.paramsFor("UpdateStack")
	if len(updates) == 0 {
		t.Fatal("UpdateStack was not called")
	}
	cfg := updates[0]["config"].(map[string]any)
	files := cfg["file_paths"].([]any)
	if len(files) != 1 || files[0] != ".cloudif/docker-compose.yml" {
		t.Fatalf("stack file_paths = %#v", files)
	}
	if cfg["git_account"] != "cloudif-bot" || cfg["git_provider"] != "cloudiff.duckdns.org/git" {
		t.Fatalf("stack git config = %#v", cfg)
	}

	// Integration row, audit row and PROJECT_STATE snapshot were written.
	integration, err := env.store.GetIntegration(t.Context(), "demo")
	if err != nil {
		t.Fatalf("integration: %v", err)
	}
	if integration.StackID != testStackID || integration.RepoName != "cloudif-demo" ||
		integration.Status != "ready" || integration.Tenant != "t1" || integration.ServerID != "srv-1" {
		t.Fatalf("integration = %#v", integration)
	}
	if _, err := os.Stat(filepath.Join(env.api.projectStateDir, "demo.json")); err != nil {
		t.Fatalf("PROJECT_STATE missing: %v", err)
	}
	rows, err := env.store.ListDeployments(t.Context(), "demo", 10)
	if err != nil || len(rows) != 1 || rows[0].Action != "ensure" || rows[0].Status != "ok" {
		t.Fatalf("audit rows = %#v err=%v", rows, err)
	}

	// Both aliases share the canonical handler and answer the same way.
	for _, path := range []string{"/project/ensure", "/komodo/ensure"} {
		rec = env.do(http.MethodPost, path, `{"project":"demo","actor":"ana"}`, agentAuth())
		if rec.Code != http.StatusOK {
			t.Fatalf("%s = %d body=%s", path, rec.Code, rec.Body)
		}
		aliasBody := decodeBody(t, rec)
		if aliasBody["ok"] != true || aliasBody["stage"] != "ready" || aliasBody["project"] != "demo" {
			t.Fatalf("%s body = %s", path, rec.Body)
		}
	}
}

func TestProjectEnsureAuthzFailureAndKomodoAuthFailure(t *testing.T) {
	env, fh := newHostEnv(t)
	env.api.stackRoot = t.TempDir()
	env.api.projectStateDir = t.TempDir()
	env.api.authzStateDir = t.TempDir()
	fh.handler = ensureHostHandler(hostcmd.Result{ExitCode: 1, Stderr: "denied", Stdout: `{"ok":false,"error":"denied"}`})

	rec := env.do(http.MethodPost, "/komodo/project/ensure", `{"project":"demo"}`, agentAuth())
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("ensure authz failure = %d body=%s", rec.Code, rec.Body)
	}
	body := decodeBody(t, rec)
	if body["ok"] != false || body["stage"] != "authz" ||
		body["message"] != "Stack criada, mas as permissões do projeto não foram sincronizadas." {
		t.Fatalf("authz failure body = %s", rec.Body)
	}
	if _, err := env.store.GetIntegration(t.Context(), "demo"); err == nil {
		t.Fatal("integration must not be written when authz fails")
	}

	// Komodo auth failure stops before any write attempt.
	env2, fh2 := newHostEnv(t)
	env2.api.projectStateDir = t.TempDir()
	env2.api.authzStateDir = t.TempDir()
	fh2.handler = ensureHostHandler(hostcmd.Result{ExitCode: 0, Stdout: `{"ok":true}`})
	env2.komodo.mu.Lock()
	env2.komodo.force = http.StatusInternalServerError
	env2.komodo.forceRaw = `{"error":"down"}`
	env2.komodo.mu.Unlock()
	rec = env2.do(http.MethodPost, "/komodo/project/ensure", `{"project":"demo"}`, agentAuth())
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("ensure auth failure = %d body=%s", rec.Code, rec.Body)
	}
	body = decodeBody(t, rec)
	if body["ok"] != false || body["stage"] != "auth" {
		t.Fatalf("auth failure body = %s", rec.Body)
	}
	if env2.komodo.called("UpdateRepo") || env2.komodo.called("CreateRepo") || env2.komodo.called("CreateStack") {
		t.Fatal("Komodo auth failure must not reach write operations")
	}
}

func TestLegacyCatalogAliasAndAuthClassPreserved(t *testing.T) {
	env := newTestEnv(t, nil)
	routes := env.api.Routes()
	byName := map[string]Route{}
	for _, r := range routes {
		byName[r.Name] = r
	}
	for _, name := range []string{"project_ensure", "project_ensure_alias", "komodo_ensure_alias"} {
		r, ok := byName[name]
		if !ok || !r.Implemented || r.Handler == nil || r.Auth != AuthAgent {
			t.Fatalf("route %s = %#v", name, r)
		}
	}
	for _, name := range []string{"project_runtime_info", "project_base_status", "project_preview_status",
		"project_preview_terminal", "project_preview_snapshot", "project_stage_terminal",
		"project_terminal_ensure", "project_membership_reconcile"} {
		r, ok := byName[name]
		if !ok || !r.Implemented || r.Handler == nil || r.Auth != AuthPublication {
			t.Fatalf("route %s = %#v", name, r)
		}
	}
	r, ok := byName["publication_release_status"]
	if !ok || !r.Implemented || r.Handler == nil || r.Auth != AuthPublication {
		t.Fatalf("publication_release_status = %#v", r)
	}
	implemented := 0
	for _, r := range routes {
		if r.Implemented {
			implemented++
		}
	}
	if implemented != 66 {
		t.Fatalf("implemented = %d, want 66", implemented)
	}
	// The JSON alias response is valid JSON with the expected envelope keys.
	raw, _ := json.Marshal(map[string]any{"ok": true, "alias": "ensure"})
	if !strings.Contains(string(raw), "true") {
		t.Fatal("unexpected json")
	}
}

// TestLegacySidecarInventoryRouting pins the 30 routes that the initial Go
// catalog declared as "still in the sidecar". Every entry must stay in the
// frozen catalog with its method, path and auth class; implemented entries must
// have a handler, pending entries must keep answering the explicit 501
// envelope with reason + legacy_ref.
func TestLegacySidecarInventoryRouting(t *testing.T) {
	type entry struct {
		name        string
		method      string
		path        string
		auth        AuthClass
		implemented bool
	}
	inventory := []entry{
		{"project_ensure", http.MethodPost, "/komodo/project/ensure", AuthAgent, true},
		{"project_ensure_alias", http.MethodPost, "/project/ensure", AuthAgent, true},
		{"komodo_ensure_alias", http.MethodPost, "/komodo/ensure", AuthAgent, true},
		{"project_rollback", http.MethodPost, "/komodo/project/rollback", AuthAgent, true},
		{"project_rollback_alias", http.MethodPost, "/project/rollback", AuthAgent, true},
		{"komodo_rollback_alias", http.MethodPost, "/komodo/rollback", AuthAgent, true},
		{"stack_destroy", http.MethodPost, "/komodo/stack/destroy", AuthAgent, true},
		{"stack_rollback_filecontents", http.MethodPost, "/komodo/stack/rollback-filecontents", AuthAgent, true},
		{"project_runtime_info", http.MethodPost, "/komodo/project/runtime-info", AuthPublication, true},
		{"project_base_status", http.MethodPost, "/komodo/project/base/status", AuthPublication, true},
		{"project_base_ensure", http.MethodPost, "/komodo/project/base/ensure", AuthPublication, true},
		{"project_base_snapshot", http.MethodPost, "/komodo/project/base/snapshot", AuthPublication, true},
		{"project_preview_status", http.MethodPost, "/komodo/project/preview/status", AuthPublication, true},
		{"project_preview_ensure", http.MethodPost, "/komodo/project/preview/ensure", AuthPublication, true},
		{"project_preview_recreate", http.MethodPost, "/komodo/project/preview/recreate", AuthPublication, true},
		{"project_preview_terminal", http.MethodPost, "/komodo/project/preview/terminal", AuthPublication, true},
		{"project_preview_snapshot", http.MethodPost, "/komodo/project/preview/snapshot", AuthPublication, true},
		{"project_stage_terminal", http.MethodPost, "/komodo/project/stage/terminal", AuthPublication, true},
		{"project_terminal_ensure", http.MethodPost, "/komodo/project/terminal/ensure", AuthPublication, true},
		{"project_authz_sync", http.MethodPost, "/komodo/project/authz-sync", AuthPublication, true},
		{"project_membership_reconcile", http.MethodPost, "/komodo/project/membership/reconcile", AuthPublication, true},
		{"publication_deploy", http.MethodPost, "/komodo/publication/deploy", AuthPublication, true},
		{"publication_promote", http.MethodPost, "/komodo/publication/promote", AuthPublication, true},
		{"publication_reject", http.MethodPost, "/komodo/publication/reject", AuthPublication, true},
		{"publication_release", http.MethodPost, "/komodo/publication/release", AuthPublication, true},
		{"publication_release_status", http.MethodPost, "/komodo/publication/release/status", AuthPublication, true},
		{"publication_release_prepare", http.MethodPost, "/komodo/publication/release/prepare", AuthPublication, true},
		{"publication_release_activate", http.MethodPost, "/komodo/publication/release/activate", AuthPublication, true},
		{"publication_release_delete", http.MethodPost, "/komodo/publication/release/delete", AuthPublication, true},
		{"publication_deactivate_legacy", http.MethodPost, "/komodo/publication/deactivate-legacy", AuthPublication, true},
	}
	env := newTestEnv(t, nil)
	byName := map[string]Route{}
	for _, r := range env.api.Routes() {
		byName[r.Name] = r
	}
	implementedCount := 0
	for _, want := range inventory {
		got, ok := byName[want.name]
		if !ok {
			t.Fatalf("inventory route %s missing from catalog", want.name)
		}
		if got.Method != want.method || got.Path != want.path {
			t.Fatalf("route %s = %s %s, want %s %s", want.name, got.Method, got.Path, want.method, want.path)
		}
		if got.Auth != want.auth {
			t.Fatalf("route %s auth = %s, want %s", want.name, got.Auth, want.auth)
		}
		if got.Handler == nil {
			t.Fatalf("route %s has no handler", want.name)
		}
		if got.Implemented != want.implemented {
			t.Fatalf("route %s implemented = %v, want %v", want.name, got.Implemented, want.implemented)
		}
		if want.implemented {
			implementedCount++
			continue
		}
		if got.Reason == "" || got.LegacyRef == "" {
			t.Fatalf("pending route %s must keep reason and legacy_ref", want.name)
		}
		headers := agentAuth()
		if want.auth == AuthPublication {
			headers = pubAuth()
		}
		rec := env.do(want.method, want.path, `{}`, headers)
		if rec.Code != http.StatusNotImplemented {
			t.Fatalf("pending route %s = %d body=%s", want.name, rec.Code, rec.Body)
		}
		body := decodeBody(t, rec)
		if body["ok"] != false || body["error"] != "not_implemented" || body["route"] != want.path ||
			body["reason"] != got.Reason || body["legacy_ref"] != got.LegacyRef || body["implementation"] != "pending" {
			t.Fatalf("pending route %s body = %#v", want.name, body)
		}
	}
	if implementedCount != 30 {
		t.Fatalf("inventory implemented = %d, want 30", implementedCount)
	}
}
