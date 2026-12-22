package agent

import (
	"context"
	"encoding/base64"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"cloudiff.local/agents/forja-agent/internal/domain"
	"cloudiff.local/agents/forja-agent/internal/forgejo"
	"cloudiff.local/agents/forja-agent/internal/state"
)

// PrepareRelease answers POST /project/release/prepare.
func (s *Service) PrepareRelease(ctx context.Context, payload map[string]any) (int, any) {
	slug := strings.ToLower(strings.TrimSpace(firstValue(payload, "project", "project_slug")))
	version := strings.TrimSpace(str(payload["version"]))
	commit := strings.ToLower(strings.TrimSpace(firstValue(payload, "commit", "commit_sha")))
	dryRun := hasBool(payload["dry_run"], false)
	notes := truncate(str(payload["notes"]), 12000)

	if !domain.ValidSlug(slug) {
		return http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid_project"}
	}
	if !domain.ReleaseRe.MatchString(version) {
		return http.StatusBadRequest, map[string]any{
			"ok": false, "error": "invalid_version", "expected": "vMAJOR.MINOR.PATCH[-suffix]",
		}
	}
	if !domain.CommitRe.MatchString(commit) {
		return http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid_commit"}
	}
	owner, repo := s.releaseRepoParts(ctx, slug)

	status, err := s.releases.CommitExists(ctx, owner, repo, commit)
	if err != nil || status != http.StatusOK {
		return http.StatusNotFound, map[string]any{
			"ok": false, "error": "commit_not_found", "project": slug, "repo": owner + "/" + repo,
		}
	}
	migrations, ok := s.releaseMigrations(ctx, owner, repo, commit)
	if !ok {
		return http.StatusUnprocessableEntity, map[string]any{
			"ok": false, "error": "migration_bundle_failed", "detail": migrations,
		}
	}
	result := map[string]any{
		"ok": true, "dry_run": dryRun, "project": slug, "owner": owner, "repo": repo,
		"version": version, "commit": commit, "migrations": migrations,
	}
	if dryRun {
		return http.StatusOK, result
	}

	release, status, err := s.releases.ReleaseByTag(ctx, owner, repo, version)
	if err == nil && status == http.StatusOK {
		result["release_id"] = release.ID
		result["release_url"] = release.HTMLURL
		result["draft"] = release.Draft
		result["existing"] = true
		return http.StatusOK, result
	}

	body := notes
	if body == "" {
		body = "Release " + version + " preparada pelo CloudIF para o commit " + commit + "."
	}
	created, status, err := s.releases.CreateRelease(ctx, owner, repo, forgejo.ReleaseInput{
		TagName: version, TargetCommitish: commit, Name: version, Body: body, Draft: true,
	})
	if err != nil || (status != http.StatusCreated && status != http.StatusOK) {
		return http.StatusBadGateway, map[string]any{
			"ok": false, "error": "release_create_failed", "detail": upstreamDetail(status, nil, err),
		}
	}
	result["release_id"] = created.ID
	result["release_url"] = created.HTMLURL
	result["draft"] = true
	result["existing"] = false
	if _, eventErr := s.store.Event("release", slug, map[string]any{
		"version": version, "commit": commit, "release_id": created.ID, "draft": true, "time": domain.Now(),
	}); eventErr != nil {
		s.log.WarnContext(ctx, "write release event failed", "project_slug", slug, "error", eventErr)
	}
	return http.StatusCreated, result
}

// FinalizeRelease answers POST /project/release/finalize.
func (s *Service) FinalizeRelease(ctx context.Context, payload map[string]any) (int, any) {
	slug := strings.ToLower(strings.TrimSpace(firstValue(payload, "project", "project_slug")))
	version := strings.TrimSpace(str(payload["version"]))
	releaseID := strings.TrimSpace(str(payload["release_id"]))
	notes := truncate(str(payload["notes"]), 12000)

	if !domain.ValidSlug(slug) || !domain.ReleaseRe.MatchString(version) {
		return http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid_release_identity"}
	}
	owner, repo := s.releaseRepoParts(ctx, slug)
	if _, err := strconv.ParseInt(releaseID, 10, 64); err != nil || releaseID == "" {
		release, status, err := s.releases.ReleaseByTag(ctx, owner, repo, version)
		if err != nil || status != http.StatusOK {
			return http.StatusNotFound, map[string]any{"ok": false, "error": "release_not_found"}
		}
		releaseID = strconv.FormatInt(release.ID, 10)
	}
	id, err := strconv.ParseInt(releaseID, 10, 64)
	if err != nil {
		return http.StatusNotFound, map[string]any{"ok": false, "error": "release_not_found"}
	}
	update := forgejo.ReleaseUpdate{TagName: version, Name: version, Draft: false, Prerelease: false, Body: notes}
	release, status, err := s.releases.UpdateRelease(ctx, owner, repo, id, update)
	if err != nil || (status != http.StatusOK && status != http.StatusCreated) {
		return http.StatusBadGateway, map[string]any{
			"ok": false, "error": "release_finalize_failed", "detail": upstreamDetail(status, nil, err),
		}
	}
	if _, eventErr := s.store.Event("release", slug, map[string]any{
		"version": version, "release_id": releaseID, "draft": false, "time": domain.Now(),
	}); eventErr != nil {
		s.log.WarnContext(ctx, "write release event failed", "project_slug", slug, "error", eventErr)
	}
	return http.StatusOK, map[string]any{
		"ok": true, "project": slug, "version": version, "release_id": releaseID,
		"release_url": release.HTMLURL, "draft": false,
	}
}

// releaseRepoParts resolves owner/repo from the project document, mirroring
// _release_repo_parts.
func (s *Service) releaseRepoParts(ctx context.Context, slug string) (string, string) {
	doc, _, err := s.store.Load(slug)
	if err != nil {
		s.log.WarnContext(ctx, "load project failed", "project_slug", slug, "error", err)
	}
	if doc == nil {
		doc = state.Doc{}
	}
	forgejoDoc := mapOf(doc["forgejo"])
	owner := firstNonEmpty(getString(forgejoDoc, "owner"), getString(doc, "forgejo_owner"), s.cfg.Forgejo.Owner)
	repo := firstNonEmpty(getString(forgejoDoc, "repo"), domain.RepoName(slug, s.cfg.Forgejo.Prefix))
	return splitRepo(repo, owner)
}

// releaseMigrations reads supabase/migrations at the commit. The second return
// is false when the bundle must reject the release.
func (s *Service) releaseMigrations(ctx context.Context, owner, repo, commit string) (map[string]any, bool) {
	entries, status, err := s.releases.Dir(ctx, owner, repo, "supabase/migrations", commit)
	if err != nil {
		return map[string]any{"ok": false, "error": "migration_list_failed", "detail": upstreamDetail(status, nil, err)}, false
	}
	if status == http.StatusNotFound {
		return map[string]any{"ok": true, "items": []any{}, "count": 0, "total_bytes": 0}, true
	}
	if status != http.StatusOK {
		return map[string]any{"ok": false, "error": "migration_list_failed", "detail": upstreamDetail(status, nil, nil)}, false
	}
	candidates := make([]forgejo.ContentEntry, 0, len(entries))
	for _, entry := range entries {
		if entry.Type == "file" && domain.MigrationRe.MatchString(entry.Name) {
			candidates = append(candidates, entry)
		}
	}
	sort.Slice(candidates, func(i, j int) bool { return candidates[i].Name < candidates[j].Name })
	if len(candidates) > domain.ReleaseMaxMigrations {
		return map[string]any{"ok": false, "error": "too_many_migrations", "count": len(candidates)}, false
	}
	items := make([]any, 0, len(candidates))
	total := 0
	for _, entry := range candidates {
		path := entry.Path
		if path == "" {
			path = "supabase/migrations/" + entry.Name
		}
		file, status, err := s.files.File(ctx, owner, repo, path, commit)
		if err != nil || status != http.StatusOK || !file.Exists {
			// The Python agent silently emitted an empty migration when the
			// per-file fetch failed. Refusing the release is the safe
			// divergence, documented in CONTRACT.md.
			return map[string]any{
				"ok": false, "error": "migration_list_failed", "name": entry.Name,
				"detail": upstreamDetail(status, nil, err),
			}, false
		}
		raw := file.Bytes
		total += len(raw)
		if total > domain.ReleaseMaxBytes {
			return map[string]any{"ok": false, "error": "migration_bundle_too_large", "total_bytes": total}, false
		}
		items = append(items, map[string]any{
			"name":        entry.Name,
			"size":        len(raw),
			"sha256":      domain.SHA256Hex(raw),
			"content_b64": base64.StdEncoding.EncodeToString(raw),
		})
	}
	return map[string]any{"ok": true, "items": items, "count": len(items), "total_bytes": total}, true
}

// firstValue returns the first non-empty string field among keys.
func firstValue(payload map[string]any, keys ...string) string {
	for _, key := range keys {
		if value, ok := payload[key].(string); ok && strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}
