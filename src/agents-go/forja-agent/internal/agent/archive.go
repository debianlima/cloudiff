package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"cloudiff.local/agents/forja-agent/internal/domain"
)

var (
	// archiveSlugRe is _CLOUDIF_ARCHIVE_SLUG_RE: 1-63 chars, unlike SLUG_RE
	// which demands at least two.
	archiveSlugRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,62}$`)
	// archiveRefRe is _CLOUDIF_ARCHIVE_REF_RE.
	archiveRefRe = regexp.MustCompile(`^[A-Za-z0-9._/-]{1,128}$`)
)

// Archive is a fully received repository tarball, ready to be streamed.
type Archive struct {
	Path    string
	Size    int64
	SHA256  string
	Project string
	Ref     string
}

// ProjectArchive answers GET /project/archive?slug=&ref=. It mirrors the
// Python handler: validate, fetch from Forgejo into a temporary file, verify
// the gzip magic and the size ceiling, then hand the file to the HTTP layer.
func (s *Service) ProjectArchive(ctx context.Context, query url.Values) (*Archive, int, any) {
	slug := strings.TrimSpace(query.Get("slug"))
	ref := strings.TrimSpace(query.Get("ref"))
	if ref == "" {
		ref = "main"
	}
	if !archiveSlugRe.MatchString(slug) || !archiveRefRe.MatchString(ref) ||
		strings.Contains(ref, "..") || strings.HasPrefix(ref, "/") || strings.HasSuffix(ref, "/") {
		return nil, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid_request"}
	}
	doc, exists, err := s.store.Load(slug)
	if err != nil {
		s.log.WarnContext(ctx, "load project failed", "project_slug", slug, "error", err)
	}
	if !exists {
		return nil, http.StatusNotFound, map[string]any{"ok": false, "error": "project_not_found"}
	}
	forgejoDoc := mapOf(doc["forgejo"])
	owner := firstNonEmpty(getString(forgejoDoc, "owner"), getString(doc, "forgejo_owner"), s.cfg.Forgejo.Owner)
	repo := firstNonEmpty(getString(forgejoDoc, "repo"), domain.RepoName(slug, s.cfg.Forgejo.Prefix))
	owner, repo = splitRepo(repo, owner)
	if !archiveSlugRe.MatchString(owner) || !archiveSlugRe.MatchString(repo) {
		return nil, http.StatusConflict, map[string]any{"ok": false, "error": "invalid_repo_mapping"}
	}
	if strings.TrimSpace(s.cfg.Forgejo.URL) == "" || strings.TrimSpace(s.cfg.Forgejo.Token) == "" {
		return nil, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "forgejo_not_configured"}
	}

	response, err := s.archives.Archive(ctx, owner, repo, ref)
	if err != nil {
		s.log.WarnContext(ctx, "forgejo archive failed", "repo", owner+"/"+repo, "ref", ref, "error", err)
		return nil, http.StatusBadGateway, map[string]any{"ok": false, "error": "archive_unavailable"}
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusNotFound {
		return nil, http.StatusNotFound, map[string]any{
			"ok": false, "error": "archive_unavailable", "upstream_status": response.StatusCode,
		}
	}
	if response.StatusCode != http.StatusOK {
		return nil, http.StatusBadGateway, map[string]any{
			"ok": false, "error": "archive_unavailable", "upstream_status": response.StatusCode,
		}
	}

	temp, err := os.CreateTemp(s.cfg.ArtifactDir, ".archive-*")
	if err != nil {
		return nil, http.StatusBadGateway, map[string]any{"ok": false, "error": "archive_unavailable"}
	}
	path := temp.Name()
	cleanup := func() {
		temp.Close()
		os.Remove(path)
	}
	if err := temp.Chmod(0o600); err != nil {
		cleanup()
		return nil, http.StatusBadGateway, map[string]any{"ok": false, "error": "archive_unavailable"}
	}
	hasher := sha256.New()
	limited := io.LimitReader(response.Body, s.cfg.ArchiveMaxBytes+1)
	total, copyErr := io.Copy(io.MultiWriter(temp, hasher), limited)
	if copyErr != nil {
		cleanup()
		return nil, http.StatusBadGateway, map[string]any{"ok": false, "error": "archive_unavailable"}
	}
	if total > s.cfg.ArchiveMaxBytes {
		cleanup()
		return nil, http.StatusRequestEntityTooLarge, map[string]any{"ok": false, "error": "archive_too_large"}
	}
	if total < 2 || !looksLikeGzip(path) {
		cleanup()
		return nil, http.StatusBadGateway, map[string]any{"ok": false, "error": "invalid_archive"}
	}
	if err := temp.Sync(); err != nil {
		cleanup()
		return nil, http.StatusBadGateway, map[string]any{"ok": false, "error": "archive_unavailable"}
	}
	if err := temp.Close(); err != nil {
		os.Remove(path)
		return nil, http.StatusBadGateway, map[string]any{"ok": false, "error": "archive_unavailable"}
	}
	return &Archive{
		Path: path, Size: total, SHA256: hex.EncodeToString(hasher.Sum(nil)),
		Project: slug, Ref: ref,
	}, http.StatusOK, nil
}

// looksLikeGzip checks the two magic bytes without loading the file.
func looksLikeGzip(path string) bool {
	file, err := os.Open(filepath.Clean(path))
	if err != nil {
		return false
	}
	defer file.Close()
	buf := make([]byte, 2)
	if _, err := io.ReadFull(file, buf); err != nil {
		return false
	}
	return buf[0] == 0x1f && buf[1] == 0x8b
}
