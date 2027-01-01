package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"cloudiff.local/agents/forja-agent/internal/config"
	"cloudiff.local/agents/forja-agent/internal/forgejo"
	"cloudiff.local/agents/forja-agent/internal/gitcli"
)

const (
	sourceCommit = "0123456789abcdef0123456789abcdef01234567"
	beforeCommit = "fedcba9876543210fedcba9876543210fedcba98"
)

func bundleBody() []byte { return []byte("fake-git-bundle-payload") }

// newImportEnv pins the Forgejo URL to HTTPS: EphemeralAuth refuses plain
// HTTP, exactly like the legacy helper.
func newImportEnv(t *testing.T) *testEnv {
	return newTestEnvWith(t, func(cfg *config.Config) { cfg.Forgejo.URL = "https://git.test" })
}

func bundleDigest(body []byte) string {
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

func importHeaders(slug, source, branch, commit, digest string) http.Header {
	headers := http.Header{}
	headers.Set("X-CloudIF-Project-Slug", slug)
	headers.Set("X-CloudIF-Source-Repository", source)
	headers.Set("X-CloudIF-Source-Branch", branch)
	headers.Set("X-CloudIF-Source-Commit", commit)
	headers.Set("X-CloudIF-Source-SHA256", digest)
	return headers
}

// happyGit answers the commands of a successful import that replaces an
// existing branch. before is the head the first ls-remote reports.
func happyGit(env *testEnv, before string) (lsCalls *int) {
	calls := 0
	env.git.runFn = func(workdir string, args []string) gitcli.Result {
		switch args[0] {
		case "rev-parse":
			return gitcli.Result{Stdout: sourceCommit + "\n"}
		case "ls-remote":
			calls++
			if calls == 1 {
				return gitcli.Result{Stdout: before + "\trefs/heads/main\n"}
			}
			return gitcli.Result{Stdout: sourceCommit + "\trefs/heads/main\n"}
		}
		return gitcli.Result{}
	}
	return &calls
}

func TestImportBundleReplacesBranchAndVerifiesHead(t *testing.T) {
	env := newImportEnv(t)
	seedProject(t, env.store, "demo")
	env.forgejo.repoFn = func(context.Context, string, string) (forgejo.Repo, int, error) {
		return forgejo.Repo{Name: "cloudif-demo", DefaultBranch: "main"}, 200, nil
	}
	var branches []string
	env.forgejo.updateDefaultFn = func(_ context.Context, owner, repo, branch string) (int, error) {
		branches = append(branches, owner+"/"+repo+"@"+branch)
		return 200, nil
	}
	happyGit(env, beforeCommit)

	body := bundleBody()
	status, result := env.service.ImportBundle(context.Background(),
		importHeaders("demo", "origem/repo", "main", sourceCommit, bundleDigest(body)),
		bytes.NewReader(body), int64(len(body)))
	if status != http.StatusCreated {
		t.Fatalf("status = %d body = %v", status, result)
	}
	payload := result.(map[string]any)
	if payload["ok"] != true || payload["idempotent"] != false {
		t.Fatalf("body = %v", payload)
	}
	if payload["target_before_commit"] != beforeCommit || payload["target_commit"] != sourceCommit {
		t.Fatalf("commits = %v", payload)
	}
	if payload["target_repo"] != "cloudif/cloudif-demo" {
		t.Fatalf("target_repo = %v", payload["target_repo"])
	}
	if payload["bundle_sha256"] != bundleDigest(body) || payload["bundle_size"] != int64(len(body)) {
		t.Fatalf("bundle metadata = %v", payload)
	}

	wantCalls := []string{
		"init --bare",
		"bundle verify",
		"clone --branch main",
		"rev-parse HEAD",
		"remote add cloudiff-target https://git.test/cloudif/cloudif-demo.git",
		"ls-remote cloudiff-target refs/heads/main",
		"fetch cloudiff-target main:refs/remotes/cloudiff-target/main",
		"branch -f cloudif-import-backup-0123456789ab refs/remotes/cloudiff-target/main",
		"push cloudiff-target cloudif-import-backup-0123456789ab:cloudif-import-backup-0123456789ab",
		"push cloudiff-target :main",
		"push cloudiff-target HEAD:main",
		"push cloudiff-target :cloudif-import-backup-0123456789ab",
		"ls-remote cloudiff-target refs/heads/main",
	}
	if len(env.git.calls) != len(wantCalls) {
		t.Fatalf("calls = %v", env.git.calls)
	}
	for i, want := range wantCalls {
		if !strings.HasPrefix(env.git.calls[i], want) {
			t.Fatalf("call %d = %q; want prefix %q", i, env.git.calls[i], want)
		}
	}
	// The credential must only travel in the environment, never in the URL.
	for i, call := range env.git.calls {
		if strings.Contains(call, "forgejo-token") || strings.Contains(call, "@git.test") {
			t.Fatalf("call %d leaks a credential: %q", i, call)
		}
		if strings.HasPrefix(call, "fetch") || strings.HasPrefix(call, "push") || strings.HasPrefix(call, "ls-remote") {
			if len(env.git.envs[i]) == 0 || !strings.Contains(strings.Join(env.git.envs[i], "\n"), "GIT_CONFIG_COUNT=2") {
				t.Fatalf("call %d missing ephemeral auth: %v", i, env.git.envs[i])
			}
		}
	}
	if len(branches) != 2 || branches[0] != "cloudif/cloudif-demo@cloudif-import-backup-0123456789ab" ||
		branches[1] != "cloudif/cloudif-demo@main" {
		t.Fatalf("default branch updates = %v", branches)
	}

	doc, exists, err := env.store.Load("demo")
	if err != nil || !exists {
		t.Fatalf("load = %v %v", exists, err)
	}
	if doc.GetString("source_commit") != sourceCommit || doc.GetString("source_repository") != "origem/repo" ||
		doc.GetString("source_branch") != "main" || doc.GetString("source_imported_at") == "" {
		t.Fatalf("doc = %v", doc)
	}
	entries, err := os.ReadDir(filepath.Join(env.cfg.EventDir, "demo"))
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "source-import-") {
			found = true
		}
	}
	if !found {
		t.Fatalf("source-import event missing: %v", entries)
	}
}

func TestImportBundleIsIdempotentWhenHeadMatches(t *testing.T) {
	env := newImportEnv(t)
	seedProject(t, env.store, "demo")
	env.forgejo.repoFn = func(context.Context, string, string) (forgejo.Repo, int, error) {
		return forgejo.Repo{DefaultBranch: "main"}, 200, nil
	}
	happyGit(env, sourceCommit)

	body := bundleBody()
	status, result := env.service.ImportBundle(context.Background(),
		importHeaders("demo", "origem/repo", "main", sourceCommit, bundleDigest(body)),
		bytes.NewReader(body), int64(len(body)))
	if status != http.StatusOK {
		t.Fatalf("status = %d body = %v", status, result)
	}
	payload := result.(map[string]any)
	if payload["ok"] != true || payload["idempotent"] != true || payload["target_commit"] != sourceCommit {
		t.Fatalf("body = %v", payload)
	}
	if env.git.called("push") || env.git.called("fetch") {
		t.Fatalf("idempotent import must not push: %v", env.git.calls)
	}
}

func TestImportBundleValidatesHeadersAndSize(t *testing.T) {
	env := newImportEnv(t)
	body := bundleBody()
	digest := bundleDigest(body)

	cases := []struct {
		name    string
		headers http.Header
		size    int64
		status  int
		code    string
	}{
		{"slug", importHeaders("---", "o/r", "main", sourceCommit, digest), int64(len(body)), 400, "invalid_project_slug"},
		{"source", importHeaders("demo", "no-slash", "main", sourceCommit, digest), int64(len(body)), 400, "invalid_source_repository"},
		{"branch", importHeaders("demo", "o/r", "../main", sourceCommit, digest), int64(len(body)), 400, "invalid_source_branch"},
		{"commit", importHeaders("demo", "o/r", "main", "abc123", digest), int64(len(body)), 400, "invalid_source_commit"},
		{"digest", importHeaders("demo", "o/r", "main", sourceCommit, "zz"), int64(len(body)), 400, "invalid_source_sha256"},
		{"zero size", importHeaders("demo", "o/r", "main", sourceCommit, digest), 0, 413, "invalid_bundle_size"},
		{"too large", importHeaders("demo", "o/r", "main", sourceCommit, digest), env.cfg.ImportMaxBytes + 1, 413, "invalid_bundle_size"},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			status, result := env.service.ImportBundle(context.Background(), test.headers, bytes.NewReader(body), test.size)
			payload := result.(map[string]any)
			if status != test.status || payload["error"] != test.code {
				t.Fatalf("status = %d body = %v", status, result)
			}
			if test.code == "invalid_bundle_size" && payload["max_bytes"] != env.cfg.ImportMaxBytes {
				t.Fatalf("max_bytes = %v", payload["max_bytes"])
			}
		})
	}
}

func TestImportBundleProjectAndRepoPreconditions(t *testing.T) {
	env := newImportEnv(t)
	body := bundleBody()
	headers := importHeaders("demo", "o/r", "main", sourceCommit, bundleDigest(body))

	status, result := env.service.ImportBundle(context.Background(), headers, bytes.NewReader(body), int64(len(body)))
	if status != http.StatusNotFound || result.(map[string]any)["error"] != "project_not_found" {
		t.Fatalf("missing project = %d %v", status, result)
	}

	seedProject(t, env.store, "demo")
	env.forgejo.repoFn = func(context.Context, string, string) (forgejo.Repo, int, error) {
		return forgejo.Repo{}, 404, nil
	}
	status, result = env.service.ImportBundle(context.Background(), headers, bytes.NewReader(body), int64(len(body)))
	if status != http.StatusConflict || result.(map[string]any)["error"] != "target_repository_not_ready" {
		t.Fatalf("repo not ready = %d %v", status, result)
	}

	env.forgejo.repoFn = func(context.Context, string, string) (forgejo.Repo, int, error) {
		return forgejo.Repo{}, 200, nil
	}
	env.git.available = false
	status, result = env.service.ImportBundle(context.Background(), headers, bytes.NewReader(body), int64(len(body)))
	if status != http.StatusServiceUnavailable || result.(map[string]any)["error"] != "git_unavailable" {
		t.Fatalf("git unavailable = %d %v", status, result)
	}
}

func TestImportBundleRejectsDigestAndTruncation(t *testing.T) {
	env := newImportEnv(t)
	seedProject(t, env.store, "demo")
	env.forgejo.repoFn = func(context.Context, string, string) (forgejo.Repo, int, error) {
		return forgejo.Repo{}, 200, nil
	}
	body := bundleBody()
	headers := importHeaders("demo", "o/r", "main", sourceCommit, strings.Repeat("a", 64))
	status, result := env.service.ImportBundle(context.Background(), headers, bytes.NewReader(body), int64(len(body)))
	if status != http.StatusUnprocessableEntity || result.(map[string]any)["error"] != "bundle_sha256_mismatch" {
		t.Fatalf("digest mismatch = %d %v", status, result)
	}
	if env.git.called("init") {
		t.Fatalf("git ran before the digest was verified: %v", env.git.calls)
	}

	headers = importHeaders("demo", "o/r", "main", sourceCommit, bundleDigest(body))
	status, result = env.service.ImportBundle(context.Background(), headers, bytes.NewReader(body[:5]), int64(len(body)))
	if status != http.StatusUnprocessableEntity || result.(map[string]any)["error"] != "upload_truncated" {
		t.Fatalf("truncated = %d %v", status, result)
	}
}

func TestImportBundleGitFailuresMapToLegacySlugs(t *testing.T) {
	cases := []struct {
		name   string
		run    func(args []string) gitcli.Result
		status int
		code   string
	}{
		{"bundle verify", func(args []string) gitcli.Result {
			if args[0] == "bundle" {
				return gitcli.Result{Code: 1, Stderr: "error: bundle does not contain a valid ref"}
			}
			return gitcli.Result{}
		}, 422, "invalid_git_bundle"},
		{"clone", func(args []string) gitcli.Result {
			if args[0] == "clone" {
				return gitcli.Result{Code: 128, Stderr: "fatal: clone failed"}
			}
			if args[0] == "rev-parse" {
				return gitcli.Result{Stdout: sourceCommit + "\n"}
			}
			return gitcli.Result{}
		}, 422, "bundle_clone_failed"},
		{"head mismatch", func(args []string) gitcli.Result {
			if args[0] == "rev-parse" {
				return gitcli.Result{Stdout: beforeCommit + "\n"}
			}
			return gitcli.Result{}
		}, 422, "source_commit_mismatch"},
		{"lookup", func(args []string) gitcli.Result {
			if args[0] == "rev-parse" {
				return gitcli.Result{Stdout: sourceCommit + "\n"}
			}
			if args[0] == "ls-remote" {
				return gitcli.Result{Code: 128, Stderr: "fatal: unable to access"}
			}
			return gitcli.Result{}
		}, 502, "target_head_lookup_failed"},
		{"push", func(args []string) gitcli.Result {
			if args[0] == "rev-parse" {
				return gitcli.Result{Stdout: sourceCommit + "\n"}
			}
			if args[0] == "ls-remote" {
				return gitcli.Result{Stdout: ""}
			}
			if args[0] == "push" {
				return gitcli.Result{Code: 1, Stderr: "fatal: push rejected"}
			}
			return gitcli.Result{}
		}, 502, "target_import_push_failed"},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			env := newImportEnv(t)
			seedProject(t, env.store, "demo")
			env.forgejo.repoFn = func(context.Context, string, string) (forgejo.Repo, int, error) {
				return forgejo.Repo{}, 200, nil
			}
			env.git.runFn = func(workdir string, args []string) gitcli.Result { return test.run(args) }
			body := bundleBody()
			status, result := env.service.ImportBundle(context.Background(),
				importHeaders("demo", "o/r", "main", sourceCommit, bundleDigest(body)),
				bytes.NewReader(body), int64(len(body)))
			payload := result.(map[string]any)
			if status != test.status || payload["error"] != test.code {
				t.Fatalf("status = %d body = %v", status, result)
			}
			if test.code == "source_commit_mismatch" && payload["bundle_head"] != beforeCommit {
				t.Fatalf("bundle_head = %v", payload["bundle_head"])
			}
		})
	}
}

func TestImportBundleRedactsGitOutput(t *testing.T) {
	env := newImportEnv(t)
	seedProject(t, env.store, "demo")
	env.forgejo.repoFn = func(context.Context, string, string) (forgejo.Repo, int, error) {
		return forgejo.Repo{}, 200, nil
	}
	env.git.runFn = func(workdir string, args []string) gitcli.Result {
		if args[0] == "rev-parse" {
			return gitcli.Result{Stdout: sourceCommit + "\n"}
		}
		if args[0] == "ls-remote" {
			return gitcli.Result{Code: 128, Stderr: "fatal: Authentication failed for 'https://cloudif-bot:" + "forgejo-token@git.test/cloudif/cloudiff-demo.git'"}
		}
		return gitcli.Result{}
	}
	body := bundleBody()
	status, result := env.service.ImportBundle(context.Background(),
		importHeaders("demo", "o/r", "main", sourceCommit, bundleDigest(body)),
		bytes.NewReader(body), int64(len(body)))
	if status != http.StatusBadGateway {
		t.Fatalf("status = %d body = %v", status, result)
	}
	detail := result.(map[string]any)["detail"].(map[string]any)
	stderr := detail["stderr"].(string)
	if strings.Contains(stderr, "forgejo-token") {
		t.Fatalf("token leaked in detail: %s", stderr)
	}
	if !strings.Contains(stderr, "[auth-redacted]@git.test") {
		t.Fatalf("stderr not redacted as expected: %s", stderr)
	}
}
