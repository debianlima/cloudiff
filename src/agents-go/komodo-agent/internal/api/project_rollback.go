package api

import (
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// project_rollback ports cloudif_v117_komodo_project_rollback (2367) and its
// two aliases (/project/rollback, /komodo/rollback).
//
// Legacy execute mode performs three effects: it deletes matching rows from
// the legacy agent SQLite databases, removes /etc/komodo/stacks/cloudif-<slug>
// and unlinks PROJECT_STATE/<slug>.json.
//
// ADR-0002 forbids the Go agent from mutating the legacy SQLite (the file is
// owned by the Python sidecar and stays untouched until the reviewed export).
// Therefore:
//
//   - dry-run (default) is a safe, side-effect-free preview of the local paths;
//   - execute is refused fail-closed (409) before any file, SQLite or Komodo
//     effect, even when the legacy confirmation string matches.
//
// The legacy response keys (component, mode, project_slug, repo, sqlite,
// local_cleanup, remote_stack_delete) are preserved and the SQLite skip is
// explicit in the additive `sqlite_status` block.

var reV117NonSlug = regexp.MustCompile(`[^a-z0-9]+`)

// v117Slug ports _cloudif_v117_slug: lowercase, collapse non [a-z0-9] runs to
// "-", strip leading/trailing "-". An empty result is an invalid slug (unlike
// safe_slug, which would return "unknown").
func v117Slug(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	value = reV117NonSlug.ReplaceAllString(value, "-")
	return strings.Trim(value, "-")
}

// v117RepoName ports _cloudif_v117_repo_name.
func v117RepoName(slug string) string {
	slug = v117Slug(slug)
	if strings.HasPrefix(slug, "cloudif-") {
		return slug
	}
	return "cloudif-" + slug
}

func v117FirstTruthy(payload map[string]any, keys ...string) string {
	for _, key := range keys {
		if v, ok := payload[key]; ok && pyTruthy(v) {
			return strVal(v)
		}
	}
	return ""
}

func pathExists(p string) bool {
	if strings.TrimSpace(p) == "" {
		return false
	}
	_, err := os.Stat(p)
	return err == nil
}

func (s *Server) handleProjectRollback(w http.ResponseWriter, r *http.Request) {
	// Legacy _cloudif_v117_read_json treats a malformed body as an empty
	// object; readPublicationPayload keeps that behaviour and only enforces
	// the body cap.
	payload, ok := s.readPublicationPayload(w, r)
	if !ok {
		return
	}
	slug := v117Slug(v117FirstTruthy(payload, "project_slug", "slug", "project"))
	execute := false
	if v, isBool := payload["execute"].(bool); isBool && v {
		execute = true
	}
	if strings.ToLower(strVal(payload["mode"])) == "execute" {
		execute = true
	}
	confirm := strVal(payload["confirm"])

	if slug == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "project_slug inválido"})
		return
	}
	expectedConfirm := "ROLLBACK " + slug
	if execute && confirm != expectedConfirm {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"ok":               false,
			"error":            "confirmacao_invalida",
			"expected_confirm": expectedConfirm,
		})
		return
	}

	repo := v117RepoName(slug)
	stackPath := filepath.Join(s.stackRoot, "cloudif-"+slug)
	statePath := filepath.Join(s.projectStateDir, slug+".json")
	localCleanup := map[string]any{
		"stack_path":    stackPath,
		"stack_present": pathExists(stackPath),
		"state_path":    statePath,
		"state_present": pathExists(statePath),
		"stack_removed": false,
		"state_removed": false,
	}
	sqliteStatus := map[string]any{
		"skipped":       true,
		"mutated":       false,
		"authoritative": false,
		"reason":        "legacy_sqlite_is_owned_by_the_python_sidecar_and_is_never_opened_by_go",
	}

	base := map[string]any{
		"component":     "komodo-agent",
		"project_slug":  slug,
		"repo":          repo,
		"sqlite":        []any{},
		"sqlite_status": sqliteStatus,
		"local_cleanup": localCleanup,
	}

	if execute {
		// ADR-0002 fail-closed: the legacy contract requires deleting legacy
		// SQLite rows; a partial execute that only removes host paths would
		// claim a rollback that did not happen. Refuse before any effect.
		result := cloneMap(base)
		result["ok"] = false
		result["mode"] = "execute"
		result["error"] = "legacy_sqlite_rollback_not_supported"
		result["mutated"] = false
		result["message"] = "Rollback execute recusado (fail-closed): o handler legado remove linhas do SQLite do agente, que o Go não acessa nem altera. Use o sidecar Python com backup/confirmacao ou apenas o modo dry-run."
		result["remote_stack_delete"] = map[string]any{
			"attempted": false,
			"status":    "refused_fail_closed",
			"message":   "Nenhum arquivo local, linha SQLite ou stack remota foi alterado.",
		}
		writeJSON(w, http.StatusConflict, result)
		return
	}

	result := cloneMap(base)
	result["ok"] = true
	result["mode"] = "dry-run"
	result["mutated"] = false
	result["message"] = "Dry-run seguro: nenhum arquivo local, linha SQLite ou stack remota foi alterado; o modo execute é recusado fail-closed pelo Go."
	result["remote_stack_delete"] = map[string]any{
		"attempted": false,
		"status":    "dry_run",
		"message":   "O shell local da stack e o estado do agente seriam removidos no execute legado; o Go não acessa o SQLite legado e recusa o execute.",
	}
	writeJSON(w, http.StatusOK, result)
}
