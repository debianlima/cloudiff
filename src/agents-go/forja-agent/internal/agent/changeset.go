package agent

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"cloudiff.local/agents/forja-agent/internal/domain"
)

// ArtifactStage answers POST /project/proposal/artifact/stage. The metadata
// travels in headers, exactly as the Python agent expects.
func (s *Service) ArtifactStage(ctx context.Context, header http.Header, raw []byte) (int, any) {
	s.cleanExpiredArtifacts()

	artifactID := strings.TrimSpace(header.Get("X-CloudIF-Artifact-Id"))
	slug := strings.TrimSpace(header.Get("X-CloudIF-Project-Slug"))
	digest := strings.ToLower(strings.TrimSpace(header.Get("X-CloudIF-Artifact-Sha256")))
	sizeHeader := strings.TrimSpace(header.Get("X-CloudIF-Artifact-Size"))
	if sizeHeader == "" {
		sizeHeader = "-1"
	}
	expiresHeader := strings.TrimSpace(header.Get("X-CloudIF-Artifact-Expires"))
	if expiresHeader == "" {
		expiresHeader = "0"
	}
	size, sizeErr := strconv.Atoi(sizeHeader)
	expires, expiresErr := strconv.Atoi(expiresHeader)
	if sizeErr != nil || expiresErr != nil {
		return http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid_artifact_headers"}
	}
	if !domain.ArtifactRe.MatchString(artifactID) || !domain.ValidSlug(slug) || !domain.SHA256Re.MatchString(digest) ||
		size < 0 || size > domain.ArtifactMaxBytes || size != len(raw) {
		return http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid_artifact_metadata"}
	}
	now := time.Now().Unix()
	if int64(expires) <= now || int64(expires) > now+int64(domain.ArtifactMaxTTL.Seconds()) {
		return http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid_artifact_expiry"}
	}
	actual := domain.SHA256Hex(raw)
	if !constantTimeEqual(actual, digest) {
		return http.StatusUnprocessableEntity, map[string]any{"ok": false, "error": "artifact_sha256_mismatch"}
	}
	if _, exists, err := s.store.Load(slug); err != nil || !exists {
		return http.StatusNotFound, map[string]any{"ok": false, "error": "project_not_found"}
	}

	payloadPath, metaPath := s.artifactPaths(artifactID)
	if regularFile(payloadPath) && regularFile(metaPath) {
		meta, err := readArtifactMeta(metaPath)
		if err == nil && meta.ProjectSlug == slug && meta.SHA256 == digest && meta.Size == int64(size) &&
			domain.SHA256Hex(readFileOrNil(payloadPath)) == digest {
			s.noteReplay()
			return http.StatusOK, map[string]any{
				"ok": true, "artifact_id": artifactID, "status": "staged", "idempotent": true,
				"size": size, "sha256": digest,
			}
		}
		return http.StatusConflict, map[string]any{"ok": false, "error": "artifact_stage_conflict"}
	}
	if err := writeArtifactAtomically(s.cfg.ArtifactDir, artifactID, raw, artifactMeta{
		Version: 1, ArtifactID: artifactID, ProjectSlug: slug, SHA256: digest,
		Size: int64(size), ExpiresAt: int64(expires), StagedAt: now,
	}); err != nil {
		s.log.ErrorContext(ctx, "stage artifact failed", "artifact_id", artifactID, "error", err)
		return http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "artifact_stage_failed"}
	}
	return http.StatusCreated, map[string]any{
		"ok": true, "artifact_id": artifactID, "status": "staged", "idempotent": false,
		"size": size, "sha256": digest,
	}
}

// ArtifactLoad implements domain.ArtifactLoader.
func (s *Service) ArtifactLoad(artifactID, digest string, size int64) ([]byte, error) {
	s.cleanExpiredArtifacts()
	if !domain.ArtifactRe.MatchString(artifactID) {
		return nil, &domain.ValidationError{Code: "invalid_artifact_id"}
	}
	payloadPath, metaPath := s.artifactPaths(artifactID)
	if !regularFile(payloadPath) || !regularFile(metaPath) {
		return nil, &domain.ValidationError{Code: "artifact_not_staged"}
	}
	meta, err := readArtifactMeta(metaPath)
	if err != nil {
		return nil, &domain.ValidationError{Code: "artifact_metadata_invalid"}
	}
	if meta.SHA256 != digest || meta.Size != size {
		return nil, &domain.ValidationError{Code: "artifact_binding_mismatch"}
	}
	if meta.ExpiresAt <= time.Now().Unix() {
		return nil, &domain.ValidationError{Code: "artifact_stage_expired"}
	}
	raw, err := os.ReadFile(payloadPath)
	if err != nil || int64(len(raw)) != size || !constantTimeEqual(domain.SHA256Hex(raw), digest) {
		return nil, &domain.ValidationError{Code: "artifact_integrity_failed"}
	}
	return raw, nil
}

// ChangeSetCreate answers POST /project/proposal/change-set/create.
func (s *Service) ChangeSetCreate(ctx context.Context, payload map[string]any) (int, any) {
	request, err := domain.ValidateChangeSet(payload, s.ArtifactLoad)
	if err != nil {
		code := "invalid_request"
		var validation *domain.ValidationError
		if errors.As(err, &validation) {
			code = validation.Code
		}
		return http.StatusBadRequest, map[string]any{"ok": false, "error": code}
	}
	doc, exists, loadErr := s.store.Load(request.Slug)
	if loadErr != nil {
		s.log.WarnContext(ctx, "load project failed", "project_slug", request.Slug, "error", loadErr)
	}
	if !exists {
		return http.StatusNotFound, map[string]any{"ok": false, "error": "project_not_found"}
	}
	owner, repo, repoErr := s.proposalRepo(doc, request.Slug)
	if repoErr != nil {
		return http.StatusConflict, map[string]any{"ok": false, "error": "invalid_repo_mapping"}
	}
	branch := "cloudif-proposal-" + request.ChangeSetDigest[:20]
	repoName := owner + "/" + repo

	branchStatus, callErr := s.pulls.Branch(ctx, owner, repo, branch)
	if callErr != nil {
		return http.StatusBadGateway, map[string]any{"ok": false, "error": "branch_lookup_failed"}
	}
	if branchStatus == http.StatusOK {
		if pr, ok := s.existingPull(ctx, owner, repo, branch); ok {
			s.noteReplay()
			return http.StatusOK, map[string]any{
				"ok": true, "idempotent": true, "project_slug": request.Slug, "repo": repoName,
				"base_branch": request.Base, "branch": branch, "workspace_id": request.WorkspaceID,
				"change_set_digest": request.ChangeSetDigest, "file_count": len(request.Changes),
				"pull_request": map[string]any{
					"number": pr.Number, "title": pr.Title, "draft": pr.Draft, "state": pr.State, "html_url": pr.HTMLURL,
				},
				"approval_id": request.ApprovalID, "requested_by": request.RequestedBy,
				"trace_id": request.Trace, "main_modified": false,
			}
		}
		return http.StatusConflict, map[string]any{"ok": false, "error": "proposal_branch_exists_without_pr"}
	}
	if branchStatus != http.StatusNotFound {
		return http.StatusBadGateway, map[string]any{
			"ok": false, "error": "branch_lookup_failed", "upstream_status": branchStatus,
		}
	}

	type preflightItem struct {
		Path      string `json:"path"`
		Operation string `json:"operation"`
		Exists    bool   `json:"exists"`
	}
	preflight := make([]preflightItem, 0, len(request.Changes))
	for _, change := range request.Changes {
		path := change.EffectivePath
		current, status, err := s.files.File(ctx, owner, repo, path, request.Base)
		if err != nil || (status != http.StatusOK && status != http.StatusNotFound) {
			return http.StatusBadGateway, map[string]any{"ok": false, "error": "file_lookup_failed", "path": path}
		}
		switch change.Operation {
		case "create", "mkdir":
			if current.Exists {
				return http.StatusConflict, map[string]any{"ok": false, "error": "path_already_exists", "path": path}
			}
		case "update", "delete":
			if !current.Exists {
				return http.StatusNotFound, map[string]any{"ok": false, "error": "file_not_found", "path": path}
			}
			actual := domain.SHA256Hex([]byte(current.Content))
			if !constantTimeEqual(actual, change.ExpectedSHA256) {
				return http.StatusConflict, map[string]any{
					"ok": false, "error": "hash_mismatch", "path": path, "actual_sha256": actual,
				}
			}
		}
		preflight = append(preflight, preflightItem{Path: path, Operation: change.Operation, Exists: current.Exists})
	}

	created := false
	var prNumber any
	commits := make([]any, 0, len(request.Changes))
	fail := func(code string) (int, any) {
		cleaned := false
		if created && prNumber == nil {
			if status, err := s.pulls.DeleteBranch(ctx, owner, repo, branch); err == nil &&
				(status == http.StatusOK || status == http.StatusNoContent || status == http.StatusNotFound) {
				cleaned = true
			}
		}
		return http.StatusBadGateway, map[string]any{
			"ok": false, "error": truncate(code, 120), "branch_cleaned": cleaned, "main_modified": false,
		}
	}

	branchStatus, callErr = s.pulls.CreateBranch(ctx, owner, repo, branch, request.Base)
	if callErr != nil || (branchStatus != http.StatusCreated && branchStatus != http.StatusOK) {
		return http.StatusBadGateway, map[string]any{
			"ok": false, "error": "branch_create_failed", "upstream_status": branchStatus,
		}
	}
	created = true

	for index, change := range request.Changes {
		path := change.EffectivePath
		current, status, err := s.files.File(ctx, owner, repo, path, branch)
		if err != nil || (status != http.StatusOK && status != http.StatusNotFound) {
			return fail("branch_file_lookup_failed")
		}
		message := "CloudIF change set " + strconv.Itoa(index+1) + "/" + strconv.Itoa(len(request.Changes)) + ": " + change.Operation + " " + path
		var writeStatus int
		var writeErr error
		var response map[string]any
		if change.Operation == "delete" {
			if !current.Exists {
				return fail("branch_file_not_found")
			}
			response, writeStatus, writeErr = s.files.DeleteFile(ctx, owner, repo, path, branch, message, current.SHA)
		} else {
			var raw []byte
			if change.ArtifactID != "" {
				raw, writeErr = s.ArtifactLoad(change.ArtifactID, change.ContentSHA256, change.Size)
				if writeErr != nil {
					return fail(artifactCode(writeErr))
				}
			} else {
				raw, writeErr = base64.StdEncoding.DecodeString(change.ContentBase64)
				if writeErr != nil {
					return fail("invalid_content_base64")
				}
			}
			response, writeStatus, writeErr = s.files.PutFileBytes(ctx, owner, repo, path, branch, raw, message, current.SHA)
		}
		if writeErr != nil || (writeStatus != http.StatusOK && writeStatus != http.StatusCreated && writeStatus != http.StatusNoContent) {
			return fail("change_commit_failed")
		}
		commitSHA := commitSHAFrom(response)
		commits = append(commits, map[string]any{
			"path": path, "operation": change.Operation, "commit_sha": commitSHA,
		})
	}

	title := request.Title
	if !strings.HasPrefix(title, "WIP: ") {
		title = "WIP: " + title
	}
	body := request.Description + "\n\nCloudIFF-Change-Set: " + request.ChangeSetDigest + "\nCloudIFF-Workspace: " + request.WorkspaceID
	pr, prStatus, prErr := s.pulls.CreatePull(ctx, owner, repo, request.Base, branch, title, body, true)
	if prErr != nil || (prStatus != http.StatusCreated && prStatus != http.StatusOK) || !pr.Draft {
		return fail("pull_request_failed")
	}
	prNumber = pr.Number

	files := make([]any, 0, len(commits))
	for _, item := range commits {
		commit := item.(map[string]any)
		files = append(files, map[string]any{"path": commit["path"], "operation": commit["operation"]})
	}
	result := map[string]any{
		"ok": true, "idempotent": false, "project_slug": request.Slug, "repo": repoName,
		"base_branch": request.Base, "branch": branch, "workspace_id": request.WorkspaceID,
		"change_set_digest": request.ChangeSetDigest, "archive_sha256": request.ArchiveSHA256,
		"file_count": len(request.Changes), "files": files, "commits": commits,
		"pull_request": map[string]any{
			"number": pr.Number, "title": pr.Title, "draft": pr.Draft, "state": pr.State, "html_url": pr.HTMLURL,
		},
		"approval_id": request.ApprovalID, "requested_by": request.RequestedBy,
		"trace_id": request.Trace, "main_modified": false, "secret_values_in_event": false,
	}
	s.saveEvent(ctx, "proposal-change-set", request.Slug, map[string]any{
		"project_slug": request.Slug, "repo": repoName, "branch": branch,
		"workspace_id": request.WorkspaceID, "change_set_digest": request.ChangeSetDigest,
		"file_count": len(request.Changes), "files": files, "pull_request": result["pull_request"],
		"approval_id": request.ApprovalID, "requested_by": request.RequestedBy,
		"trace_id": request.Trace, "time": domain.Now(), "content_stored": false,
	})
	return http.StatusCreated, result
}

func (s *Service) existingPull(ctx context.Context, owner, repo, branch string) (pullResult, bool) {
	pulls, status, err := s.pulls.ListPulls(ctx, owner, repo, "all", 50)
	if err != nil || status != http.StatusOK {
		return pullResult{}, false
	}
	for _, pull := range pulls {
		if pull.Head.Ref == branch {
			return pullResult{Number: pull.Number, Title: pull.Title, Draft: pull.Draft, State: pull.State, HTMLURL: pull.HTMLURL}, true
		}
	}
	return pullResult{}, false
}

// pullResult is the small projection used by the idempotent response.
type pullResult struct {
	Number  int
	Title   string
	Draft   bool
	State   string
	HTMLURL string
}

type artifactMeta struct {
	Version     int    `json:"version"`
	ArtifactID  string `json:"artifact_id"`
	ProjectSlug string `json:"project_slug"`
	SHA256      string `json:"sha256"`
	Size        int64  `json:"size"`
	ExpiresAt   int64  `json:"expires_at"`
	StagedAt    int64  `json:"staged_at"`
}

func (s *Service) artifactPaths(artifactID string) (string, string) {
	return filepath.Join(s.cfg.ArtifactDir, artifactID+".bin"), filepath.Join(s.cfg.ArtifactDir, artifactID+".json")
}

func (s *Service) cleanExpiredArtifacts() {
	entries, err := os.ReadDir(s.cfg.ArtifactDir)
	if err != nil {
		return
	}
	now := time.Now().Unix()
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".json") {
			continue
		}
		artifactID := strings.TrimSuffix(name, ".json")
		if !domain.ArtifactRe.MatchString(artifactID) {
			continue
		}
		meta, err := readArtifactMeta(filepath.Join(s.cfg.ArtifactDir, name))
		if err != nil {
			continue
		}
		if meta.ExpiresAt > now {
			continue
		}
		os.Remove(filepath.Join(s.cfg.ArtifactDir, artifactID+".bin"))
		os.Remove(filepath.Join(s.cfg.ArtifactDir, name))
	}
}

func readArtifactMeta(path string) (artifactMeta, error) {
	var meta artifactMeta
	raw, err := os.ReadFile(path)
	if err != nil {
		return meta, err
	}
	return meta, json.Unmarshal(raw, &meta)
}

func writeArtifactAtomically(dir, artifactID string, raw []byte, meta artifactMeta) error {
	payloadPath := filepath.Join(dir, artifactID+".bin")
	metaPath := filepath.Join(dir, artifactID+".json")
	encoded, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	if err := writeFileSync(payloadPath+".tmp", raw); err != nil {
		return err
	}
	if err := writeFileSync(metaPath+".tmp", encoded); err != nil {
		os.Remove(payloadPath + ".tmp")
		return err
	}
	if err := os.Rename(payloadPath+".tmp", payloadPath); err != nil {
		os.Remove(payloadPath + ".tmp")
		os.Remove(metaPath + ".tmp")
		return err
	}
	return os.Rename(metaPath+".tmp", metaPath)
}

// writeFileSync writes with 0600 and fsyncs before returning, mirroring the
// os.fsync calls in _change_set_artifact_stage.
func writeFileSync(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// regularFile rejects symlinks, directories and missing files. The Python
// agent checks payload.is_file() and payload.is_symlink() explicitly.
func regularFile(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.Mode().IsRegular()
}

func readFileOrNil(path string) []byte {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	return raw
}

func artifactCode(err error) string {
	var validation *domain.ValidationError
	if errors.As(err, &validation) {
		return validation.Code
	}
	return "artifact_not_staged"
}

func constantTimeEqual(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	var diff byte
	for i := 0; i < len(a); i++ {
		diff |= a[i] ^ b[i]
	}
	return diff == 0
}

func (s *Service) noteReplay() {
	if s.metrics != nil {
		s.metrics.IncIdempotentReplay()
	}
}
