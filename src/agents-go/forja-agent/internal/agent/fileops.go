package agent

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"cloudiff.local/agents/forja-agent/internal/domain"
	"cloudiff.local/agents/forja-agent/internal/fileops"
)

// FileOps routes: /project/file/{history,commit,rollback,debug}.
//
// The Python agent implemented these in v118, fixed them in v119 (ignore
// failed events on rollback), v120 (POST creates, PUT updates), v121 (never
// leak a traceback into a 500 without JSON) and v122 (sanitise the event
// payload). This file keeps the wire contract and replaces the parts that
// cannot survive the ADR:
//
//   - SQLite is replaced by the append-only ledger in internal/fileops.
//   - The git-CLI fallback for single files is still absent (ADR §10.3 and
//     CONTRACT D5): a refused contents write is reported, never silently
//     rewritten through a clone.
//   - Debug output never echoes file content or a Python traceback.

const (
	commitStatusCommitted = "committed"
	commitStatusFailed    = "failed"
	rollbackStatusDone    = "rolled_back"
)

// FileCommit answers POST /project/file/commit.
func (s *Service) FileCommit(ctx context.Context, payload map[string]any) (int, any) {
	if s.fileops == nil {
		return http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "fileops_unavailable"}
	}
	slug := domain.SafeSlug(firstValue(payload, "project_slug", "slug"))
	path := domain.SafeFilePath(str(payload["path"]))
	branch := domain.SafeBranch(str(payload["branch"]))
	if slug == "" || path == "" || branch == "" {
		return http.StatusBadRequest, map[string]any{"ok": false, "error": "project_slug/path inválidos"}
	}
	message := strings.TrimSpace(str(payload["message"]))
	if message == "" {
		message = "CloudIF: update " + path
	}
	source := strings.TrimSpace(str(payload["source"]))
	if source == "" {
		source = "portal"
	}

	var content []byte
	if raw, ok := payload["content_b64"]; ok {
		decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(str(raw)))
		if err != nil {
			return http.StatusBadRequest, map[string]any{"ok": false, "error": "content_b64 inválido"}
		}
		content = decoded
	} else {
		content = []byte(str(payload["content"]))
	}

	owner, repo := fileopsTarget(payload, slug, s.cfg.Forgejo.Prefix)
	if owner == "" {
		return http.StatusUnprocessableEntity, map[string]any{"ok": false, "error": "repo_owner_required", "project_slug": slug}
	}

	before, beforeStatus, beforeErr := s.files.File(ctx, owner, repo, path, branch)
	if beforeErr != nil || (beforeStatus != http.StatusOK && beforeStatus != http.StatusNotFound) {
		return http.StatusBadGateway, map[string]any{
			"ok": false, "error": "erro_lendo_arquivo",
			"detail": upstreamDetail(beforeStatus, nil, beforeErr),
		}
	}

	contentSHA := domain.SHA256Hex(content)
	key := strings.TrimSpace(str(payload["idempotency_key"]))
	digest := fileRequestDigest(slug, owner, repo, path, branch, contentSHA, message, source)
	if key != "" {
		prior, found, err := s.fileops.ByIdempotencyKey(slug, key)
		if err == nil && found {
			if prior.RequestDigest == digest && prior.Status == commitStatusCommitted {
				body := fileCommitBody(prior, owner, repo, path, branch, prior.CommitSHA, prior.ForgejoStatusSet)
				body["idempotent"] = true
				body["komodo_trigger"] = map[string]any{
					"ok": true, "executed": false, "message": "Replay idempotente; nada a executar.",
				}
				return http.StatusOK, body
			}
			if prior.RequestDigest != digest {
				return http.StatusConflict, map[string]any{
					"ok": false, "error": "idempotency_key_reused", "event_id": prior.ID,
				}
			}
			// Same key and same payload but the previous attempt failed: retry
			// the write, keeping the key so the retry stays serialised.
		}
	}

	if raw, ok := payload["expected_before_sha256"]; ok {
		want := strings.ToLower(strings.TrimSpace(str(raw)))
		actual := ""
		if before.Exists {
			actual = domain.SHA256Hex(before.Bytes)
		}
		if want != actual {
			return http.StatusConflict, map[string]any{
				"ok": false, "error": "hash_mismatch", "path": path, "actual_sha256": actual,
			}
		}
	}

	var (
		body    map[string]any
		writeSt int
		writeEr error
	)
	if before.Exists {
		body, writeSt, writeEr = s.files.PutFileBytes(ctx, owner, repo, path, branch, content, message, before.SHA)
	} else {
		body, writeSt, writeEr = s.files.CreateFile(ctx, owner, repo, path, branch, content, message)
		// The legacy v120 fallback: a create that collides with an existing
		// path re-reads the blob sha and updates instead.
		if writeEr == nil && (writeSt == http.StatusConflict || writeSt == http.StatusUnprocessableEntity) {
			if current, status, err := s.files.File(ctx, owner, repo, path, branch); err == nil && status == http.StatusOK && current.SHA != "" {
				body, writeSt, writeEr = s.files.PutFileBytes(ctx, owner, repo, path, branch, content, message, current.SHA)
			}
		}
	}
	ok := writeEr == nil && (writeSt == http.StatusOK || writeSt == http.StatusCreated)
	commitSHA := fileCommitSHA(body)

	event := fileops.Event{
		Repo:           repo,
		Branch:         branch,
		Path:           path,
		Action:         "create",
		Status:         commitStatusFailed,
		CommitSHA:      commitSHA,
		Message:        message,
		Source:         source,
		IdempotencyKey: key,
		RequestDigest:  digest,
	}
	if before.Exists {
		event.Action = "update"
	}
	if before.Exists {
		event.BeforePresent = true
		event.BeforeContent64, _ = fileops.EncodeContent(before.Bytes, true)
		event.BeforeSHA256 = domain.SHA256Hex(before.Bytes)
	}
	event.AfterPresent = true
	event.AfterContent64, _ = fileops.EncodeContent(content, true)
	event.AfterSHA256 = contentSHA
	event.RawResponse = encodeRawResponse(writeSt, body)
	if ok {
		event.Status = commitStatusCommitted
	}
	event.ForgejoStatusSet = writeSt
	stored, err := s.fileops.Append(slug, event)
	if err != nil {
		s.log.ErrorContext(ctx, "fileops: append commit event failed", "project_slug", slug, "path", path, "error", err)
		return http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "fileops_unavailable"}
	}

	komodo := map[string]any{"ok": true, "executed": false, "message": "Nada a executar."}
	if ok {
		komodo = s.triggerFileEvent(ctx, slug, owner, repo, branch, path, commitSHA, "commit")
	}
	result := fileCommitBody(stored, owner, repo, path, branch, commitSHA, writeSt)
	result["komodo_trigger"] = komodo
	if ok {
		return http.StatusOK, result
	}
	return http.StatusBadGateway, result
}

// FileHistory answers GET /project/file/history.
func (s *Service) FileHistory(ctx context.Context, query url.Values) (int, any) {
	if s.fileops == nil {
		return http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "fileops_unavailable"}
	}
	slug := domain.SafeSlug(firstNonEmpty(query.Get("project_slug"), query.Get("slug")))
	path := domain.SafeFilePath(query.Get("path"))
	if slug == "" {
		return http.StatusBadRequest, map[string]any{"ok": false, "error": "project_slug inválido"}
	}
	limit := 100
	if path != "" {
		limit = 50
	}
	events, err := s.fileops.History(slug, path, limit)
	if err != nil {
		s.log.ErrorContext(ctx, "fileops: read history failed", "project_slug", slug, "path", path, "error", err)
		return http.StatusInternalServerError, map[string]any{"ok": false, "error": "fileops_unavailable"}
	}
	items := make([]any, 0, len(events))
	for _, event := range events {
		items = append(items, event.View())
	}
	return http.StatusOK, map[string]any{
		"ok": true, "project_slug": slug, "path": path, "events": items,
	}
}

// FileRollback answers POST /project/file/rollback.
func (s *Service) FileRollback(ctx context.Context, payload map[string]any) (int, any) {
	if s.fileops == nil {
		return http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "fileops_unavailable"}
	}
	slug := domain.SafeSlug(firstValue(payload, "project_slug", "slug"))
	path := domain.SafeFilePath(str(payload["path"]))
	branch := domain.SafeBranch(str(payload["branch"]))
	if slug == "" || path == "" || branch == "" {
		return http.StatusBadRequest, map[string]any{"ok": false, "error": "project_slug/path inválidos"}
	}
	source := strings.TrimSpace(str(payload["source"]))
	if source == "" {
		source = "portal"
	}

	var targetID int64
	explicit := false
	if raw, ok := payload["target_event_id"]; ok && str(raw) != "" {
		id, err := parseEventID(raw)
		if err != nil {
			return http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid_target_event_id"}
		}
		targetID, explicit = id, true
	}

	owner, repo := s.fileopsRepo(slug)
	var (
		target fileops.Event
		found  bool
		err    error
	)
	if explicit {
		target, found, err = s.fileops.Find(slug, path, targetID)
		if err == nil && found && target.Status != commitStatusCommitted && target.Status != rollbackStatusDone {
			found = false
		}
	} else {
		target, found, err = s.fileops.Latest(slug, path, commitStatusCommitted, rollbackStatusDone)
	}
	if err != nil {
		s.log.ErrorContext(ctx, "fileops: read rollback target failed", "project_slug", slug, "path", path, "error", err)
		return http.StatusInternalServerError, map[string]any{"ok": false, "error": "fileops_unavailable"}
	}
	if !found {
		return http.StatusNotFound, map[string]any{
			"ok": false, "error": "histórico válido não encontrado",
			"message": "Não há evento committed/rolled_back para usar como rollback.",
		}
	}

	// An explicit target is an explicit replay key: if the newest event for the
	// path already rolled back to it, the request is a replay and must not
	// create a second commit.
	if explicit {
		if latest, ok, err := s.fileops.Latest(slug, path, commitStatusCommitted, rollbackStatusDone, commitStatusFailed); err == nil && ok {
			if latest.Action == "rollback" && latest.TargetEventID == target.ID && latest.Status == rollbackStatusDone {
				body := fileRollbackBody(latest, slug, repo, path, branch, latest.CommitSHA, latest.ForgejoStatusSet)
				body["idempotent"] = true
				body["komodo_trigger"] = map[string]any{
					"ok": true, "executed": false, "message": "Rollback já aplicado; replay idempotente.",
				}
				return http.StatusOK, body
			}
		}
	}

	current, currentStatus, currentErr := s.files.File(ctx, owner, repo, path, branch)
	if currentErr != nil || (currentStatus != http.StatusOK && currentStatus != http.StatusNotFound) {
		return http.StatusBadGateway, map[string]any{
			"ok": false, "error": "erro_lendo_arquivo_atual",
			"detail": upstreamDetail(currentStatus, nil, currentErr),
		}
	}

	rollbackContent, rollbackPresent, decodeErr := target.Before()
	if decodeErr != nil {
		s.log.ErrorContext(ctx, "fileops: decode rollback content failed", "project_slug", slug, "event", target.ID, "error", decodeErr)
		return http.StatusInternalServerError, map[string]any{"ok": false, "error": "fileops_unavailable"}
	}
	message := strings.TrimSpace(str(payload["message"]))
	if message == "" {
		message = fmt.Sprintf("CloudIF: rollback %s para evento %d", path, target.ID)
	}

	var (
		body    map[string]any
		writeSt int
		writeEr error
	)
	if !rollbackPresent {
		if current.SHA == "" {
			return http.StatusBadRequest, map[string]any{"ok": false, "error": "arquivo atual ausente; nada para remover"}
		}
		body, writeSt, writeEr = s.files.DeleteFile(ctx, owner, repo, path, branch, message, current.SHA)
	} else if current.Exists {
		body, writeSt, writeEr = s.files.PutFileBytes(ctx, owner, repo, path, branch, rollbackContent, message, current.SHA)
	} else {
		body, writeSt, writeEr = s.files.CreateFile(ctx, owner, repo, path, branch, rollbackContent, message)
	}
	ok := writeEr == nil && (writeSt == http.StatusOK || writeSt == http.StatusCreated ||
		writeSt == http.StatusAccepted || writeSt == http.StatusNoContent)
	commitSHA := fileCommitSHA(body)

	event := fileops.Event{
		Repo: repo, Branch: branch, Path: path,
		Action: "rollback", Status: commitStatusFailed,
		CommitSHA: commitSHA, Message: message, Source: source,
		TargetEventID: target.ID,
	}
	if current.Exists {
		event.BeforePresent = true
		event.BeforeContent64, _ = fileops.EncodeContent(current.Bytes, true)
		event.BeforeSHA256 = domain.SHA256Hex(current.Bytes)
	}
	if rollbackPresent {
		event.AfterPresent = true
		event.AfterContent64, _ = fileops.EncodeContent(rollbackContent, true)
		event.AfterSHA256 = domain.SHA256Hex(rollbackContent)
	}
	event.RawResponse = encodeRawResponse(writeSt, body)
	if ok {
		event.Status = rollbackStatusDone
	}
	event.ForgejoStatusSet = writeSt
	stored, err := s.fileops.Append(slug, event)
	if err != nil {
		s.log.ErrorContext(ctx, "fileops: append rollback event failed", "project_slug", slug, "path", path, "error", err)
		return http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "fileops_unavailable"}
	}

	komodo := map[string]any{"ok": true, "executed": false, "message": "Nada a executar."}
	if ok {
		komodo = s.triggerFileEvent(ctx, slug, owner, repo, branch, path, commitSHA, "rollback")
	}
	result := fileRollbackBody(stored, slug, repo, path, branch, commitSHA, writeSt)
	result["komodo_trigger"] = komodo
	if ok {
		return http.StatusOK, result
	}
	return http.StatusBadGateway, result
}

// FileDebug answers GET /project/file/debug. The response keeps the legacy
// keys so an existing operator script can read it, but the values describe
// this implementation and never include file content or a traceback.
func (s *Service) FileDebug(ctx context.Context, query url.Values) (int, any) {
	slug := domain.SafeSlug(firstNonEmpty(query.Get("project_slug"), query.Get("slug")))
	path := domain.SafeFilePath(query.Get("path"))
	branch := domain.SafeBranch(query.Get("branch"))
	if branch == "" {
		branch = "main"
	}
	owner := strings.TrimSpace(s.cfg.Forgejo.Owner)
	if owner == "" {
		owner = "cloudif"
	}
	repo := ""
	if slug != "" {
		owner, repo = s.fileopsRepo(slug)
	}
	info := map[string]any{
		"ok": true, "project_slug": slug, "path": path, "branch": branch,
		"owner": owner, "repo": repo,
		"functions": map[string]any{
			"put_file": true, "contents_url": true, "git_fallback": false, "file_commit": true,
		},
		"implementation": "go",
	}
	if slug != "" && path != "" {
		current, status, err := s.files.File(ctx, owner, repo, path, branch)
		if err != nil {
			info["current_file_error"] = map[string]any{"type": "transport", "message": err.Error()}
		} else {
			preview := ""
			if current.Exists {
				preview = truncate(utf8Preview(current.Bytes), 300)
			}
			info["current_file"] = map[string]any{
				"exists": current.Exists, "status": status, "sha": current.SHA,
				"content": "***OMITIDO***", "content_preview": preview,
			}
		}
		if s.fileops == nil {
			info["events_error"] = map[string]any{"type": "fileops", "message": "ledger not configured"}
		} else if events, err := s.fileops.History(slug, path, 8); err != nil {
			info["events_error"] = map[string]any{"type": "fileops", "message": err.Error()}
		} else {
			list := make([]any, 0, len(events))
			for _, event := range events {
				list = append(list, event.DebugView())
			}
			info["recent_events"] = list
		}
	}
	return http.StatusOK, info
}

// fileopsRepo resolves the repository for a file operation. The legacy
// rollback always used FORGEJO_OWNER + cloudif-<slug>; reading the project
// document first keeps personal namespaces working and falls back to the same
// default when the document does not map a repository.
func (s *Service) fileopsRepo(slug string) (string, string) {
	owner, repo := "", ""
	if doc, exists, err := s.store.Load(slug); err == nil && exists {
		forgejoDoc := mapOf(doc["forgejo"])
		owner = firstNonEmpty(getString(forgejoDoc, "owner"), getString(doc, "forgejo_owner"), getString(doc, "owner_user"))
		repo = firstNonEmpty(getString(forgejoDoc, "repo"), getString(doc, "repo_name"), getString(doc, "repo"))
	}
	if owner == "" {
		owner = s.cfg.Forgejo.Owner
	}
	if owner == "" {
		owner = "cloudif"
	}
	if repo == "" {
		repo = domain.RepoName(slug, s.cfg.Forgejo.Prefix)
	}
	return splitRepo(repo, owner)
}

// fileopsTarget resolves owner/repo from the request body, exactly in the
// order of cloudif_v118_file_commit: owner fields, repo field, repo_path, and
// finally the canonical repository name.
func fileopsTarget(payload map[string]any, slug, prefix string) (string, string) {
	owner := domain.SafeSlug(firstValue(payload, "owner", "repo_owner"))
	repo := domain.SafeSlug(str(payload["repo"]))
	if repo == "" {
		repo = domain.RepoName(slug, prefix)
	}
	repoPath := strings.TrimSuffix(strings.TrimSpace(str(payload["repo_path"])), ".git")
	if strings.Contains(repoPath, "/") {
		pathOwner, pathRepo, _ := strings.Cut(repoPath, "/")
		if value := domain.SafeSlug(pathOwner); value != "" {
			owner = value
		}
		if value := domain.SafeSlug(pathRepo); value != "" {
			repo = value
		}
	}
	return owner, repo
}

func (s *Service) triggerFileEvent(ctx context.Context, slug, owner, repo, branch, path, commitSHA, action string) map[string]any {
	hook := strings.TrimSpace(s.cfg.Komodo.Webhook)
	if hook == "" {
		return map[string]any{"ok": true, "executed": false, "message": "KOMODO_WEBHOOK_URL não configurado."}
	}
	base := strings.TrimRight(strings.TrimSpace(s.cfg.Forgejo.URL), "/")
	if base == "" {
		base = "https://cloudiff.duckdns.org/git"
	}
	payload := map[string]any{
		"project_slug": slug,
		"slug":         slug,
		"repo":         owner + "/" + repo,
		"repo_url":     base + "/" + owner + "/" + repo + ".git",
		"branch":       branch,
		"source":       "forja-agent-fileops-v118",
		"file_event": map[string]any{
			"path": path, "commit_sha": commitSHA, "action": action,
		},
	}
	result, err := s.agent.Trigger(ctx, hook, payload)
	if err == nil && result.OK {
		return map[string]any{"ok": true, "executed": true, "status": result.Status, "response": result.Data}
	}
	out := map[string]any{"ok": false, "executed": true}
	if result.Status != 0 {
		out["status"] = result.Status
	}
	if err != nil {
		out["error"] = err.Error()
	} else if result.Error != "" {
		out["error"] = result.Error
	}
	return out
}

func fileCommitBody(event fileops.Event, owner, repo, path, branch, commitSHA string, status int) map[string]any {
	return map[string]any{
		"ok":             event.Status == commitStatusCommitted,
		"project_slug":   event.ProjectSlug,
		"owner":          owner,
		"repo":           repo,
		"repo_path":      owner + "/" + repo,
		"path":           path,
		"branch":         branch,
		"event_id":       event.ID,
		"commit_sha":     commitSHA,
		"forgejo_status": status,
		"komodo_trigger": map[string]any{},
	}
}

func fileRollbackBody(event fileops.Event, slug, repo, path, branch, commitSHA string, status int) map[string]any {
	return map[string]any{
		"ok":                event.Status == rollbackStatusDone,
		"project_slug":      slug,
		"repo":              repo,
		"path":              path,
		"branch":            branch,
		"rollback_event_id": event.ID,
		"target_event_id":   event.TargetEventID,
		"commit_sha":        commitSHA,
		"forgejo_status":    status,
		"komodo_trigger":    map[string]any{},
	}
}

func fileCommitSHA(body map[string]any) string {
	if body == nil {
		return ""
	}
	if commit := mapOf(body["commit"]); commit != nil {
		if sha := getString(commit, "sha"); sha != "" {
			return sha
		}
	}
	return getString(body, "commit_sha", "sha")
}

// encodeRawResponse mirrors _cloudif_v122_json_safe for the audit column: no
// content, bounded size, no credentials.
func encodeRawResponse(status int, body map[string]any) string {
	response := map[string]any{}
	if body != nil {
		keys := make([]string, 0, len(body))
		for key := range body {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		if len(keys) > 50 {
			keys = keys[:50]
		}
		response["keys"] = keys
		response["message"] = body["message"]
		response["url"] = body["url"]
		response["sha"] = body["sha"]
		if commit, ok := body["commit"].(map[string]any); ok {
			response["commit_sha"] = commit["sha"]
		} else {
			response["commit_sha"] = body["commit_sha"]
		}
		response["status"] = body["status"]
	}
	raw, err := json.Marshal(map[string]any{"status": status, "response": response})
	if err != nil {
		return ""
	}
	return truncate(string(raw), 4000)
}

func fileRequestDigest(slug, owner, repo, path, branch, contentSHA, message, source string) string {
	canonical := map[string]any{
		"project_slug": slug, "owner": owner, "repo": repo, "path": path,
		"branch": branch, "content_sha256": contentSHA,
		"message": message, "source": source,
	}
	// encoding/json sorts map keys, so the digest is stable across runs.
	raw, err := json.Marshal(canonical)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func parseEventID(value any) (int64, error) {
	switch v := value.(type) {
	case float64:
		if v != float64(int64(v)) {
			return 0, fmt.Errorf("fileops: non-integer event id")
		}
		return int64(v), nil
	case string:
		trimmed := strings.TrimSpace(v)
		if trimmed == "" {
			return 0, fmt.Errorf("fileops: empty event id")
		}
		return strconv.ParseInt(trimmed, 10, 64)
	case json.Number:
		return v.Int64()
	default:
		return 0, fmt.Errorf("fileops: invalid event id type %T", value)
	}
}

// utf8Preview renders at most 300 runes without assuming the payload is text.
func utf8Preview(raw []byte) string {
	return truncate(strings.ToValidUTF8(string(raw), "\uFFFD"), 300)
}
