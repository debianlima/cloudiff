package agent

import (
	"context"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"cloudiff.local/agents/forja-agent/internal/domain"
	"cloudiff.local/agents/forja-agent/internal/komodo"
)

const (
	// legacyForgejoURL is the default _cloudif_v117_cfg("FORGEJO_URL", …).
	legacyForgejoURL = "https://cloudiff.duckdns.org/git"
	// legacyKomodoAgentURL is the default KOMODO_AGENT_URL used by v117.
	legacyKomodoAgentURL = "http://10.62.91.2:18098"
)

// ProjectRollback answers POST /project/rollback (the v117 route used by the
// Portal project-deletion flow). It removes the Forgejo repository, asks the
// komodo-agent to roll back the runtime and deletes the local project state.
// dry-run is the default; execute requires "confirm":"ROLLBACK <slug>".
func (s *Service) ProjectRollback(ctx context.Context, payload map[string]any) (int, any) {
	slug := domain.SafeSlug(firstValue(payload, "project_slug", "slug", "project"))
	execute := payload["execute"] == true || strings.ToLower(strings.TrimSpace(str(payload["mode"]))) == "execute"
	confirm := str(payload["confirm"])
	skipKomodo := hasBool(payload["skip_komodo"], false)

	if slug == "" {
		return http.StatusBadRequest, map[string]any{"ok": false, "error": "project_slug inválido"}
	}
	expectedConfirm := "ROLLBACK " + slug
	if execute && confirm != expectedConfirm {
		return http.StatusBadRequest, map[string]any{
			"ok": false, "error": "confirmacao_invalida", "expected_confirm": expectedConfirm,
		}
	}

	owner := strings.ToLower(strings.TrimSpace(str(payload["owner"])))
	if owner == "" {
		owner = s.cfg.Forgejo.Owner
	}
	repo := strings.TrimSpace(str(payload["repo"]))
	if repo == "" {
		repo = domain.RepoName(slug, s.cfg.Forgejo.Prefix)
	}
	ownerKind := strings.ToLower(strings.TrimSpace(str(payload["owner_kind"])))
	if ownerKind == "" {
		ownerKind = "user"
	}
	forgejoURL := s.cfg.Forgejo.URL
	if forgejoURL == "" {
		forgejoURL = legacyForgejoURL
	}
	forgejoURL = strings.TrimRight(forgejoURL, "/")
	explicitRepoURL := strings.TrimRight(strings.TrimSpace(str(payload["repo_url"])), "/")
	if explicitRepoURL != "" {
		if parsedOwner, parsedRepo, ok := repoFromURL(explicitRepoURL); ok {
			owner, repo = parsedOwner, parsedRepo
		}
	}

	result := map[string]any{
		"ok":           true,
		"component":    "forja-agent",
		"mode":         "dry-run",
		"project_slug": slug,
		"repo":         repo,
		"repo_path":    owner + "/" + repo,
		"repo_url":     firstNonEmpty(explicitRepoURL, forgejoURL+"/"+owner+"/"+repo),
		"owner_kind":   ownerKind,
		"forgejo":      map[string]any{"attempted": false, "deleted": false, "status": "dry_run"},
		"komodo":       map[string]any{"attempted": false},
	}
	if execute {
		result["mode"] = "execute"
	}

	if execute {
		if strings.TrimSpace(s.cfg.Forgejo.Token) == "" {
			result["forgejo"] = map[string]any{
				"attempted": false, "deleted": false, "status": "missing_forgejo_token",
			}
		} else {
			status, err := s.repos.DeleteRepo(ctx, owner, repo)
			forgejoResult := map[string]any{
				"attempted": true,
				"deleted":   status == http.StatusOK || status == http.StatusAccepted || status == http.StatusNoContent,
				"status":    status,
			}
			if status != http.StatusOK && status != http.StatusAccepted &&
				status != http.StatusNoContent && status != http.StatusNotFound {
				forgejoResult["response"] = upstreamDetail(status, nil, err)["data"]
			}
			if status == http.StatusNotFound {
				forgejoResult["deleted"] = true
				forgejoResult["status"] = "already_absent"
			}
			result["forgejo"] = forgejoResult
		}
	} else {
		result["forgejo"] = map[string]any{
			"attempted": false, "deleted": false, "status": "dry_run",
			"would_delete": owner + "/" + repo,
		}
	}

	komodoOK := true
	if skipKomodo {
		result["komodo"] = map[string]any{
			"attempted": false, "skipped": true, "status": "skipped",
			"reason": "runtime_already_destroyed_by_caller",
		}
	} else {
		agentURL := s.cfg.Komodo.AgentURL
		if agentURL == "" {
			agentURL = legacyKomodoAgentURL
		}
		client := komodo.New(komodo.Config{AgentURL: agentURL, Timeout: 30 * time.Second})
		call, err := client.Call(ctx, "/komodo/project/rollback", map[string]any{
			"project_slug": slug, "execute": execute, "confirm": confirm, "source": "forja-agent-v117",
		})
		status := call.Status
		result["komodo"] = map[string]any{
			"attempted": true, "status": status, "response": call.Data,
		}
		if err != nil {
			result["komodo"].(map[string]any)["error"] = err.Error()
		}
		komodoOK = status == http.StatusOK || status == http.StatusCreated || status == http.StatusAccepted
	}

	deleted := false
	if forgejo, ok := result["forgejo"].(map[string]any); ok {
		deleted = forgejo["deleted"] == true
	}
	forgejoOK := true
	if execute {
		status := result["forgejo"].(map[string]any)["status"]
		forgejoOK = deleted || status == "already_absent" || status == "missing_forgejo_token"
	}
	ok := forgejoOK && komodoOK
	result["ok"] = ok

	statePath := filepath.Join(s.cfg.StateDir, slug+".json")
	present := false
	if _, err := os.Stat(statePath); err == nil {
		present = true
	}
	removed := false
	if execute && ok && present {
		if err := s.store.Delete(slug); err == nil {
			removed = true
		}
	}
	result["local_state"] = map[string]any{"path": statePath, "present": present, "removed": removed}

	if ok {
		return http.StatusOK, result
	}
	return http.StatusInternalServerError, result
}

// repoFromURL extracts owner/repo from a Forgejo URL, skipping a "/git" prefix
// segment, exactly like the v117 inline parser.
func repoFromURL(raw string) (string, string, bool) {
	parsed, err := url.Parse(raw)
	if err != nil {
		return "", "", false
	}
	parts := make([]string, 0, 4)
	for _, part := range strings.Split(parsed.Path, "/") {
		if part != "" {
			parts = append(parts, part)
		}
	}
	for index, part := range parts {
		if part == "git" {
			parts = parts[index+1:]
			break
		}
	}
	if len(parts) < 2 {
		return "", "", false
	}
	return parts[len(parts)-2], strings.TrimSuffix(parts[len(parts)-1], ".git"), true
}
