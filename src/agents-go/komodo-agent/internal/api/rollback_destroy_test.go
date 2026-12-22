package api

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"cloudiff.local/agents/komodo-agent/internal/dockerops"
	"cloudiff.local/agents/komodo-agent/internal/hostcmd"
	"cloudiff.local/agents/komodo-agent/internal/state"
)

// ---------------------------------------------------------------------------
// project/rollback (+ aliases)
// ---------------------------------------------------------------------------

func TestProjectRollbackDryRunIsSideEffectFreeAcrossAliases(t *testing.T) {
	env, _ := newHostEnv(t)
	root := t.TempDir()
	stateDir := t.TempDir()
	env.api.stackRoot = root
	env.api.projectStateDir = stateDir
	stackDir := filepath.Join(root, "cloudif-demo")
	if err := os.MkdirAll(stackDir, 0o755); err != nil {
		t.Fatal(err)
	}
	stateFile := filepath.Join(stateDir, "demo.json")
	if err := os.WriteFile(stateFile, []byte(`{"state":"present"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	for _, path := range []string{"/komodo/project/rollback", "/project/rollback", "/komodo/rollback"} {
		rec := env.do(http.MethodPost, path, `{"project_slug":"Demo","tenant":"t1"}`, agentAuth())
		if rec.Code != http.StatusOK {
			t.Fatalf("%s = %d body=%s", path, rec.Code, rec.Body)
		}
		body := decodeBody(t, rec)
		if body["ok"] != true || body["mode"] != "dry-run" || body["component"] != "komodo-agent" {
			t.Fatalf("%s body = %#v", path, body)
		}
		if body["project_slug"] != "demo" || body["repo"] != "cloudif-demo" {
			t.Fatalf("%s slug/repo = %#v", path, body)
		}
		if sqlite, ok := body["sqlite"].([]any); !ok || len(sqlite) != 0 {
			t.Fatalf("%s sqlite = %#v", path, body["sqlite"])
		}
		if body["mutated"] != false {
			t.Fatalf("%s mutated = %#v", path, body["mutated"])
		}
		status, _ := body["sqlite_status"].(map[string]any)
		if status["skipped"] != true || status["mutated"] != false {
			t.Fatalf("%s sqlite_status = %#v", path, status)
		}
		cleanup, _ := body["local_cleanup"].(map[string]any)
		if cleanup["stack_present"] != true || cleanup["state_present"] != true ||
			cleanup["stack_removed"] != false || cleanup["state_removed"] != false {
			t.Fatalf("%s local_cleanup = %#v", path, cleanup)
		}
		remote, _ := body["remote_stack_delete"].(map[string]any)
		if remote["attempted"] != false || remote["status"] != "dry_run" {
			t.Fatalf("%s remote_stack_delete = %#v", path, remote)
		}
		if _, err := os.Stat(stackDir); err != nil {
			t.Fatalf("%s removed stack dir: %v", path, err)
		}
		if _, err := os.Stat(stateFile); err != nil {
			t.Fatalf("%s removed state file: %v", path, err)
		}
	}
}

func TestProjectRollbackExecuteIsFailClosed(t *testing.T) {
	env, _ := newHostEnv(t)
	root := t.TempDir()
	stateDir := t.TempDir()
	env.api.stackRoot = root
	env.api.projectStateDir = stateDir
	stackDir := filepath.Join(root, "cloudif-demo")
	if err := os.MkdirAll(stackDir, 0o755); err != nil {
		t.Fatal(err)
	}
	stateFile := filepath.Join(stateDir, "demo.json")
	if err := os.WriteFile(stateFile, []byte(`{}`), 0o644); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name string
		body string
		code int
		err  string
	}{
		{"missing confirm", `{"project":"demo","execute":true}`, http.StatusBadRequest, "confirmacao_invalida"},
		{"wrong confirm", `{"project":"demo","mode":"execute","confirm":"ROLLBACK other"}`, http.StatusBadRequest, "confirmacao_invalida"},
		{"bool execute valid confirm", `{"project":"demo","execute":true,"confirm":"ROLLBACK demo"}`, http.StatusConflict, "legacy_sqlite_rollback_not_supported"},
		{"mode execute valid confirm", `{"project":"demo","mode":"execute","confirm":"ROLLBACK demo"}`, http.StatusConflict, "legacy_sqlite_rollback_not_supported"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := env.do(http.MethodPost, "/komodo/project/rollback", tc.body, agentAuth())
			if rec.Code != tc.code {
				t.Fatalf("code = %d want %d body=%s", rec.Code, tc.code, rec.Body)
			}
			body := decodeBody(t, rec)
			if body["ok"] != false || body["error"] != tc.err {
				t.Fatalf("body = %#v", body)
			}
			if _, err := os.Stat(stackDir); err != nil {
				t.Fatalf("execute removed stack dir: %v", err)
			}
			if _, err := os.Stat(stateFile); err != nil {
				t.Fatalf("execute removed state file: %v", err)
			}
			if tc.code == http.StatusConflict {
				if body["mode"] != "execute" || body["mutated"] != false {
					t.Fatalf("conflict body = %#v", body)
				}
				remote, _ := body["remote_stack_delete"].(map[string]any)
				if remote["attempted"] != false || remote["status"] != "refused_fail_closed" {
					t.Fatalf("remote = %#v", remote)
				}
			}
		})
	}

	for _, body := range []string{`{}`, `{"project":"!!!"}`, `{"project":"---"}`} {
		rec := env.do(http.MethodPost, "/komodo/project/rollback", body, agentAuth())
		if rec.Code != http.StatusBadRequest || decodeBody(t, rec)["error"] != "project_slug inválido" {
			t.Fatalf("slug case %s = %d body=%s", body, rec.Code, rec.Body)
		}
	}
}

// ---------------------------------------------------------------------------
// stack/rollback-filecontents
// ---------------------------------------------------------------------------

func TestStackRollbackFileContentsSuccess(t *testing.T) {
	env, _ := newHostEnv(t)
	t.Setenv("KOMODO_GIT_ACCOUNT", "")
	t.Setenv("FORGEJO_SERVICE_USER", "")
	const compose = "services:\n  web:\n    image: nginx:1.25\n"
	const opID = "cccccccccccccccccccccccc"

	var gotPath, gotQuery, gotAuth string
	env.forgejo.mu.Lock()
	env.forgejo.handler = func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotQuery, gotAuth = r.URL.Path, r.URL.RawQuery, r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"content": base64.StdEncoding.EncodeToString([]byte(compose)), "encoding": "base64",
		})
	}
	env.forgejo.mu.Unlock()

	var updateCfg map[string]any
	env.komodo.override = func(op string, params map[string]any) (int, string) {
		switch op {
		case "UpdateStack":
			updateCfg, _ = params["config"].(map[string]any)
			payload, _ := json.Marshal(map[string]any{
				"info": map[string]any{
					"deployed_contents": []any{map[string]any{"contents": compose}},
				},
			})
			return http.StatusOK, string(payload)
		case "DeployStack":
			return http.StatusOK, `{"_id":{"$oid":"` + opID + `"}}`
		case "GetUpdate":
			return http.StatusOK, `{"id":"` + opID + `","operation":"DeployStack","status":"complete","success":true,"start_ts":"2026-12-19T00:00:00Z","end_ts":"2026-12-19T00:00:01Z","logs":[]}`
		default:
			return http.StatusOK, defaultKomodoResponse(op)
		}
	}

	rec := env.do(http.MethodPost, "/komodo/stack/rollback-filecontents",
		`{"project":"demo","tenant":"t1","actor":"ops","commit":"abc1234"}`, agentAuth())
	if rec.Code != http.StatusOK {
		t.Fatalf("rollback-filecontents = %d body=%s", rec.Code, rec.Body)
	}
	body := decodeBody(t, rec)
	if body["ok"] != true || body["action"] != "rollback-filecontents" || body["mode"] != "file_contents" {
		t.Fatalf("body = %#v", body)
	}
	if body["project"] != "demo" || body["tenant"] != "t1" || body["actor"] != "ops" {
		t.Fatalf("identity = %#v", body)
	}
	if body["commit"] != "abc1234" || body["commit_short"] != "abc1234" ||
		body["stack_id"] != testStackID || body["stack_name"] != "cloudif-demo" {
		t.Fatalf("ids = %#v", body)
	}
	if body["operation_id"] != opID || body["safe_noop"] != false || body["same_content"] != true {
		t.Fatalf("operation = %#v", body)
	}
	if body["message"] != "Deploy por file_contents confirmado pelo Komodo." {
		t.Fatalf("message = %v", body["message"])
	}
	operationFinal, _ := body["operation_final"].(map[string]any)
	if operationFinal["success"] != true || operationFinal["end_ts"] == nil {
		t.Fatalf("operation_final = %#v", operationFinal)
	}
	audit, _ := body["audit"].(map[string]any)
	if audit["ok"] != true || audit["id"] == nil {
		t.Fatalf("audit = %#v", audit)
	}

	if gotPath != "/api/v1/repos/cloudif/cloudif-demo/contents/docker-compose.yml" {
		t.Fatalf("forgejo path = %q", gotPath)
	}
	if gotQuery != "ref=abc1234" || gotAuth != "token forgejo-token" {
		t.Fatalf("forgejo query=%q auth=%q", gotQuery, gotAuth)
	}
	if updateCfg["file_contents"] != compose || updateCfg["files_on_host"] != false ||
		updateCfg["server_id"] != "srv-1" || updateCfg["git_account"] != "cloudif-bot" ||
		updateCfg["webhook_enabled"] != false || updateCfg["reclone"] != false {
		t.Fatalf("UpdateStack config = %#v", updateCfg)
	}
	if paths, ok := updateCfg["file_paths"].([]any); !ok || len(paths) != 0 {
		t.Fatalf("file_paths = %#v", updateCfg["file_paths"])
	}
	deploys := env.komodo.paramsFor("DeployStack")
	if len(deploys) != 1 || deploys[0]["stack"] != testStackID {
		t.Fatalf("DeployStack params = %#v", deploys)
	}
	rows, _ := env.store.ListDeployments(context.Background(), "demo", 10)
	if len(rows) != 1 || rows[0].Action != "rollback-filecontents" || rows[0].Status != "ok" {
		t.Fatalf("audit rows = %#v", rows)
	}
}

func TestStackRollbackFileContentsValidationAndErrors(t *testing.T) {
	env, _ := newHostEnv(t)

	rec := env.do(http.MethodPost, "/komodo/stack/rollback-filecontents", `{"commit":"abc1234"}`, agentAuth())
	if rec.Code != http.StatusBadRequest || decodeBody(t, rec)["error"] != "project obrigatório" {
		t.Fatalf("missing project = %d body=%s", rec.Code, rec.Body)
	}
	rec = env.do(http.MethodPost, "/komodo/stack/rollback-filecontents", `{"project":"demo","commit":"abc"}`, agentAuth())
	if rec.Code != http.StatusBadRequest || decodeBody(t, rec)["error"] != "commit obrigatório" {
		t.Fatalf("short commit = %d body=%s", rec.Code, rec.Body)
	}
	if env.komodo.callCount() != 0 {
		t.Fatalf("validation must not call Komodo: %v", env.komodo.callCount())
	}

	// Compose not found: 3 filenames x 3 retryable attempts.
	calls := 0
	env.forgejo.mu.Lock()
	env.forgejo.handler = func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"not found"}`))
	}
	env.forgejo.mu.Unlock()
	rec = env.do(http.MethodPost, "/komodo/stack/rollback-filecontents",
		`{"project":"demo","commit":"abc1234"}`, agentAuth())
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("compose missing = %d body=%s", rec.Code, rec.Body)
	}
	body := decodeBody(t, rec)
	compose, _ := body["compose"].(map[string]any)
	if body["ok"] != false || compose["error"] != "compose_not_found" {
		t.Fatalf("body = %#v", body)
	}
	if attempts, _ := compose["attempts"].([]any); len(attempts) != 9 || calls != 9 {
		t.Fatalf("attempts=%#v calls=%d", compose["attempts"], calls)
	}

	// Stack not found after a valid compose read.
	env.forgejo.mu.Lock()
	env.forgejo.handler = func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"content": base64.StdEncoding.EncodeToString([]byte("services: {}")), "encoding": "base64",
		})
	}
	env.forgejo.mu.Unlock()
	env.komodo.override = func(op string, params map[string]any) (int, string) {
		if op == "ListStacks" {
			return http.StatusOK, `[]`
		}
		return http.StatusOK, defaultKomodoResponse(op)
	}
	rec = env.do(http.MethodPost, "/komodo/stack/rollback-filecontents",
		`{"project":"demo","commit":"abc1234"}`, agentAuth())
	if rec.Code != http.StatusNotFound {
		t.Fatalf("stack missing = %d body=%s", rec.Code, rec.Body)
	}
	body = decodeBody(t, rec)
	locate, _ := body["locate"].(map[string]any)
	if locate["error"] != "stack_not_found" {
		t.Fatalf("locate = %#v", locate)
	}
}

func TestStackRollbackFileContentsSafeNoopAndUnconfirmed(t *testing.T) {
	env, _ := newHostEnv(t)
	const compose = "services:\n  web:\n    image: nginx\n"
	const opID = "eeeeeeeeeeeeeeeeeeeeeeee"
	env.forgejo.mu.Lock()
	env.forgejo.handler = func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"content": base64.StdEncoding.EncodeToString([]byte(compose)), "encoding": "base64",
		})
	}
	env.forgejo.mu.Unlock()

	logs := []any{}
	env.komodo.override = func(op string, params map[string]any) (int, string) {
		switch op {
		case "UpdateStack":
			payload, _ := json.Marshal(map[string]any{
				"info": map[string]any{
					"deployed_contents": []any{map[string]any{"contents": compose}},
				},
			})
			return http.StatusOK, string(payload)
		case "DeployStack":
			return http.StatusOK, `{"_id":{"$oid":"` + opID + `"}}`
		case "GetUpdate":
			payload, _ := json.Marshal(map[string]any{
				"id": opID, "operation": "DeployStack", "status": "failed", "success": false,
				"logs": logs,
			})
			return http.StatusOK, string(payload)
		default:
			return http.StatusOK, defaultKomodoResponse(op)
		}
	}

	logs = []any{map[string]any{"stage": "Compose Pull", "stderr": "Error response from daemon: 429 Too Many Requests"}}
	rec := env.do(http.MethodPost, "/komodo/stack/rollback-filecontents",
		`{"project":"demo","commit":"abc1234"}`, agentAuth())
	if rec.Code != http.StatusOK {
		t.Fatalf("safe noop = %d body=%s", rec.Code, rec.Body)
	}
	body := decodeBody(t, rec)
	if body["ok"] != true || body["safe_noop"] != true || body["same_content"] != true || body["rate_limited_pull"] != true {
		t.Fatalf("safe noop body = %#v", body)
	}
	if body["message"] != "Conteúdo já implantado; pull limitado por 429 tratado como no-op seguro." {
		t.Fatalf("message = %v", body["message"])
	}

	logs = []any{map[string]any{"stage": "Compose Pull", "stderr": "boom"}}
	rec = env.do(http.MethodPost, "/komodo/stack/rollback-filecontents",
		`{"project":"demo","commit":"abc1234"}`, agentAuth())
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("unconfirmed = %d body=%s", rec.Code, rec.Body)
	}
	body = decodeBody(t, rec)
	if body["ok"] != false || body["safe_noop"] != false || body["rate_limited_pull"] != false {
		t.Fatalf("unconfirmed body = %#v", body)
	}
	if body["message"] != "Deploy por file_contents não foi confirmado pelo Komodo." {
		t.Fatalf("message = %v", body["message"])
	}
}

// ---------------------------------------------------------------------------
// stack/destroy
// ---------------------------------------------------------------------------

func emptyDockerHost() func(name string, args []string, stdin string) hostcmd.Result {
	return func(name string, args []string, stdin string) hostcmd.Result {
		if name != "docker" || len(args) == 0 {
			return hostcmd.Result{ExitCode: 1}
		}
		switch args[0] {
		case "ps", "images":
			return hostcmd.Result{ExitCode: 0}
		}
		return hostcmd.Result{ExitCode: 1}
	}
}

func TestStackDestroyWithIntegration(t *testing.T) {
	env, fh := newHostEnv(t)
	seedDemoIntegration(env)
	fh.handler = emptyDockerHost()
	ctx := context.Background()
	if err := env.store.UpsertProjectBaseState(ctx, state.ProjectBaseState{Project: "demo", PublicNumber: 7}); err != nil {
		t.Fatal(err)
	}
	const opID = "dddddddddddddddddddddddd"
	var mu sync.Mutex
	deleted := false
	repoDeleted := false
	env.komodo.override = func(op string, params map[string]any) (int, string) {
		mu.Lock()
		defer mu.Unlock()
		switch op {
		case "ListStacks":
			if deleted {
				return http.StatusOK, `[]`
			}
			return http.StatusOK, `[{"_id":{"$oid":"` + testStackID + `"},"name":"cloudif-demo","info":{"server_id":"srv-1"}}]`
		case "DestroyStack":
			return http.StatusOK, `{"_id":{"$oid":"` + opID + `"}}`
		case "GetUpdate":
			return http.StatusOK, `{"id":"` + opID + `","status":"complete","success":true,"end_ts":"2026-12-19T00:00:00Z","logs":[]}`
		case "DeleteStack":
			deleted = true
			return http.StatusOK, `{"ok":true}`
		case "ListRepos":
			if repoDeleted {
				return http.StatusOK, `[]`
			}
			return http.StatusOK, `[{"_id":{"$oid":"` + testRepoID + `"},"name":"cloudif-demo"}]`
		case "DeleteRepo":
			repoDeleted = true
			return http.StatusOK, `{"ok":true}`
		case "ListTerminals", "ListBuilds":
			return http.StatusOK, `[]`
		default:
			return http.StatusOK, defaultKomodoResponse(op)
		}
	}

	rec := env.do(http.MethodPost, "/komodo/stack/destroy",
		`{"project":"demo","tenant":"t1","actor":"ops","public_number":7}`, agentAuth())
	if rec.Code != http.StatusOK {
		t.Fatalf("destroy = %d body=%s", rec.Code, rec.Body)
	}
	body := decodeBody(t, rec)
	if body["ok"] != true || body["action"] != "destroy" || body["message"] != "Stack destruída e ausência confirmada." {
		t.Fatalf("body = %#v", body)
	}
	if body["stack_id"] != testStackID || body["stack_name"] != "cloudif-demo" {
		t.Fatalf("stack = %#v", body)
	}
	if body["operation_id"] != opID || body["verified_absent"] != true || body["repo_verified_absent"] != true {
		t.Fatalf("verification = %#v", body)
	}
	deleteStack, _ := body["delete_stack"].(map[string]any)
	if deleteStack["ok"] != true {
		t.Fatalf("delete_stack = %#v", deleteStack)
	}
	absence, _ := body["absence_check"].(map[string]any)
	if absence["ok"] != true || absence["found"] != nil {
		t.Fatalf("absence_check = %#v", absence)
	}
	cleanup, _ := body["container_cleanup"].(map[string]any)
	if cleanup["ok"] != true {
		t.Fatalf("container_cleanup = %#v", cleanup)
	}
	derived, _ := body["derived_cleanup"].(map[string]any)
	if derived["ok"] != true {
		t.Fatalf("derived_cleanup = %#v", derived)
	}
	audit, _ := body["audit"].(map[string]any)
	if audit["ok"] != true || audit["id"] == nil {
		t.Fatalf("audit = %#v", audit)
	}
	if !env.komodo.called("DestroyStack") || !env.komodo.called("DeleteStack") || !env.komodo.called("DeleteRepo") {
		t.Fatalf("missing Komodo calls: %#v", env.komodo.calls)
	}
	if _, err := env.store.GetProjectBaseState(ctx, "demo"); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("project_base_state should be deleted via Store 0003, err=%v", err)
	}
}

func TestStackDestroyWithoutIntegrationRemovesApplicableContainersOnly(t *testing.T) {
	env, fh := newHostEnv(t)
	ctx := context.Background()
	if err := env.store.UpsertProjectBaseState(ctx, state.ProjectBaseState{Project: "demo"}); err != nil {
		t.Fatal(err)
	}
	const appID = "111111111111"
	const dbID = "222222222222"
	fh.handler = func(name string, args []string, stdin string) hostcmd.Result {
		if name != "docker" || len(args) == 0 {
			return hostcmd.Result{ExitCode: 1}
		}
		switch args[0] {
		case "ps":
			out := appID + "\n" + dbID
			if len(env.dockerOps.Calls()) > 0 {
				out = dbID
			}
			return hostcmd.Result{ExitCode: 0, Stdout: out}
		case "inspect":
			id := args[len(args)-1]
			if id == appID {
				return hostcmd.Result{ExitCode: 0, Stdout: `[{"Id":"` + appID + `","Name":"/cloudif-demo-web-1","Config":{"Labels":{"cloudif.project":"demo","com.docker.compose.service":"web"}}}]`}
			}
			return hostcmd.Result{ExitCode: 0, Stdout: `[{"Id":"` + dbID + `","Name":"/cloudif-demo-db-1","Config":{"Labels":{"cloudif.project":"demo","com.docker.compose.service":"postgres"}}}]`}
		case "images":
			return hostcmd.Result{ExitCode: 0}
		}
		return hostcmd.Result{ExitCode: 1}
	}
	env.dockerOps.SeedContainer(dockerops.ContainerInspect{ID: appID, Name: "/cloudif-demo-web-1"})
	env.dockerOps.SeedContainer(dockerops.ContainerInspect{ID: dbID, Name: "/cloudif-demo-db-1"})
	env.komodo.override = func(op string, params map[string]any) (int, string) {
		if op == "ListStacks" || op == "ListTerminals" || op == "ListBuilds" {
			return http.StatusOK, `[]`
		}
		return http.StatusOK, defaultKomodoResponse(op)
	}

	rec := env.do(http.MethodPost, "/komodo/stack/destroy", `{"project":"demo","tenant":"t1"}`, agentAuth())
	if rec.Code != http.StatusOK {
		t.Fatalf("destroy absent = %d body=%s", rec.Code, rec.Body)
	}
	body := decodeBody(t, rec)
	if body["ok"] != true || body["stage"] != "integration" || body["idempotent_absent"] != true {
		t.Fatalf("body = %#v", body)
	}
	if body["message"] != "Projeto já ausente do Komodo; containers de aplicação verificados." {
		t.Fatalf("message = %v", body["message"])
	}
	cleanup, _ := body["container_cleanup"].(map[string]any)
	if cleanup["ok"] != true {
		t.Fatalf("container_cleanup = %#v", cleanup)
	}
	removed, _ := cleanup["removed"].([]any)
	if len(removed) != 1 || removed[0] != "cloudif-demo-web-1" {
		t.Fatalf("removed = %#v", removed)
	}
	preserved, _ := cleanup["preserved_database"].([]any)
	if len(preserved) != 1 || preserved[0] != "cloudif-demo-db-1" {
		t.Fatalf("preserved_database = %#v", preserved)
	}
	if remaining, _ := cleanup["remaining_application"].([]any); len(remaining) != 0 {
		t.Fatalf("remaining_application = %#v", remaining)
	}
	calls := env.dockerOps.Calls()
	if len(calls) != 1 || calls[0].Op != dockerops.OpRemove {
		t.Fatalf("dockerops calls = %#v", calls)
	}
	wantArgv := []string{"docker", "rm", "--force", "cloudif-demo-web-1"}
	if strings.Join(calls[0].Argv, " ") != strings.Join(wantArgv, " ") {
		t.Fatalf("argv = %#v want %#v", calls[0].Argv, wantArgv)
	}
	derived, _ := body["derived_cleanup"].(map[string]any)
	if derived["ok"] != true {
		t.Fatalf("derived_cleanup = %#v", derived)
	}
	if _, err := env.store.GetProjectBaseState(ctx, "demo"); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("project_base_state should be deleted, err=%v", err)
	}
}

func TestStackDestroyIdempotentAlreadyAbsent(t *testing.T) {
	env, fh := newHostEnv(t)
	seedDemoIntegration(env)
	fh.handler = emptyDockerHost()
	env.komodo.override = func(op string, params map[string]any) (int, string) {
		switch op {
		case "ListStacks":
			return http.StatusOK, `[]`
		case "ListRepos":
			return http.StatusOK, `[]`
		case "ListTerminals", "ListBuilds":
			return http.StatusOK, `[]`
		case "DestroyStack":
			return http.StatusBadRequest, `{"ok":false,"error":"Did not find any Stack matching name"}`
		case "DeleteRepo":
			return http.StatusOK, `{"ok":true}`
		default:
			return http.StatusOK, defaultKomodoResponse(op)
		}
	}
	rec := env.do(http.MethodPost, "/komodo/stack/destroy", `{"project":"demo"}`, agentAuth())
	if rec.Code != http.StatusOK {
		t.Fatalf("idempotent destroy = %d body=%s", rec.Code, rec.Body)
	}
	body := decodeBody(t, rec)
	if body["ok"] != true || body["operation_id"] != "" || body["verified_absent"] != true {
		t.Fatalf("body = %#v", body)
	}
	attempts, _ := body["attempts"].([]any)
	if len(attempts) != 1 {
		t.Fatalf("attempts = %#v", attempts)
	}
	first, _ := attempts[0].(map[string]any)
	if first["idempotent_absent"] != true {
		t.Fatalf("attempt = %#v", first)
	}
	deleteStack, _ := body["delete_stack"].(map[string]any)
	if deleteStack["ok"] != true || deleteStack["idempotent_absent"] != true {
		t.Fatalf("delete_stack = %#v", deleteStack)
	}
	if env.komodo.called("DeleteStack") {
		t.Fatal("DeleteStack must not be called on the already-absent path")
	}
	if env.komodo.called("GetUpdate") || env.komodo.called("ListUpdates") {
		t.Fatal("operation poll must not run without an operation id")
	}
}

func TestStackDestroyFailureIsExplicitAndAudited(t *testing.T) {
	env, fh := newHostEnv(t)
	seedDemoIntegration(env)
	fh.handler = emptyDockerHost()
	env.komodo.override = func(op string, params map[string]any) (int, string) {
		switch op {
		case "DestroyStack":
			return http.StatusInternalServerError, `{"ok":false,"error":"boom"}`
		case "ListStacks":
			return http.StatusOK, `[{"_id":{"$oid":"` + testStackID + `"},"name":"cloudif-demo","info":{"server_id":"srv-1"}}]`
		case "ListRepos":
			return http.StatusOK, `[{"_id":{"$oid":"` + testRepoID + `"},"name":"cloudif-demo"}]`
		case "ListTerminals", "ListBuilds":
			return http.StatusOK, `[]`
		default:
			return http.StatusOK, defaultKomodoResponse(op)
		}
	}
	rec := env.do(http.MethodPost, "/komodo/stack/destroy", `{"project":"demo"}`, agentAuth())
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("failed destroy = %d body=%s", rec.Code, rec.Body)
	}
	body := decodeBody(t, rec)
	if body["ok"] != false || body["message"] != "Ação não concluída ou ausência da stack não confirmada." {
		t.Fatalf("body = %#v", body)
	}
	attempts, _ := body["attempts"].([]any)
	if len(attempts) != 4 {
		t.Fatalf("attempts = %d want 4", len(attempts))
	}
	cleanup, _ := body["container_cleanup"].(map[string]any)
	if cleanup["ok"] != false || cleanup["skipped"] != true {
		t.Fatalf("container_cleanup = %#v", cleanup)
	}
	audit, _ := body["audit"].(map[string]any)
	if audit["ok"] != true {
		t.Fatalf("audit = %#v", audit)
	}
	rows, _ := env.store.ListDeployments(context.Background(), "demo", 10)
	if len(rows) != 1 || rows[0].Action != "destroy" || rows[0].Status != "failed" {
		t.Fatalf("audit rows = %#v", rows)
	}
}

func TestDerivedCleanupDestroysPublicationResourcesAndBaseState(t *testing.T) {
	env, fh := newHostEnv(t)
	ctx := context.Background()
	root := t.TempDir()
	pubs := filepath.Join(t.TempDir(), "publications")
	secrets := filepath.Join(t.TempDir(), "publication-secrets")
	env.api.stackRoot = root
	env.api.publicationsRoot = pubs
	env.api.publicationSecretsRoot = secrets
	for _, dir := range []string{
		filepath.Join(root, "cloudif-p7-d2"),
		filepath.Join(pubs, "p7"),
		filepath.Join(secrets, "p7"),
	} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := env.store.UpsertProjectBaseState(ctx, state.ProjectBaseState{Project: "demo", PublicNumber: 7}); err != nil {
		t.Fatal(err)
	}
	const pubStackID = "ffffffffffffffffffffffff"
	var mu sync.Mutex
	deletedStack := false
	terminalDeleted := false
	buildDeleted := false
	imageRemoved := []string{}
	fh.handler = func(name string, args []string, stdin string) hostcmd.Result {
		if name != "docker" || len(args) == 0 {
			return hostcmd.Result{ExitCode: 1}
		}
		switch args[0] {
		case "ps":
			return hostcmd.Result{ExitCode: 0, Stdout: "cid1\n"}
		case "inspect":
			return hostcmd.Result{ExitCode: 0, Stdout: `[{"Id":"cid1","Name":"/cloudif-p7-d2-web","Config":{"Labels":{"cloudif.project":"demo","com.docker.compose.project.config_files":"` + filepath.ToSlash(filepath.Join(root, "cloudif-demo", ".cloudif", "docker-compose.yml")) + `"}}}]`}
		case "images":
			return hostcmd.Result{ExitCode: 0, Stdout: "cloudif/publication-p7-d2-web:latest\ncloudif/project-7:base-r1\ncloudif/base:r2\n"}
		case "image":
			if len(args) >= 4 && args[1] == "rm" {
				mu.Lock()
				imageRemoved = append(imageRemoved, args[3])
				mu.Unlock()
				return hostcmd.Result{ExitCode: 0}
			}
			return hostcmd.Result{ExitCode: 1}
		}
		return hostcmd.Result{ExitCode: 1}
	}
	env.komodo.override = func(op string, params map[string]any) (int, string) {
		mu.Lock()
		defer mu.Unlock()
		switch op {
		case "ListStacks":
			base := `{"_id":{"$oid":"` + testStackID + `"},"name":"cloudif-demo"}`
			if deletedStack {
				return http.StatusOK, `[` + base + `]`
			}
			pub := `{"_id":{"$oid":"` + pubStackID + `"},"name":"cloudif-p7-d2"}`
			return http.StatusOK, `[` + base + `,` + pub + `]`
		case "ListTerminals":
			other := `{"name":"other-term","target":{"type":"Stack","params":{"stack":"other"}}}`
			if terminalDeleted {
				return http.StatusOK, `[` + other + `]`
			}
			return http.StatusOK, `[` + other + `,{"name":"cloudif-demo-sh","target":{"type":"Stack","params":{"stack":{"$oid":"` + testStackID + `"}}}}]`
		case "DeleteTerminal":
			terminalDeleted = true
			return http.StatusOK, `{"ok":true}`
		case "DestroyStack":
			return http.StatusOK, `{"ok":true}`
		case "DeleteStack":
			deletedStack = true
			return http.StatusOK, `{"ok":true}`
		case "ListBuilds":
			if buildDeleted {
				return http.StatusOK, `[]`
			}
			return http.StatusOK, `[{"_id":{"$oid":"999999999999999999999999"},"name":"cloudif-demo-build","config":{"repo":"cloudif/cloudif-demo","image_name":"cloudif/project-7:base-r1"}}]`
		case "DeleteBuild":
			buildDeleted = true
			return http.StatusOK, `{"ok":true}`
		default:
			return http.StatusOK, defaultKomodoResponse(op)
		}
	}

	derived := env.api.deleteRelatedResources(ctx, "demo", float64(7), "t1")
	if derived["ok"] != true {
		t.Fatalf("derived = %#v", derived)
	}
	nums, _ := derived["public_numbers"].([]any)
	if len(nums) != 1 || nums[0] != "7" {
		t.Fatalf("public_numbers = %#v", nums)
	}
	pubSec, _ := derived["publication_stacks"].(map[string]any)
	if pubSec["destroyed"].([]any)[0] != "cloudif-p7-d2" || pubSec["deleted"].([]any)[0] != "cloudif-p7-d2" {
		t.Fatalf("publication_stacks = %#v", pubSec)
	}
	termSec, _ := derived["terminals"].(map[string]any)
	if matched := termSec["matched"].([]any); len(matched) != 1 || matched[0] != "cloudif-demo-sh" {
		t.Fatalf("terminals = %#v", termSec)
	}
	buildSec, _ := derived["builds"].(map[string]any)
	if matched := buildSec["matched"].([]any); len(matched) != 1 || matched[0] != "cloudif-demo-build" {
		t.Fatalf("builds = %#v", buildSec)
	}
	imgSec, _ := derived["images"].(map[string]any)
	matchedImgs := imgSec["matched"].([]any)
	if len(matchedImgs) != 2 {
		t.Fatalf("images = %#v", imgSec)
	}
	for _, raw := range matchedImgs {
		if raw == "cloudif/base:r2" {
			t.Fatalf("shared runtime image must not be matched: %#v", matchedImgs)
		}
	}
	if len(imageRemoved) != 2 {
		t.Fatalf("imageRemoved = %#v", imageRemoved)
	}
	pathSec, _ := derived["paths"].(map[string]any)
	deletedPaths := pathSec["deleted"].([]any)
	if len(deletedPaths) != 3 {
		t.Fatalf("paths = %#v", pathSec)
	}
	for _, dir := range []string{filepath.Join(root, "cloudif-p7-d2"), filepath.Join(pubs, "p7"), filepath.Join(secrets, "p7")} {
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Fatalf("%s still exists: %v", dir, err)
		}
	}
	baseCleanup, _ := derived["project_base_cleanup"].(map[string]any)
	if baseCleanup["ok"] != true {
		t.Fatalf("project_base_cleanup = %#v", baseCleanup)
	}
	if _, err := env.store.GetProjectBaseState(ctx, "demo"); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("base state should be deleted, err=%v", err)
	}
}
