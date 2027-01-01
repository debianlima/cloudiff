package agent

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"cloudiff.local/agents/forja-agent/internal/config"
	"cloudiff.local/agents/forja-agent/internal/fileops"
	"cloudiff.local/agents/forja-agent/internal/forgejo"
	"cloudiff.local/agents/forja-agent/internal/komodo"
)

func b64(value string) string { return base64.StdEncoding.EncodeToString([]byte(value)) }

func commitPayload(slug, path, content string) map[string]any {
	return map[string]any{
		"project_slug": slug, "owner": "cloudif", "repo": "cloudif-" + slug,
		"repo_path": "cloudif/cloudif-" + slug, "path": path, "branch": "main",
		"content_b64": b64(content), "source": "project-source-reconcile",
	}
}

func TestFileCommitCreatesNewFile(t *testing.T) {
	env := newTestEnv(t)
	seedProject(t, env.store, "demo")
	var created []string
	env.forgejo.fileFn = func(context.Context, string, string, string, string) (forgejo.File, int, error) {
		return forgejo.File{Exists: false, Status: 404}, 404, nil
	}
	env.forgejo.createFileFn = func(_ context.Context, owner, repo, path, branch string, content []byte, message string) (map[string]any, int, error) {
		created = append(created, strings.Join([]string{owner, repo, path, branch, string(content), message}, "|"))
		return map[string]any{"commit": map[string]any{"sha": "c0ffee1"}}, 201, nil
	}

	status, body := env.service.FileCommit(context.Background(), commitPayload("demo", "site/index.html", "hello"))
	if status != http.StatusOK {
		t.Fatalf("status = %d body = %v", status, body)
	}
	payload := body.(map[string]any)
	if payload["ok"] != true || payload["event_id"] != int64(1) {
		t.Fatalf("body = %v", payload)
	}
	if payload["commit_sha"] != "c0ffee1" || payload["repo_path"] != "cloudif/cloudif-demo" {
		t.Fatalf("body = %v", payload)
	}
	if payload["forgejo_status"] != 201 {
		t.Fatalf("forgejo_status = %v", payload["forgejo_status"])
	}
	want := "cloudif|cloudif-demo|site/index.html|main|hello|CloudIF: update site/index.html"
	if len(created) != 1 || created[0] != want {
		t.Fatalf("created = %v; want %q", created, want)
	}

	events, err := env.fileops.History("demo", "site/index.html", 10)
	if err != nil || len(events) != 1 {
		t.Fatalf("events = %+v err = %v", events, err)
	}
	event := events[0]
	if event.Action != "create" || event.Status != "committed" || event.Source != "project-source-reconcile" {
		t.Fatalf("event = %+v", event)
	}
	if _, present, _ := event.Before(); present {
		t.Fatal("create must not record a before-image")
	}
	after, present, _ := event.After()
	if !present || string(after) != "hello" {
		t.Fatalf("after = %q present = %v", after, present)
	}
	if event.AfterSHA256 == "" || event.AfterSHA256 == event.BeforeSHA256 {
		t.Fatalf("digests = %q / %q", event.BeforeSHA256, event.AfterSHA256)
	}
}

func TestFileCommitUpdatesExistingFileWithBlobSHA(t *testing.T) {
	env := newTestEnv(t)
	seedProject(t, env.store, "demo")
	env.forgejo.fileFn = func(context.Context, string, string, string, string) (forgejo.File, int, error) {
		return forgejo.File{Exists: true, Status: 200, SHA: "blob-sha", Content: "old", Bytes: []byte("old")}, 200, nil
	}
	var sha string
	env.forgejo.putFileBytesFn = func(_ context.Context, owner, repo, path, branch string, content []byte, message, gotSHA string) (map[string]any, int, error) {
		sha = gotSHA
		return map[string]any{"commit": map[string]any{"sha": "new-commit"}}, 200, nil
	}

	status, body := env.service.FileCommit(context.Background(), commitPayload("demo", "site/index.html", "new"))
	if status != http.StatusOK {
		t.Fatalf("status = %d body = %v", status, body)
	}
	if sha != "blob-sha" {
		t.Fatalf("update sha = %q; want the current blob sha", sha)
	}
	payload := body.(map[string]any)
	if payload["commit_sha"] != "new-commit" {
		t.Fatalf("body = %v", payload)
	}
	events, _ := env.fileops.History("demo", "site/index.html", 10)
	if len(events) != 1 || events[0].Action != "update" {
		t.Fatalf("events = %+v", events)
	}
	if before, present, _ := events[0].Before(); !present || string(before) != "old" {
		t.Fatalf("before = %q present=%v", before, present)
	}
}

func TestFileCommitCreateConflictFallsBackToUpdate(t *testing.T) {
	env := newTestEnv(t)
	seedProject(t, env.store, "demo")
	reads := 0
	env.forgejo.fileFn = func(context.Context, string, string, string, string) (forgejo.File, int, error) {
		reads++
		if reads == 1 {
			return forgejo.File{Exists: false, Status: 404}, 404, nil
		}
		return forgejo.File{Exists: true, Status: 200, SHA: "late-sha"}, 200, nil
	}
	env.forgejo.createFileFn = func(context.Context, string, string, string, string, []byte, string) (map[string]any, int, error) {
		return map[string]any{"message": "already exists"}, 409, nil
	}
	env.forgejo.putFileBytesFn = func(_ context.Context, _, _, _, _ string, _ []byte, _, sha string) (map[string]any, int, error) {
		if sha != "late-sha" {
			t.Fatalf("fallback sha = %q", sha)
		}
		return map[string]any{"commit": map[string]any{"sha": "fallback-commit"}}, 200, nil
	}

	status, body := env.service.FileCommit(context.Background(), commitPayload("demo", "site/index.html", "x"))
	if status != http.StatusOK {
		t.Fatalf("status = %d body = %v", status, body)
	}
	if body.(map[string]any)["commit_sha"] != "fallback-commit" {
		t.Fatalf("body = %v", body)
	}
}

func TestFileCommitValidationAndUpstreamErrors(t *testing.T) {
	env := newTestEnv(t)
	seedProject(t, env.store, "demo")

	status, body := env.service.FileCommit(context.Background(), map[string]any{
		"project_slug": "demo", "path": "site/index.html", "content_b64": "!!!not-base64!!!",
	})
	if status != http.StatusBadRequest || body.(map[string]any)["error"] != "content_b64 inválido" {
		t.Fatalf("status = %d body = %v", status, body)
	}

	status, body = env.service.FileCommit(context.Background(), map[string]any{
		"project_slug": "../", "path": "site/index.html", "content": "x",
	})
	if status != http.StatusBadRequest {
		t.Fatalf("invalid slug status = %d body = %v", status, body)
	}

	status, body = env.service.FileCommit(context.Background(), map[string]any{
		"project_slug": "demo", "path": "site/index.html", "content": "x",
	})
	if status != http.StatusUnprocessableEntity || body.(map[string]any)["error"] != "repo_owner_required" {
		t.Fatalf("missing owner status = %d body = %v", status, body)
	}

	env.forgejo.fileFn = func(context.Context, string, string, string, string) (forgejo.File, int, error) {
		return forgejo.File{Status: 0}, 0, errors.New("dial tcp: connection refused")
	}
	status, body = env.service.FileCommit(context.Background(), commitPayload("demo", "site/index.html", "x"))
	if status != http.StatusBadGateway || body.(map[string]any)["error"] != "erro_lendo_arquivo" {
		t.Fatalf("transport status = %d body = %v", status, body)
	}

	env.forgejo.fileFn = func(context.Context, string, string, string, string) (forgejo.File, int, error) {
		return forgejo.File{Status: 503}, 503, nil
	}
	status, body = env.service.FileCommit(context.Background(), commitPayload("demo", "site/index.html", "x"))
	if status != http.StatusBadGateway {
		t.Fatalf("upstream status = %d body = %v", status, body)
	}
}

func TestFileCommitWriteFailureReturns502AndRecordsFailedEvent(t *testing.T) {
	env := newTestEnv(t)
	seedProject(t, env.store, "demo")
	env.forgejo.fileFn = func(context.Context, string, string, string, string) (forgejo.File, int, error) {
		return forgejo.File{Status: 404}, 404, nil
	}
	env.forgejo.createFileFn = func(context.Context, string, string, string, string, []byte, string) (map[string]any, int, error) {
		return map[string]any{"message": "denied"}, 403, nil
	}
	status, body := env.service.FileCommit(context.Background(), commitPayload("demo", "site/index.html", "x"))
	if status != http.StatusBadGateway || body.(map[string]any)["ok"] != false {
		t.Fatalf("status = %d body = %v", status, body)
	}
	events, _ := env.fileops.History("demo", "site/index.html", 10)
	if len(events) != 1 || events[0].Status != "failed" {
		t.Fatalf("events = %+v", events)
	}
	if events[0].ForgejoStatusSet != 403 {
		t.Fatalf("forgejo status = %d", events[0].ForgejoStatusSet)
	}
}

func TestFileCommitIsIdempotentByKey(t *testing.T) {
	env := newTestEnv(t)
	seedProject(t, env.store, "demo")
	calls := 0
	env.forgejo.fileFn = func(context.Context, string, string, string, string) (forgejo.File, int, error) {
		return forgejo.File{Status: 404}, 404, nil
	}
	env.forgejo.createFileFn = func(context.Context, string, string, string, string, []byte, string) (map[string]any, int, error) {
		calls++
		return map[string]any{"commit": map[string]any{"sha": "c1"}}, 201, nil
	}
	payload := commitPayload("demo", "site/index.html", "same")
	payload["idempotency_key"] = "req-1"

	status, body := env.service.FileCommit(context.Background(), payload)
	if status != http.StatusOK || calls != 1 {
		t.Fatalf("first status = %d calls = %d body = %v", status, calls, body)
	}
	status, body = env.service.FileCommit(context.Background(), payload)
	if status != http.StatusOK || calls != 1 {
		t.Fatalf("replay status = %d calls = %d body = %v", status, calls, body)
	}
	if body.(map[string]any)["idempotent"] != true {
		t.Fatalf("replay body = %v", body)
	}

	other := commitPayload("demo", "site/index.html", "different")
	other["idempotency_key"] = "req-1"
	status, body = env.service.FileCommit(context.Background(), other)
	if status != http.StatusConflict || body.(map[string]any)["error"] != "idempotency_key_reused" {
		t.Fatalf("reuse status = %d body = %v", status, body)
	}
}

func TestFileCommitExpectedBeforeDigest(t *testing.T) {
	env := newTestEnv(t)
	seedProject(t, env.store, "demo")
	env.forgejo.fileFn = func(context.Context, string, string, string, string) (forgejo.File, int, error) {
		return forgejo.File{Exists: true, Status: 200, SHA: "s", Bytes: []byte("current")}, 200, nil
	}
	payload := commitPayload("demo", "site/index.html", "next")
	payload["expected_before_sha256"] = strings.Repeat("0", 64)
	status, body := env.service.FileCommit(context.Background(), payload)
	if status != http.StatusConflict || body.(map[string]any)["error"] != "hash_mismatch" {
		t.Fatalf("status = %d body = %v", status, body)
	}
	if body.(map[string]any)["actual_sha256"] == "" {
		t.Fatalf("missing actual digest: %v", body)
	}
}

func TestFileHistory(t *testing.T) {
	env := newTestEnv(t)
	seedProject(t, env.store, "demo")
	env.forgejo.fileFn = func(context.Context, string, string, string, string) (forgejo.File, int, error) {
		return forgejo.File{Status: 404}, 404, nil
	}
	env.forgejo.createFileFn = func(context.Context, string, string, string, string, []byte, string) (map[string]any, int, error) {
		return map[string]any{"commit": map[string]any{"sha": "c"}}, 201, nil
	}
	for _, path := range []string{"site/a.html", "site/a.html", "site/b.html"} {
		if status, body := env.service.FileCommit(context.Background(), commitPayload("demo", path, "x")); status != http.StatusOK {
			t.Fatalf("seed commit failed: %d %v", status, body)
		}
	}

	status, body := env.service.FileHistory(context.Background(), url.Values{"project_slug": {"demo"}, "path": {"site/a.html"}})
	if status != http.StatusOK {
		t.Fatalf("status = %d body = %v", status, body)
	}
	payload := body.(map[string]any)
	if payload["ok"] != true || payload["project_slug"] != "demo" || payload["path"] != "site/a.html" {
		t.Fatalf("body = %v", payload)
	}
	events := payload["events"].([]any)
	if len(events) != 2 {
		t.Fatalf("events = %v", events)
	}
	first := events[0].(map[string]any)
	if first["id"] != int64(2) {
		t.Fatalf("newest first violated: %v", first)
	}
	for _, key := range []string{"id", "ts", "project_slug", "repo", "branch", "path", "action", "status", "commit_sha", "before_sha256", "after_sha256", "message", "source"} {
		if _, ok := first[key]; !ok {
			t.Fatalf("missing key %q in %v", key, first)
		}
	}
	for _, key := range []string{"before_content", "after_content", "raw_response"} {
		if _, ok := first[key]; ok {
			t.Fatalf("history leaked %q: %v", key, first)
		}
	}

	status, body = env.service.FileHistory(context.Background(), url.Values{"slug": {"../"}})
	if status != http.StatusBadRequest || body.(map[string]any)["error"] != "project_slug inválido" {
		t.Fatalf("invalid slug status = %d body = %v", status, body)
	}
	// _v118_slug normalises instead of rejecting: "../bad" becomes "bad".
	status, body = env.service.FileHistory(context.Background(), url.Values{"slug": {"../bad"}})
	if status != http.StatusOK || body.(map[string]any)["project_slug"] != "bad" {
		t.Fatalf("normalised slug status = %d body = %v", status, body)
	}

	status, body = env.service.FileHistory(context.Background(), url.Values{"project_slug": {"demo"}})
	if status != http.StatusOK || len(body.(map[string]any)["events"].([]any)) != 3 {
		t.Fatalf("unfiltered history = %v", body)
	}
}

func TestFileRollbackRestoresBeforeImage(t *testing.T) {
	env := newTestEnv(t)
	seedProject(t, env.store, "demo")
	state := map[string]string{}
	env.forgejo.fileFn = func(_ context.Context, _, _, path, _ string) (forgejo.File, int, error) {
		content, ok := state[path]
		if !ok {
			return forgejo.File{Status: 404}, 404, nil
		}
		return forgejo.File{Exists: true, Status: 200, SHA: "sha-" + content, Bytes: []byte(content)}, 200, nil
	}
	env.forgejo.createFileFn = func(_ context.Context, _, _, path, _ string, content []byte, _ string) (map[string]any, int, error) {
		state[path] = string(content)
		return map[string]any{"commit": map[string]any{"sha": "create-" + string(content)}}, 201, nil
	}
	env.forgejo.putFileBytesFn = func(_ context.Context, _, _, path, _ string, content []byte, _ string, sha string) (map[string]any, int, error) {
		if sha != "sha-"+state[path] {
			t.Fatalf("rollback sha = %q for %q", sha, state[path])
		}
		state[path] = string(content)
		return map[string]any{"commit": map[string]any{"sha": "update-" + string(content)}}, 200, nil
	}

	if status, body := env.service.FileCommit(context.Background(), commitPayload("demo", "site/index.html", "one")); status != http.StatusOK {
		t.Fatalf("create = %d %v", status, body)
	}
	if status, body := env.service.FileCommit(context.Background(), commitPayload("demo", "site/index.html", "two")); status != http.StatusOK {
		t.Fatalf("update = %d %v", status, body)
	}

	status, body := env.service.FileRollback(context.Background(), map[string]any{
		"project_slug": "demo", "path": "site/index.html", "source": "portal",
	})
	if status != http.StatusOK {
		t.Fatalf("rollback = %d %v", status, body)
	}
	payload := body.(map[string]any)
	if payload["ok"] != true || payload["target_event_id"] != int64(2) || payload["rollback_event_id"] != int64(3) {
		t.Fatalf("body = %v", payload)
	}
	if state["site/index.html"] != "one" {
		t.Fatalf("content = %q; want the pre-image of event 2", state["site/index.html"])
	}
	events, _ := env.fileops.History("demo", "site/index.html", 10)
	if len(events) != 3 || events[0].Action != "rollback" || events[0].Status != "rolled_back" || events[0].TargetEventID != 2 {
		t.Fatalf("events = %+v", events)
	}
}

func TestFileRollbackExplicitTargetIsIdempotent(t *testing.T) {
	env := newTestEnv(t)
	seedProject(t, env.store, "demo")
	writes := 0
	env.forgejo.fileFn = func(context.Context, string, string, string, string) (forgejo.File, int, error) {
		return forgejo.File{Exists: true, Status: 200, SHA: "sha", Bytes: []byte("current")}, 200, nil
	}
	env.forgejo.putFileBytesFn = func(context.Context, string, string, string, string, []byte, string, string) (map[string]any, int, error) {
		writes++
		return map[string]any{"commit": map[string]any{"sha": "r1"}}, 200, nil
	}
	// Event 1: committed with a known before-image.
	before64, _ := fileEncode("original")
	if _, err := env.fileops.Append("demo", fileEvent("site/index.html", "committed", before64)); err != nil {
		t.Fatal(err)
	}
	payload := map[string]any{"project_slug": "demo", "path": "site/index.html", "target_event_id": float64(1)}

	status, body := env.service.FileRollback(context.Background(), payload)
	if status != http.StatusOK || writes != 1 {
		t.Fatalf("first = %d writes=%d body=%v", status, writes, body)
	}
	status, body = env.service.FileRollback(context.Background(), payload)
	if status != http.StatusOK || writes != 1 {
		t.Fatalf("replay = %d writes=%d body=%v", status, writes, body)
	}
	if body.(map[string]any)["idempotent"] != true {
		t.Fatalf("replay body = %v", body)
	}
}

func TestFileRollbackDeletesFileWhenBeforeImageWasAbsent(t *testing.T) {
	env := newTestEnv(t)
	seedProject(t, env.store, "demo")
	deleted := ""
	env.forgejo.fileFn = func(context.Context, string, string, string, string) (forgejo.File, int, error) {
		return forgejo.File{Exists: true, Status: 200, SHA: "sha-current", Bytes: []byte("current")}, 200, nil
	}
	env.forgejo.deleteFileFn = func(_ context.Context, _, _, path, _, _, sha string) (map[string]any, int, error) {
		deleted = path + "|" + sha
		return map[string]any{"commit": map[string]any{"sha": "del"}}, 200, nil
	}
	if _, err := env.fileops.Append("demo", fileEvent("site/index.html", "committed", "")); err != nil {
		t.Fatal(err)
	}
	status, body := env.service.FileRollback(context.Background(), map[string]any{"project_slug": "demo", "path": "site/index.html"})
	if status != http.StatusOK {
		t.Fatalf("status = %d body = %v", status, body)
	}
	if deleted != "site/index.html|sha-current" {
		t.Fatalf("deleted = %q", deleted)
	}
}

func TestFileRollbackIgnoresFailedEventsAndReports404(t *testing.T) {
	env := newTestEnv(t)
	seedProject(t, env.store, "demo")
	env.forgejo.fileFn = func(context.Context, string, string, string, string) (forgejo.File, int, error) {
		return forgejo.File{Exists: true, Status: 200, SHA: "sha", Bytes: []byte("x")}, 200, nil
	}
	env.forgejo.putFileBytesFn = func(context.Context, string, string, string, string, []byte, string, string) (map[string]any, int, error) {
		return map[string]any{"commit": map[string]any{"sha": "r"}}, 200, nil
	}
	before64, _ := fileEncode("before")
	if _, err := env.fileops.Append("demo", fileEvent("site/index.html", "committed", before64)); err != nil {
		t.Fatal(err)
	}
	if _, err := env.fileops.Append("demo", fileEvent("site/index.html", "failed", "")); err != nil {
		t.Fatal(err)
	}
	status, body := env.service.FileRollback(context.Background(), map[string]any{"project_slug": "demo", "path": "site/index.html"})
	if status != http.StatusOK {
		t.Fatalf("status = %d body = %v", status, body)
	}
	if body.(map[string]any)["target_event_id"] != int64(1) {
		t.Fatalf("target = %v; failed event must be ignored", body)
	}

	status, body = env.service.FileRollback(context.Background(), map[string]any{"project_slug": "demo", "path": "site/never.html"})
	if status != http.StatusNotFound || body.(map[string]any)["error"] != "histórico válido não encontrado" {
		t.Fatalf("missing history = %d %v", status, body)
	}
}

func TestFileDebugNeverReturnsContent(t *testing.T) {
	env := newTestEnv(t)
	seedProject(t, env.store, "demo")
	env.forgejo.fileFn = func(context.Context, string, string, string, string) (forgejo.File, int, error) {
		return forgejo.File{Exists: true, Status: 200, SHA: "sha", Content: "SECRET-CONTENT", Bytes: []byte("SECRET-CONTENT")}, 200, nil
	}
	if _, err := env.fileops.Append("demo", fileEvent("site/index.html", "committed", "")); err != nil {
		t.Fatal(err)
	}
	status, body := env.service.FileDebug(context.Background(), url.Values{"project_slug": {"demo"}, "path": {"site/index.html"}})
	if status != http.StatusOK {
		t.Fatalf("status = %d body = %v", status, body)
	}
	payload := body.(map[string]any)
	current := payload["current_file"].(map[string]any)
	if current["content"] != "***OMITIDO***" {
		t.Fatalf("content = %v", current["content"])
	}
	if !strings.Contains(current["content_preview"].(string), "SECRET-CONTENT") {
		t.Fatalf("preview = %v", current["content_preview"])
	}
	if _, ok := current["data"]; ok {
		t.Fatal("debug must not echo the upstream contents payload")
	}
	functions := payload["functions"].(map[string]any)
	if functions["git_fallback"] != false {
		t.Fatalf("functions = %v", functions)
	}
	if payload["implementation"] != "go" {
		t.Fatalf("implementation = %v", payload["implementation"])
	}
	events := payload["recent_events"].([]any)
	if len(events) != 1 || events[0].(map[string]any)["raw_response_preview"] == nil {
		t.Fatalf("events = %v", events)
	}
}

func TestFileCommitTriggersKomodoFileEvent(t *testing.T) {
	var captured map[string]any
	env := newTestEnvWith(t, func(cfg *config.Config) {
		cfg.Komodo.Webhook = "http://komodo.test/hook"
	})
	seedProject(t, env.store, "demo")
	env.komodo.triggerFn = func(_ context.Context, url string, payload map[string]any) (komodo.Result, error) {
		if url != "http://komodo.test/hook" {
			t.Fatalf("url = %q", url)
		}
		captured = payload
		return komodo.Result{OK: true, Status: 200, Data: map[string]any{"ok": true}}, nil
	}
	env.forgejo.fileFn = func(context.Context, string, string, string, string) (forgejo.File, int, error) {
		return forgejo.File{Status: 404}, 404, nil
	}
	env.forgejo.createFileFn = func(context.Context, string, string, string, string, []byte, string) (map[string]any, int, error) {
		return map[string]any{"commit": map[string]any{"sha": "abc123"}}, 201, nil
	}
	status, body := env.service.FileCommit(context.Background(), commitPayload("demo", "site/index.html", "x"))
	if status != http.StatusOK {
		t.Fatalf("status = %d body = %v", status, body)
	}
	trigger := body.(map[string]any)["komodo_trigger"].(map[string]any)
	if trigger["ok"] != true || trigger["executed"] != true {
		t.Fatalf("komodo trigger = %v", trigger)
	}
	if captured == nil {
		t.Fatal("komodo was not called")
	}
	if captured["repo"] != "cloudif/cloudif-demo" || captured["source"] != "forja-agent-fileops-v118" {
		t.Fatalf("payload = %v", captured)
	}
	event := captured["file_event"].(map[string]any)
	if event["path"] != "site/index.html" || event["commit_sha"] != "abc123" || event["action"] != "commit" {
		t.Fatalf("file_event = %v", event)
	}
	if !strings.HasSuffix(captured["repo_url"].(string), "/cloudif/cloudif-demo.git") {
		t.Fatalf("repo_url = %v", captured["repo_url"])
	}
}

// helpers -----------------------------------------------------------------

func fileEvent(path, status, before64 string) fileops.Event {
	event := fileops.Event{Path: path, Action: "update", Status: status}
	if before64 != "" {
		event.BeforePresent = true
		event.BeforeContent64 = before64
	}
	return event
}

func fileEncode(content string) (string, bool) {
	return fileops.EncodeContent([]byte(content), true)
}
