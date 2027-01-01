package agent

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"cloudiff.local/agents/forja-agent/internal/config"
	"cloudiff.local/agents/forja-agent/internal/fileops"
	"cloudiff.local/agents/forja-agent/internal/forgejo"
	"cloudiff.local/agents/forja-agent/internal/identity"
	"cloudiff.local/agents/forja-agent/internal/komodo"
	"cloudiff.local/agents/forja-agent/internal/state"
)

type testEnv struct {
	service     *Service
	forgejo     *fakeForgejo
	komodo      *fakeKomodo
	directory   *fakeDirectory
	provisioner *fakeProvisioner
	store       *state.Store
	fileops     *fileops.Store
	git         *fakeGit
	cfg         config.Config
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	return newTestEnvWith(t, nil)
}

func newTestEnvWith(t *testing.T, mutate func(*config.Config)) *testEnv {
	t.Helper()
	root := t.TempDir()
	cfg := config.Config{
		Addr:           "127.0.0.1:18095",
		Token:          "test-token",
		AllowedClients: []string{"127.0.0.1", "::1"},
		PrivateURL:     "http://127.0.0.1:18095",
		StateDir:       filepath.Join(root, "projects"),
		EventDir:       filepath.Join(root, "events"),
		ArtifactDir:    filepath.Join(root, "artifacts"),
		FileopsDir:     filepath.Join(root, "fileops"),
		ImportMaxBytes: 1 << 20,
		Forgejo: config.Forgejo{
			URL: "http://forgejo.test", Token: "forgejo-token", Owner: "cloudif",
			Prefix: "cloudif-", Private: true, AutoInit: true,
		},
		Komodo:             config.Komodo{URL: "http://komodo.test", Token: "komodo-token"},
		IdentityMode:       "docker-exec",
		RequestTimeout:     10 * time.Second,
		IntegrationTimeout: 2 * time.Second,
		ShutdownTimeout:    time.Second,
		MaxBodyBytes:       1 << 20,
		ArtifactMaxBytes:   domainArtifactMax,
		ArchiveMaxBytes:    domainArtifactMax,
		UserAgent:          "test-agent",
	}
	if mutate != nil {
		mutate(&cfg)
	}
	store, err := state.New(cfg.StateDir, cfg.EventDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ArtifactDir, 0o750); err != nil {
		t.Fatal(err)
	}
	fj := &fakeForgejo{}
	fk := &fakeKomodo{}
	dir := &fakeDirectory{}
	prov := &fakeProvisioner{}
	ledger, err := fileops.New(cfg.FileopsDir, nil)
	if err != nil {
		t.Fatal(err)
	}
	git := &fakeGit{available: true}
	service := New(Deps{
		Config: cfg, Store: store, Fileops: ledger, Git: git,
		Repos: fj, Releases: fj, Pulls: fj, Files: fj,
		Collaborators: fj, Archives: fj, Komodo: fk, KomodoAgent: fk, Directory: dir, Provisioner: prov,
	})
	return &testEnv{
		service: service, forgejo: fj, komodo: fk, directory: dir,
		provisioner: prov, store: store, fileops: ledger, git: git, cfg: cfg,
	}
}

// domainArtifactMax avoids importing the domain package just for one constant.
const domainArtifactMax = 64 << 20

func seedProject(t *testing.T, store *state.Store, slug string) {
	t.Helper()
	if _, err := store.Save(slug, state.Doc{
		"project_slug":           slug,
		"forgejo":                map[string]any{"owner": "cloudif", "repo": "cloudif-" + slug, "url": "https://git/cloudif/cloudif-" + slug},
		"forgejo_webhook_secret": "hook-secret",
		"komodo_webhook_token":   "komodo-token",
		"forgejo_owner":          "cloudif",
		"managed_collaborators":  []any{"old-user"},
	}); err != nil {
		t.Fatal(err)
	}
}

func TestStatusDownstreams(t *testing.T) {
	env := newTestEnv(t)
	status, body := env.service.Status(context.Background())
	if status != http.StatusOK {
		t.Fatalf("status = %d", status)
	}
	payload := body.(map[string]any)
	forgejoStatus := payload["forgejo"].(map[string]any)
	if forgejoStatus["ok"] != true || forgejoStatus["message"] != "Forgejo API respondeu." {
		t.Fatalf("forgejo = %v", forgejoStatus)
	}
	komodoStatus := payload["komodo"].(map[string]any)
	if komodoStatus["ok"] != true || komodoStatus["message"] != "Komodo respondeu em /health." {
		t.Fatalf("komodo = %v", komodoStatus)
	}
}

func TestStatusWithEmptyURLs(t *testing.T) {
	env := newTestEnvWith(t, func(cfg *config.Config) {
		cfg.Forgejo.URL = ""
		cfg.Komodo.URL = ""
	})
	_, body := env.service.Status(context.Background())
	payload := body.(map[string]any)
	if payload["forgejo"].(map[string]any)["message"] != "FORGEJO_URL vazio." {
		t.Fatalf("forgejo = %v", payload["forgejo"])
	}
	if payload["komodo"].(map[string]any)["message"] != "KOMODO_URL vazio." {
		t.Fatalf("komodo = %v", payload["komodo"])
	}
}

func TestEnsureProjectHappyPath(t *testing.T) {
	env := newTestEnv(t)
	status, body := env.service.EnsureProject(context.Background(), map[string]any{
		"project_slug":       "projeto-teste",
		"name":               "Projeto Teste",
		"forgejo_owner":      "cloudif",
		"forgejo_owner_kind": "org",
	})
	if status != http.StatusOK {
		t.Fatalf("status = %d body = %v", status, body)
	}
	payload := body.(map[string]any)
	if payload["ok"] != true || payload["message"] != "Projeto processado." {
		t.Fatalf("body = %v", payload)
	}
	project := payload["project"].(state.Doc)
	if project.GetString("forja_agent_status") != "ok" {
		t.Fatalf("status = %v", project["forja_agent_status"])
	}
	repo := project.GetMap("forgejo")
	if repo["owner"] != "cloudif" || repo["repo"] != "cloudif-projeto-teste" || repo["created"] != true {
		t.Fatalf("forgejo = %v", repo)
	}
	webhook := project.GetMap("forgejo_webhook")
	if webhook["ok"] != true || webhook["id"] != int64(11) {
		t.Fatalf("webhook = %v", webhook)
	}
	if project.GetString("forgejo_webhook_secret") == "" {
		t.Fatal("webhook secret must be persisted for signature validation")
	}
	komodoWebhook := project.GetMap("komodo_webhook")
	if komodoWebhook["ok"] != true || komodoWebhook["created_local"] != true || komodoWebhook["created_remote"] != false {
		t.Fatalf("komodo webhook = %v", komodoWebhook)
	}
	if !strings.Contains(komodoWebhook["url"].(string), "/webhook/komodo/projeto-teste?token=") {
		t.Fatalf("komodo url = %v", komodoWebhook["url"])
	}
	trigger := project.GetMap("komodo_trigger")
	if trigger["executed"] != false {
		t.Fatalf("trigger = %v", trigger)
	}
}

func TestEnsureProjectInvalidSlug(t *testing.T) {
	env := newTestEnv(t)
	status, body := env.service.EnsureProject(context.Background(), map[string]any{"project_slug": "X!"})
	if status != http.StatusOK {
		t.Fatalf("legacy answers 200 for invalid slugs, got %d", status)
	}
	if body.(map[string]any)["message"] != "project_slug inválido." {
		t.Fatalf("body = %v", body)
	}
}

func TestEnsureProjectRepoFailureSkipsWebhook(t *testing.T) {
	env := newTestEnv(t)
	env.forgejo.createOwnRepoFn = func(context.Context, forgejo.CreateRepoInput) (forgejo.Repo, int, error) {
		return forgejo.Repo{}, 500, nil
	}
	_, body := env.service.EnsureProject(context.Background(), map[string]any{"project_slug": "projeto-teste"})
	payload := body.(map[string]any)
	if payload["ok"] != false {
		t.Fatalf("body = %v", payload)
	}
	project := payload["project"].(state.Doc)
	if project.GetString("forja_agent_status") != "attention" {
		t.Fatalf("status = %v", project["forja_agent_status"])
	}
	webhook := project.GetMap("forgejo_webhook")
	if webhook["message"] != "Webhook não criado porque repositório Forgejo falhou." {
		t.Fatalf("webhook = %v", webhook)
	}
}

func TestProjectsAndProjectStatus(t *testing.T) {
	env := newTestEnv(t)
	seedProject(t, env.store, "projeto-a")
	_, body := env.service.Projects(context.Background())
	projects := body.(map[string]any)["projects"].([]any)
	if len(projects) != 1 {
		t.Fatalf("projects = %v", projects)
	}
	status, projectBody := env.service.ProjectStatus(context.Background(), "projeto-a")
	if status != http.StatusOK || projectBody.(map[string]any)["ok"] != true {
		t.Fatalf("status=%d body=%v", status, projectBody)
	}
	status, _ = env.service.ProjectStatus(context.Background(), "ausente")
	if status != http.StatusNotFound {
		t.Fatalf("status = %d", status)
	}
}

func TestForgejoWebhookSignatureAndFlow(t *testing.T) {
	env := newTestEnv(t)
	seedProject(t, env.store, "projeto-a")
	body := []byte(`{"ref":"refs/heads/feature","after":"abc123","sender":{"login":"Ana"}}`)
	headers := http.Header{}
	headers.Set("X-Forgejo-Event", "push")
	headers.Set("X-Forgejo-Delivery", "d-1")

	status, response := env.service.ForgejoWebhook(context.Background(), "projeto-a", headers, body)
	if status != http.StatusForbidden || response.(map[string]any)["error"] != "invalid_webhook_signature" {
		t.Fatalf("status=%d body=%v", status, response)
	}

	mac := hmac.New(sha256.New, []byte("hook-secret"))
	mac.Write(body)
	headers.Set("X-Forgejo-Signature", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	status, response = env.service.ForgejoWebhook(context.Background(), "projeto-a", headers, body)
	if status != http.StatusOK || response.(map[string]any)["queued"] != false {
		t.Fatalf("status=%d body=%v", status, response)
	}

	status, _ = env.service.ForgejoWebhook(context.Background(), "ausente", headers, body)
	if status != http.StatusNotFound {
		t.Fatalf("unknown project status = %d", status)
	}

	doc, _, _ := env.store.Load("projeto-a")
	if doc.GetString("last_forgejo_event") != "push" {
		t.Fatalf("event = %v", doc["last_forgejo_event"])
	}
	activity := doc.GetSlice("activity")
	if len(activity) != 1 || activity[0].(map[string]any)["actor"] != "ana" {
		t.Fatalf("activity = %v", activity)
	}
}

func TestForgejoMainPushQueuesDeploy(t *testing.T) {
	env := newTestEnv(t)
	seedProject(t, env.store, "projeto-a")
	called := make(chan string, 4)
	env.komodo.callFn = func(ctx context.Context, path string, payload map[string]any) (komodo.Result, error) {
		called <- path
		return komodo.Result{OK: false, Status: 503}, nil
	}
	body := []byte(`{"ref":"refs/heads/main","after":"abcdef1234567"}`)
	mac := hmac.New(sha256.New, []byte("hook-secret"))
	mac.Write(body)
	headers := http.Header{}
	headers.Set("X-Forgejo-Event", "push")
	headers.Set("X-Forgejo-Signature", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	status, response := env.service.ForgejoWebhook(context.Background(), "projeto-a", headers, body)
	if status != http.StatusAccepted || response.(map[string]any)["queued"] != true {
		t.Fatalf("status=%d body=%v", status, response)
	}
	select {
	case path := <-called:
		if path != "/komodo/project/ensure" {
			t.Fatalf("first call = %q", path)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("push worker did not call the komodo-agent")
	}
	// Wait for the worker to persist its result so the temporary directory is
	// not removed while it is still writing.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		doc, exists, _ := env.store.Load("projeto-a")
		if exists && doc.GetString("last_forgejo_automation_status") != "" {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestKomodoWebhookToken(t *testing.T) {
	env := newTestEnv(t)
	seedProject(t, env.store, "projeto-a")
	status, body := env.service.KomodoWebhook(context.Background(), "projeto-a",
		url.Values{"token": []string{"errado"}}, http.Header{}, []byte(`{}`))
	if status != http.StatusForbidden || body.(map[string]any)["error"] != "invalid_project_token" {
		t.Fatalf("status=%d body=%v", status, body)
	}
	status, body = env.service.KomodoWebhook(context.Background(), "projeto-a",
		url.Values{"token": []string{"komodo-token"}}, http.Header{}, []byte(`{}`))
	if status != http.StatusOK || body.(map[string]any)["ok"] != true {
		t.Fatalf("status=%d body=%v", status, body)
	}
}

func TestPrepareRelease(t *testing.T) {
	env := newTestEnv(t)
	seedProject(t, env.store, "projeto-a")
	base := map[string]any{"project": "projeto-a", "version": "v1.2.3", "commit": "abcdef1"}

	status, body := env.service.PrepareRelease(context.Background(), map[string]any{"project": "projeto-a", "version": "1.2.3", "commit": "abcdef1"})
	if status != http.StatusBadRequest || body.(map[string]any)["error"] != "invalid_version" {
		t.Fatalf("status=%d body=%v", status, body)
	}
	status, body = env.service.PrepareRelease(context.Background(), map[string]any{"project": "projeto-a", "version": "v1.2.3", "commit": "zzz"})
	if status != http.StatusBadRequest || body.(map[string]any)["error"] != "invalid_commit" {
		t.Fatalf("status=%d body=%v", status, body)
	}

	env.forgejo.commitExistsFn = func(context.Context, string, string, string) (int, error) {
		return 404, nil
	}
	status, body = env.service.PrepareRelease(context.Background(), base)
	if status != http.StatusNotFound || body.(map[string]any)["error"] != "commit_not_found" {
		t.Fatalf("status=%d body=%v", status, body)
	}

	env.forgejo.commitExistsFn = func(context.Context, string, string, string) (int, error) {
		return 200, nil
	}
	dry := map[string]any{"project": "projeto-a", "version": "v1.2.3", "commit": "abcdef1", "dry_run": true}
	status, body = env.service.PrepareRelease(context.Background(), dry)
	if status != http.StatusOK {
		t.Fatalf("status=%d body=%v", status, body)
	}
	migrations := body.(map[string]any)["migrations"].(map[string]any)
	if migrations["count"] != 0 {
		t.Fatalf("migrations = %v", migrations)
	}
	status, body = env.service.PrepareRelease(context.Background(), base)
	if status != http.StatusCreated {
		t.Fatalf("status=%d body=%v", status, body)
	}
	if body.(map[string]any)["release_id"] != int64(7) {
		t.Fatalf("body = %v", body)
	}
}

func TestFinalizeRelease(t *testing.T) {
	env := newTestEnv(t)
	seedProject(t, env.store, "projeto-a")
	status, body := env.service.FinalizeRelease(context.Background(), map[string]any{
		"project": "projeto-a", "version": "v1.2.3", "release_id": "9",
	})
	if status != http.StatusOK || body.(map[string]any)["draft"] != false {
		t.Fatalf("status=%d body=%v", status, body)
	}
	env.forgejo.releaseByTagFn = func(context.Context, string, string, string) (forgejo.Release, int, error) {
		return forgejo.Release{}, 404, nil
	}
	status, body = env.service.FinalizeRelease(context.Background(), map[string]any{
		"project": "projeto-a", "version": "v1.2.3",
	})
	if status != http.StatusNotFound || body.(map[string]any)["error"] != "release_not_found" {
		t.Fatalf("status=%d body=%v", status, body)
	}
}

func TestProposalListValidation(t *testing.T) {
	env := newTestEnv(t)
	seedProject(t, env.store, "projeto-a")
	env.forgejo.listPullsFn = func(context.Context, string, string, string, int) ([]forgejo.Pull, int, error) {
		mergeable := true
		return []forgejo.Pull{{
			Number: 5, Title: "WIP: ajuste", State: "open", Draft: false, Mergeable: &mergeable,
			Head: forgejo.Ref{Ref: "cloudif-proposal-x"}, Base: forgejo.Ref{Ref: "main"},
			User: &forgejo.User{Login: "ana"}, HTMLURL: "https://git/pr/5",
		}}, 200, nil
	}
	status, body := env.service.ProposalList(context.Background(), url.Values{
		"slug": []string{"projeto-a"}, "extra": []string{"x"},
	})
	if status != http.StatusBadRequest || body.(map[string]any)["error"] != "invalid_query" {
		t.Fatalf("status=%d body=%v", status, body)
	}
	status, _ = env.service.ProposalList(context.Background(), url.Values{"slug": []string{"projeto-a"}, "limit": []string{"51"}})
	if status != http.StatusBadRequest {
		t.Fatalf("limit status = %d", status)
	}
	status, body = env.service.ProposalList(context.Background(), url.Values{"slug": []string{"projeto-a"}})
	if status != http.StatusOK || body.(map[string]any)["count"] != 1 {
		t.Fatalf("status=%d body=%v", status, body)
	}
	proposal := body.(map[string]any)["proposals"].([]any)[0].(map[string]any)
	if proposal["mergeable_state"] != "ready" || proposal["merge_block_reason"] != nil {
		t.Fatalf("proposal = %v", proposal)
	}
	if proposal["controlled"] != true || proposal["author"] != "ana" {
		t.Fatalf("proposal = %v", proposal)
	}
	status, _ = env.service.ProposalList(context.Background(), url.Values{"slug": []string{"ausente"}})
	if status != http.StatusNotFound {
		t.Fatalf("missing project status = %d", status)
	}
}

func TestProposalActionStrictFields(t *testing.T) {
	env := newTestEnv(t)
	status, body := env.service.ProposalAction(context.Background(), map[string]any{
		"project_slug": "projeto-a", "proposal_number": float64(1), "action": "close",
		"trace_id": "t", "approval_id": "apr_x", "requested_by": "ana", "extra": true,
	})
	if status != http.StatusBadRequest || body.(map[string]any)["error"] != "invalid_request" {
		t.Fatalf("status=%d body=%v", status, body)
	}
}

func TestProposalActionMergeRequiresFullSHA(t *testing.T) {
	env := newTestEnv(t)
	status, body := env.service.ProposalAction(context.Background(), map[string]any{
		"project_slug": "projeto-a", "proposal_number": float64(1), "action": "merge",
		"expected_head_sha": "abc", "approval_id": "apr_" + strings.Repeat("a", 20),
		"requested_by": "ana", "trace_id": "t",
	})
	if status != http.StatusBadRequest || body.(map[string]any)["error"] != "invalid_request" {
		t.Fatalf("status=%d body=%v", status, body)
	}
}

func TestProposalReadyForReview(t *testing.T) {
	env := newTestEnv(t)
	seedProject(t, env.store, "projeto-a")
	env.forgejo.pullFn = func(context.Context, string, string, int) (forgejo.Pull, int, error) {
		return forgejo.Pull{
			Number: 2, Title: "WIP: ajuste", State: "open", Draft: true,
			Head: forgejo.Ref{Ref: "cloudif-proposal-x"}, Base: forgejo.Ref{Ref: "main"},
		}, 200, nil
	}
	status, body := env.service.ProposalReadyForReview(context.Background(), map[string]any{
		"project_slug": "projeto-a", "number": float64(2), "requested_by": "ana", "trace_id": "t",
	})
	if status != http.StatusOK {
		t.Fatalf("status=%d body=%v", status, body)
	}
	payload := body.(map[string]any)
	if payload["already_ready"] != false || payload["main_modified"] != false {
		t.Fatalf("body = %v", payload)
	}
	proposal := payload["proposal"].(map[string]any)
	if proposal["draft"] != false || proposal["title"] != "ajuste" {
		t.Fatalf("proposal = %v", proposal)
	}
}

func TestArtifactStageIdempotency(t *testing.T) {
	env := newTestEnv(t)
	seedProject(t, env.store, "projeto-a")
	payload := []byte("conteudo")
	digest := shaHexBytes(payload)
	headers := http.Header{}
	headers.Set("X-CloudIF-Artifact-Id", "art_"+strings.Repeat("a", 24))
	headers.Set("X-CloudIF-Project-Slug", "projeto-a")
	headers.Set("X-CloudIF-Artifact-Sha256", digest)
	headers.Set("X-CloudIF-Artifact-Size", "8")
	headers.Set("X-CloudIF-Artifact-Expires", strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10))

	status, body := env.service.ArtifactStage(context.Background(), headers, payload)
	if status != http.StatusCreated || body.(map[string]any)["idempotent"] != false {
		t.Fatalf("status=%d body=%v", status, body)
	}
	status, body = env.service.ArtifactStage(context.Background(), headers, payload)
	if status != http.StatusOK || body.(map[string]any)["idempotent"] != true {
		t.Fatalf("status=%d body=%v", status, body)
	}
	other := []byte("outro!!!")
	headers.Set("X-CloudIF-Artifact-Sha256", shaHexBytes(other))
	status, body = env.service.ArtifactStage(context.Background(), headers, other)
	if status != http.StatusConflict || body.(map[string]any)["error"] != "artifact_stage_conflict" {
		t.Fatalf("status=%d body=%v", status, body)
	}
	headers.Set("X-CloudIF-Artifact-Sha256", "not-a-digest")
	status, body = env.service.ArtifactStage(context.Background(), headers, payload)
	if status != http.StatusBadRequest || body.(map[string]any)["error"] != "invalid_artifact_metadata" {
		t.Fatalf("status=%d body=%v", status, body)
	}
}

func TestMembershipReconcile(t *testing.T) {
	env := newTestEnv(t)
	seedProject(t, env.store, "projeto-a")
	env.directory.lookupFn = func(_ context.Context, query, kind string) (identity.Result, error) {
		return identity.Result{OK: true, Query: query, Type: kind, Items: []identity.Item{
			{Type: "user", Principal: "ana", Username: "ana", Email: "ana@example.test", Groups: []string{}},
		}}, nil
	}
	status, body := env.service.MembershipReconcile(context.Background(), map[string]any{
		"project_slug": "projeto-a",
		"access": map[string]any{
			"owner": "cloudif",
			"acl": []any{
				map[string]any{"type": "user", "subject": "ana"},
				map[string]any{"type": "group", "subject": "devs"},
			},
		},
	})
	if status != http.StatusOK {
		t.Fatalf("status=%d body=%v", status, body)
	}
	payload := body.(map[string]any)
	if payload["ok"] != true || payload["pending"] != false {
		t.Fatalf("body = %v", payload)
	}
	if len(payload["added"].([]any)) != 1 || payload["added"].([]any)[0] != "ana" {
		t.Fatalf("added = %v", payload["added"])
	}
	if len(payload["removed"].([]any)) != 1 || payload["removed"].([]any)[0] != "old-user" {
		t.Fatalf("removed = %v", payload["removed"])
	}
	doc, _, _ := env.store.Load("projeto-a")
	if len(doc.GetSlice("managed_collaborators")) != 1 {
		t.Fatalf("managed = %v", doc["managed_collaborators"])
	}
}

func TestIdentityLookup(t *testing.T) {
	env := newTestEnv(t)
	status, body := env.service.IdentityLookup(context.Background(), map[string]any{"q": "a"})
	if status != http.StatusOK || len(body.(map[string]any)["items"].([]any)) != 0 {
		t.Fatalf("status=%d body=%v", status, body)
	}
	env.directory.lookupFn = func(_ context.Context, query, kind string) (identity.Result, error) {
		return identity.Result{OK: true, Query: query, Type: kind, Items: []identity.Item{{Type: "user", Principal: "ana"}}}, nil
	}
	status, body = env.service.IdentityLookup(context.Background(), map[string]any{"q": "ana", "type": "USER"})
	if status != http.StatusOK {
		t.Fatalf("status=%d body=%v", status, body)
	}
	if len(body.(identity.Result).Items) != 1 {
		t.Fatalf("body = %+v", body)
	}
}

func TestProjectRollback(t *testing.T) {
	env := newTestEnv(t)
	seedProject(t, env.store, "projeto-a")

	// Dry-run: nothing is deleted.
	status, body := env.service.ProjectRollback(context.Background(), map[string]any{
		"project_slug": "projeto-a", "repo_url": "https://git.example/git/cloudif/cloudif-projeto-a",
		"skip_komodo": true,
	})
	if status != http.StatusOK {
		t.Fatalf("status=%d body=%v", status, body)
	}
	payload := body.(map[string]any)
	if payload["mode"] != "dry-run" || payload["repo_path"] != "cloudif/cloudif-projeto-a" {
		t.Fatalf("body = %v", payload)
	}
	local := payload["local_state"].(map[string]any)
	if local["present"] != true || local["removed"] != false {
		t.Fatalf("local_state = %v", local)
	}

	// Execute requires the exact confirmation.
	status, body = env.service.ProjectRollback(context.Background(), map[string]any{
		"project_slug": "projeto-a", "execute": true, "confirm": "rollback projeto-a",
	})
	if status != http.StatusBadRequest {
		t.Fatalf("status=%d body=%v", status, body)
	}
	if body.(map[string]any)["expected_confirm"] != "ROLLBACK projeto-a" {
		t.Fatalf("body = %v", body)
	}

	// Execute with skip_komodo deletes the repo and the local document.
	status, body = env.service.ProjectRollback(context.Background(), map[string]any{
		"project_slug": "projeto-a", "execute": true, "confirm": "ROLLBACK projeto-a",
		"skip_komodo": true, "owner": "cloudif",
	})
	if status != http.StatusOK {
		t.Fatalf("status=%d body=%v", status, body)
	}
	payload = body.(map[string]any)
	forgejo := payload["forgejo"].(map[string]any)
	if forgejo["deleted"] != true {
		t.Fatalf("forgejo = %v", forgejo)
	}
	if payload["local_state"].(map[string]any)["removed"] != true {
		t.Fatalf("local_state = %v", payload["local_state"])
	}
	if _, exists, _ := env.store.Load("projeto-a"); exists {
		t.Fatal("project document must be removed")
	}
}

func TestProjectRollbackCallsKomodoAgent(t *testing.T) {
	var gotPath string
	komodoServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer komodoServer.Close()
	env := newTestEnvWith(t, func(cfg *config.Config) { cfg.Komodo.AgentURL = komodoServer.URL })
	seedProject(t, env.store, "projeto-a")
	status, body := env.service.ProjectRollback(context.Background(), map[string]any{
		"project_slug": "projeto-a", "execute": true, "confirm": "ROLLBACK projeto-a",
	})
	if status != http.StatusOK {
		t.Fatalf("status=%d body=%v", status, body)
	}
	if gotPath != "/komodo/project/rollback" {
		t.Fatalf("komodo path = %q", gotPath)
	}
}

func TestProjectRollbackMissingTokenStillDeletesState(t *testing.T) {
	env := newTestEnvWith(t, func(cfg *config.Config) { cfg.Forgejo.Token = "" })
	seedProject(t, env.store, "projeto-a")
	status, body := env.service.ProjectRollback(context.Background(), map[string]any{
		"project_slug": "projeto-a", "execute": true, "confirm": "ROLLBACK projeto-a", "skip_komodo": true,
	})
	if status != http.StatusOK {
		t.Fatalf("status=%d body=%v", status, body)
	}
	forgejo := body.(map[string]any)["forgejo"].(map[string]any)
	if forgejo["status"] != "missing_forgejo_token" {
		t.Fatalf("forgejo = %v", forgejo)
	}
	if _, exists, _ := env.store.Load("projeto-a"); exists {
		t.Fatal("state must be removed")
	}
}

func gzipPayload(t *testing.T, content string) []byte {
	t.Helper()
	var buf bytes.Buffer
	writer := gzip.NewWriter(&buf)
	if _, err := writer.Write([]byte(content)); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func archiveResponse(status int, body []byte) *http.Response {
	return &http.Response{StatusCode: status, Body: io.NopCloser(bytes.NewReader(body))}
}

func TestProjectArchive(t *testing.T) {
	env := newTestEnv(t)
	seedProject(t, env.store, "projeto-a")
	payload := gzipPayload(t, "conteudo do repositorio")
	env.forgejo.archiveFn = func(_ context.Context, owner, repo, ref string) (*http.Response, error) {
		if owner != "cloudif" || repo != "cloudif-projeto-a" || ref != "main" {
			t.Fatalf("unexpected archive args %s/%s@%s", owner, repo, ref)
		}
		return archiveResponse(http.StatusOK, payload), nil
	}

	archive, status, body := env.service.ProjectArchive(context.Background(), url.Values{"slug": []string{"projeto-a"}})
	if archive == nil || status != http.StatusOK {
		t.Fatalf("status=%d body=%v", status, body)
	}
	defer os.Remove(archive.Path)
	if archive.Size != int64(len(payload)) || archive.SHA256 != shaHexBytes(payload) {
		t.Fatalf("archive = %+v", archive)
	}
	onDisk, err := os.ReadFile(archive.Path)
	if err != nil || !bytes.Equal(onDisk, payload) {
		t.Fatalf("temp file mismatch: %v", err)
	}

	// Invalid ref is rejected before any upstream call.
	if _, status, body = env.service.ProjectArchive(context.Background(), url.Values{
		"slug": []string{"projeto-a"}, "ref": []string{"../main"},
	}); status != http.StatusBadRequest || body.(map[string]any)["error"] != "invalid_request" {
		t.Fatalf("status=%d body=%v", status, body)
	}

	// Unknown project.
	if _, status, _ = env.service.ProjectArchive(context.Background(), url.Values{"slug": []string{"ausente"}}); status != http.StatusNotFound {
		t.Fatalf("status = %d", status)
	}

	// Upstream 404 and an invalid gzip payload.
	env.forgejo.archiveFn = func(context.Context, string, string, string) (*http.Response, error) {
		return archiveResponse(http.StatusNotFound, nil), nil
	}
	if _, status, body = env.service.ProjectArchive(context.Background(), url.Values{"slug": []string{"projeto-a"}}); status != http.StatusNotFound {
		t.Fatalf("status=%d body=%v", status, body)
	}
	env.forgejo.archiveFn = func(context.Context, string, string, string) (*http.Response, error) {
		return archiveResponse(http.StatusOK, []byte("not a gzip")), nil
	}
	if _, status, body = env.service.ProjectArchive(context.Background(), url.Values{"slug": []string{"projeto-a"}}); status != http.StatusBadGateway || body.(map[string]any)["error"] != "invalid_archive" {
		t.Fatalf("status=%d body=%v", status, body)
	}
}

func TestProjectArchiveSizeLimit(t *testing.T) {
	env := newTestEnvWith(t, func(cfg *config.Config) { cfg.ArchiveMaxBytes = 4 })
	seedProject(t, env.store, "projeto-a")
	env.forgejo.archiveFn = func(context.Context, string, string, string) (*http.Response, error) {
		return archiveResponse(http.StatusOK, gzipPayload(t, "conteudo maior que quatro bytes")), nil
	}
	_, status, body := env.service.ProjectArchive(context.Background(), url.Values{"slug": []string{"projeto-a"}})
	if status != http.StatusRequestEntityTooLarge || body.(map[string]any)["error"] != "archive_too_large" {
		t.Fatalf("status=%d body=%v", status, body)
	}
}

func shaHexBytes(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
