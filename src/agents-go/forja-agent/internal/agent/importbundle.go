package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"cloudiff.local/agents/forja-agent/internal/domain"
	"cloudiff.local/agents/forja-agent/internal/gitcli"
	"cloudiff.local/agents/forja-agent/internal/state"
)

// ImportBundle answers POST /project/import-bundle (legacy v122).
//
// The route receives a Git bundle as the raw request body and replaces the
// target branch with it, keeping the previous head on a backup branch until
// the new head is verified. It is the only route that needs the git binary:
// a bundle cannot be applied through the Forgejo Contents API.
//
// Contract preserved from the Python implementation: header names, validation
// order and messages, the 200 idempotent short-circuit when the target head
// already equals the source commit, and the 409/422/502 error slugs.
func (s *Service) ImportBundle(ctx context.Context, headers http.Header, body io.Reader, size int64) (int, any) {
	slug := domain.SafeSlug(headers.Get("X-CloudIF-Project-Slug"))
	sourceRepo := strings.TrimSpace(headers.Get("X-CloudIF-Source-Repository"))
	branch := strings.TrimSpace(headers.Get("X-CloudIF-Source-Branch"))
	if branch == "" {
		branch = "main"
	}
	sourceCommit := strings.ToLower(strings.TrimSpace(headers.Get("X-CloudIF-Source-Commit")))
	expectedDigest := strings.ToLower(strings.TrimSpace(headers.Get("X-CloudIF-Source-SHA256")))

	result := map[string]any{
		"ok": false, "project_slug": slug, "source_repository": sourceRepo,
		"source_branch": branch, "source_commit": sourceCommit, "target_repo": "",
	}
	// Early failures return exactly the legacy shape: ok + error (+ max_bytes
	// or status). The Python code only built the full result document after
	// the project and the target repository were resolved.
	early := func(status int, code string, extra map[string]any) (int, any) {
		body := map[string]any{"ok": false, "error": code}
		for key, value := range extra {
			body[key] = value
		}
		return status, body
	}
	fail := func(status int, code string, extra map[string]any) (int, any) {
		result["error"] = code
		for key, value := range extra {
			result[key] = value
		}
		return status, result
	}

	if !domain.ValidSlug(slug) {
		return early(http.StatusBadRequest, "invalid_project_slug", nil)
	}
	if !domain.ImportSourceRe.MatchString(sourceRepo) {
		return early(http.StatusBadRequest, "invalid_source_repository", nil)
	}
	if !domain.ImportBranchRe.MatchString(branch) || strings.Contains(branch, "..") ||
		strings.HasPrefix(branch, "/") || strings.HasSuffix(branch, "/") {
		return early(http.StatusBadRequest, "invalid_source_branch", nil)
	}
	if !domain.ProposalCommitRe.MatchString(sourceCommit) {
		return early(http.StatusBadRequest, "invalid_source_commit", nil)
	}
	if !domain.SHA256Re.MatchString(expectedDigest) {
		return early(http.StatusBadRequest, "invalid_source_sha256", nil)
	}
	if size <= 0 || size > s.cfg.ImportMaxBytes {
		return early(http.StatusRequestEntityTooLarge, "invalid_bundle_size", map[string]any{"max_bytes": s.cfg.ImportMaxBytes})
	}

	doc, exists, err := s.store.Load(slug)
	if err != nil {
		s.log.WarnContext(ctx, "load project failed", "project_slug", slug, "error", err)
	}
	if !exists {
		return early(http.StatusNotFound, "project_not_found", nil)
	}
	owner := firstNonEmpty(getString(doc, "forgejo_owner"), getString(doc, "owner_user"))
	repo := firstNonEmpty(getString(doc, "repo_name"), getString(doc, "repo"), domain.RepoName(slug, s.cfg.Forgejo.Prefix))
	owner, repo = splitRepo(repo, owner)
	if owner == "" || repo == "" {
		return early(http.StatusConflict, "target_repository_not_resolved", nil)
	}
	result["target_repo"] = owner + "/" + repo

	if _, status, repoErr := s.repos.Repo(ctx, owner, repo); repoErr != nil || status != http.StatusOK {
		return early(http.StatusConflict, "target_repository_not_ready", map[string]any{"status": status})
	}

	if s.git == nil || !s.git.Available() {
		return early(http.StatusServiceUnavailable, "git_unavailable", map[string]any{
			"message": "O binário git não está disponível para importar bundles.",
		})
	}
	auth, authErr := gitcli.EphemeralAuth(s.cfg.Forgejo.URL, owner, repo, s.cfg.Forgejo.ServiceUser, s.cfg.Forgejo.Token)
	if authErr != nil {
		return early(http.StatusServiceUnavailable, "git_auth_unavailable", map[string]any{"message": authErr.Error()})
	}
	redactor := gitcli.Redactor{Token: s.cfg.Forgejo.Token, ServiceUser: s.cfg.Forgejo.ServiceUser}

	root, err := os.MkdirTemp("", "cloudif-import-bundle-")
	if err != nil {
		return fail(http.StatusInternalServerError, "source_import_internal_error", map[string]any{"detail": "tempdir"})
	}
	defer os.RemoveAll(root)

	bundlePath := filepath.Join(root, "source.bundle")
	actualDigest, copyErr := writeHashed(bundlePath, body, size)
	if copyErr != nil {
		return fail(http.StatusUnprocessableEntity, copyErr.Error(), nil)
	}
	if actualDigest != expectedDigest {
		return fail(http.StatusUnprocessableEntity, "bundle_sha256_mismatch", map[string]any{"bundle_sha256": actualDigest})
	}

	verifyRepo := filepath.Join(root, "verify.git")
	source := filepath.Join(root, "source")
	backupBranch := "cloudif-import-backup-" + sourceCommit[:12]

	run := func(workdir string, timeoutSeconds int, env []string, args ...string) gitcli.Result {
		return redactor.Redact(s.git.Run(ctx, workdir, env, time.Duration(timeoutSeconds)*time.Second, args...))
	}

	if init := run(root, 60, nil, "init", "--bare", verifyRepo); !init.OK() {
		return fail(http.StatusInternalServerError, "bundle_verify_repository_init_failed", map[string]any{"detail": init.Detail()})
	}
	if verify := run(verifyRepo, 120, nil, "bundle", "verify", bundlePath); !verify.OK() {
		return fail(http.StatusUnprocessableEntity, "invalid_git_bundle", map[string]any{"detail": verify.Detail()})
	}
	if clone := run(root, 240, nil, "clone", "--branch", branch, bundlePath, source); !clone.OK() {
		return fail(http.StatusUnprocessableEntity, "bundle_clone_failed", map[string]any{"detail": clone.Detail()})
	}
	head := run(source, 120, nil, "rev-parse", "HEAD")
	importedHead := strings.ToLower(strings.TrimSpace(head.Stdout))
	if importedHead != sourceCommit {
		return fail(http.StatusUnprocessableEntity, "source_commit_mismatch", map[string]any{"bundle_head": importedHead})
	}
	if remote := run(source, 60, nil, "remote", "add", "cloudiff-target", auth.URL); !remote.OK() {
		return fail(http.StatusInternalServerError, "source_import_internal_error", map[string]any{"detail": remote.Detail()})
	}

	lookup := run(source, 120, auth.Env, "ls-remote", "cloudiff-target", "refs/heads/"+branch)
	if !lookup.OK() {
		return fail(http.StatusBadGateway, "target_head_lookup_failed", map[string]any{"detail": lookup.Detail()})
	}
	fields := strings.Fields(strings.TrimSpace(lookup.Stdout))
	before := ""
	if len(fields) > 0 {
		before = strings.ToLower(fields[0])
	}
	result["target_before_commit"] = before

	if before == sourceCommit {
		s.saveImportState(ctx, slug, doc, sourceRepo, branch, sourceCommit)
		result["ok"] = true
		result["idempotent"] = true
		result["target_commit"] = sourceCommit
		result["message"] = "Fonte já importada; nenhuma alteração necessária."
		return http.StatusOK, result
	}

	if before != "" {
		if fetch := run(source, 180, auth.Env, "fetch", "cloudiff-target", branch+":refs/remotes/cloudiff-target/"+branch); !fetch.OK() {
			return fail(http.StatusBadGateway, "target_backup_fetch_failed", map[string]any{"detail": fetch.Detail()})
		}
		if mkref := run(source, 120, nil, "branch", "-f", backupBranch, "refs/remotes/cloudiff-target/"+branch); !mkref.OK() {
			return fail(http.StatusBadGateway, "target_backup_ref_failed", map[string]any{"detail": mkref.Detail()})
		}
		if pushBackup := run(source, 180, auth.Env, "push", "cloudiff-target", backupBranch+":"+backupBranch); !pushBackup.OK() {
			return fail(http.StatusBadGateway, "target_backup_push_failed", map[string]any{"detail": pushBackup.Detail()})
		}
		if status, err := s.repos.UpdateDefaultBranch(ctx, owner, repo, backupBranch); err != nil || (status != http.StatusOK && status != http.StatusCreated) {
			return fail(http.StatusBadGateway, "target_default_branch_switch_failed", map[string]any{"status": status})
		}
		if del := run(source, 180, auth.Env, "push", "cloudiff-target", ":"+branch); !del.OK() {
			// Best effort: put the default branch back before reporting.
			_, _ = s.repos.UpdateDefaultBranch(ctx, owner, repo, branch)
			return fail(http.StatusBadGateway, "target_branch_delete_failed", map[string]any{"detail": del.Detail()})
		}
	}

	if push := run(source, 300, auth.Env, "push", "cloudiff-target", "HEAD:"+branch); !push.OK() {
		if before != "" {
			_ = run(source, 180, auth.Env, "push", "cloudiff-target", backupBranch+":"+branch)
			_, _ = s.repos.UpdateDefaultBranch(ctx, owner, repo, branch)
		}
		return fail(http.StatusBadGateway, "target_import_push_failed", map[string]any{"detail": push.Detail()})
	}

	if status, err := s.repos.UpdateDefaultBranch(ctx, owner, repo, branch); err != nil || (status != http.StatusOK && status != http.StatusCreated) {
		return fail(http.StatusBadGateway, "target_default_branch_restore_failed", map[string]any{"status": status})
	}
	if before != "" {
		_ = run(source, 180, auth.Env, "push", "cloudiff-target", ":"+backupBranch)
	}

	final := run(source, 120, auth.Env, "ls-remote", "cloudiff-target", "refs/heads/"+branch)
	finalFields := strings.Fields(strings.TrimSpace(final.Stdout))
	targetCommit := ""
	if len(finalFields) > 0 {
		targetCommit = strings.ToLower(finalFields[0])
	}
	if targetCommit != sourceCommit {
		return fail(http.StatusBadGateway, "target_commit_verification_failed", map[string]any{"target_commit": targetCommit})
	}

	s.saveImportState(ctx, slug, doc, sourceRepo, branch, sourceCommit)
	if _, err := s.store.Event("source-import", slug, map[string]any{
		"source_repository": sourceRepo, "source_branch": branch, "source_commit": sourceCommit,
		"target_repo": owner + "/" + repo, "target_before_commit": before, "target_commit": targetCommit,
		"time": domain.Now(), "bundle_sha256": expectedDigest, "bundle_size": size,
	}); err != nil {
		s.log.WarnContext(ctx, "write source-import event failed", "project_slug", slug, "error", err)
	}

	result["ok"] = true
	result["idempotent"] = false
	result["target_commit"] = targetCommit
	result["bundle_sha256"] = expectedDigest
	result["bundle_size"] = size
	result["message"] = "Git bundle importado no Forgejo com HEAD verificado."
	return http.StatusCreated, result
}

func (s *Service) saveImportState(ctx context.Context, slug string, doc map[string]any, sourceRepo, branch, commit string) {
	if doc == nil {
		doc = state.Doc{}
	}
	doc["source_repository"] = sourceRepo
	doc["source_branch"] = branch
	doc["source_commit"] = commit
	doc["source_imported_at"] = domain.Now()
	if _, err := s.store.Save(slug, doc); err != nil {
		s.log.WarnContext(ctx, "save project after bundle import failed", "project_slug", slug, "error", err)
	}
}

// writeHashed copies exactly size bytes to path and returns their sha256.
func writeHashed(path string, body io.Reader, size int64) (string, error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return "", errors.New("source_import_internal_error")
	}
	digest := sha256.New()
	remaining := size
	for remaining > 0 {
		chunk := int64(1 << 20)
		if remaining < chunk {
			chunk = remaining
		}
		written, copyErr := io.CopyN(io.MultiWriter(file, digest), body, chunk)
		if copyErr != nil || written != chunk {
			file.Close()
			return "", errors.New("upload_truncated")
		}
		remaining -= written
	}
	if err := file.Sync(); err != nil {
		file.Close()
		return "", errors.New("source_import_internal_error")
	}
	if err := file.Close(); err != nil {
		return "", errors.New("source_import_internal_error")
	}
	return hex.EncodeToString(digest.Sum(nil)), nil
}
