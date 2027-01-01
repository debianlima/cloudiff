package api

import (
	"context"
	"net/http"
	"strings"
	"testing"
)

const deployFullFast = `"wait_after_repo_pull":0,"wait_after_repo_clone":0,` +
	`"wait_after_update_stack":0,"wait_after_stack_pull":0,"wait_after_stack_deploy":0,` +
	`"wait_for_completion":false`

func TestDeployFullRunsLegacySequence(t *testing.T) {
	env := newTestEnv(t, nil)
	rec := env.do(http.MethodPost, "/komodo/project/deploy-full",
		`{"project":"demo",`+deployFullFast+`}`, agentAuth())
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body)
	}
	body := decodeBody(t, rec)
	if body["ok"] != true || body["deploy_status"] != "completed" {
		t.Fatalf("body = %#v", body)
	}
	if body["repo_id"] != testRepoID || body["stack_id"] != testStackID {
		t.Fatalf("ids = %#v", body)
	}
	actions, _ := body["actions"].([]any)
	ops := []string{}
	for _, a := range actions {
		m, _ := a.(map[string]any)
		ops = append(ops, strVal(m["type"]))
	}
	want := []string{"PullRepo", "CloneRepo", "PullStack", "DeployStack"}
	if strings.Join(ops, ",") != strings.Join(want, ",") {
		t.Fatalf("ops = %v, want %v", ops, want)
	}
	before, _ := body["before"].(map[string]any)
	if before["repo"] == nil || before["stack"] == nil {
		t.Fatalf("before = %#v", before)
	}
	audit, _ := body["audit"].(map[string]any)
	if audit["ok"] != true {
		t.Fatalf("audit = %#v", audit)
	}
	rows, _ := env.store.ListDeployments(context.Background(), "demo", 5)
	if len(rows) != 1 || rows[0].Action != "deploy-full" || rows[0].Status != "ok" {
		t.Fatalf("rows = %#v", rows)
	}
}

func TestDeployFullAliases(t *testing.T) {
	env := newTestEnv(t, nil)
	for _, path := range []string{"/komodo/project/deploy-full", "/komodo/project/deploy_full", "/komodo/deploy-full"} {
		rec := env.do(http.MethodPost, path, `{"project":"demo",`+deployFullFast+`}`, agentAuth())
		if rec.Code != http.StatusOK {
			t.Fatalf("%s = %d body=%s", path, rec.Code, rec.Body)
		}
	}
}

func TestDeployFullRecloneWhenHashesDiffer(t *testing.T) {
	env := newTestEnv(t, nil)
	env.komodo.mu.Lock()
	env.komodo.override = func(op string, params map[string]any) (int, string) {
		if op == "GetStack" || op == "ListStacks" {
			return http.StatusOK, `{"_id":{"$oid":"` + testStackID + `"},"name":"cloudif-demo",` +
				`"info":{"state":"running","missing_files":[],"remote_errors":[],"latest_hash":"old","server_id":"srv-1"},` +
				`"config":{"repo":"cloudif/cloudif-demo","branch":"main","file_paths":["docker-compose.yml"],"reclone":false}}`
		}
		return http.StatusOK, defaultKomodoResponse(op)
	}
	env.komodo.mu.Unlock()

	rec := env.do(http.MethodPost, "/komodo/project/deploy-full", `{"project":"demo",`+deployFullFast+`}`, agentAuth())
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body)
	}
	updates := env.komodo.paramsFor("UpdateStack")
	if len(updates) != 1 {
		t.Fatalf("UpdateStack calls = %d, want 1 (repo latest_hash != stack latest_hash)", len(updates))
	}
	cfg, _ := updates[0]["config"].(map[string]any)
	if cfg["reclone"] != true {
		t.Fatalf("config = %#v", cfg)
	}
}

func TestDeployFullForceRebuildIsExplicitlyNotPorted(t *testing.T) {
	env := newTestEnv(t, nil)
	rec := env.do(http.MethodPost, "/komodo/project/deploy-full", `{"project":"demo","force_rebuild":true}`, agentAuth())
	if rec.Code != http.StatusNotImplemented {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body)
	}
	body := decodeBody(t, rec)
	if body["error"] != "not_implemented" || body["reason"] != "local_rebuild_not_ported" {
		t.Fatalf("body = %#v", body)
	}
	if env.komodo.callCount() != 0 {
		t.Fatal("force_rebuild must fail before touching Komodo")
	}
}

func TestDeployFullValidationAndLookupFailures(t *testing.T) {
	env := newTestEnv(t, nil)
	if rec := env.do(http.MethodPost, "/komodo/project/deploy-full", `{}`, agentAuth()); rec.Code != http.StatusBadRequest {
		t.Fatalf("missing project = %d body=%s", rec.Code, rec.Body)
	}

	env.komodo.mu.Lock()
	env.komodo.override = func(op string, params map[string]any) (int, string) {
		switch op {
		case "GetRepo", "ListRepos", "GetStack", "ListStacks":
			return http.StatusNotFound, `{"error":"not found"}`
		}
		return http.StatusOK, defaultKomodoResponse(op)
	}
	env.komodo.mu.Unlock()
	rec := env.do(http.MethodPost, "/komodo/project/deploy-full", `{"project":"ghost",`+deployFullFast+`}`, agentAuth())
	if rec.Code != http.StatusNotFound {
		t.Fatalf("not found = %d body=%s", rec.Code, rec.Body)
	}
	body := decodeBody(t, rec)
	if body["error"] != "repo Komodo não encontrado." || body["repo_lookup_attempts"] == nil {
		t.Fatalf("body = %#v", body)
	}
	if env.komodo.called("PullRepo") {
		t.Fatal("deploy-full must not pull a repo that was not resolved")
	}
}

func TestDeployFullPollingTimeoutIsInProgress(t *testing.T) {
	env := newTestEnv(t, nil)
	env.komodo.mu.Lock()
	env.komodo.override = func(op string, params map[string]any) (int, string) {
		switch op {
		case "GetStackActionState":
			return http.StatusOK, `{"stack":{"deploying":true}}`
		case "GetRepoActionState":
			return http.StatusOK, `{}`
		case "ListStackServices":
			return http.StatusOK, `[]`
		case "ListAllDockerContainers":
			return http.StatusOK, `[]`
		}
		return http.StatusOK, defaultKomodoResponse(op)
	}
	env.komodo.mu.Unlock()

	payload := `{"project":"demo",` + deployFullFast + `,"wait_for_completion":true,"max_wait_seconds":0,"poll_interval":1}`
	rec := env.do(http.MethodPost, "/komodo/project/deploy-full", payload, agentAuth())
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body)
	}
	body := decodeBody(t, rec)
	after, _ := body["after"].(map[string]any)
	if body["deploy_status"] != "in_progress" || body["ok"] != true || after["timeout"] != true {
		t.Fatalf("body = %#v", body)
	}
	snapshots, _ := body["poll_snapshots"].([]any)
	if len(snapshots) != 1 {
		t.Fatalf("snapshots = %#v", snapshots)
	}
}

func TestDeployFullStatusUnavailableIsNotFaked(t *testing.T) {
	env := newTestEnv(t, nil)
	calls := 0
	env.komodo.mu.Lock()
	env.komodo.override = func(op string, params map[string]any) (int, string) {
		// Resolve the repo and stack once, then Komodo dies. The handler must
		// not fabricate a deploy status from the earlier successful reads.
		calls++
		if calls <= 2 {
			return http.StatusOK, defaultKomodoResponse(op)
		}
		return http.StatusInternalServerError, `{"error":"down"}`
	}
	env.komodo.mu.Unlock()

	rec := env.do(http.MethodPost, "/komodo/project/deploy-full", `{"project":"demo",`+deployFullFast+`}`, agentAuth())
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body)
	}
	body := decodeBody(t, rec)
	if body["error"] != "komodo_unavailable" || body["deploy_status"] != nil {
		t.Fatalf("body = %#v", body)
	}
	actions, _ := body["actions"].([]any)
	if len(actions) == 0 {
		t.Fatal("actions should list what already happened before the status failure")
	}
}
