package api

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"cloudiff.local/agents/komodo-agent/internal/forgejo"
	"cloudiff.local/agents/komodo-agent/internal/state"
)

func forgejoTimeout(d time.Duration) time.Duration {
	if d <= 0 {
		return 30 * time.Second
	}
	return d
}

// handleCommits ports GET /komodo/project/commits. It is a read-only Forgejo
// call; a Forgejo failure is an explicit 502 instead of the legacy HTTP 200
// with ok=false.
func (s *Server) handleCommits(w http.ResponseWriter, r *http.Request) {
	projectRaw := strings.TrimSpace(r.URL.Query().Get("project"))
	if projectRaw == "" {
		writeJSON(w, http.StatusBadRequest, errorEnvelope("project obrigatório", nil))
		return
	}
	limit := 20
	if raw := r.URL.Query().Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 100 {
			writeJSON(w, http.StatusBadRequest, errorEnvelope("invalid_limit", map[string]any{
				"detail": "limit must be an integer between 1 and 100",
			}))
			return
		}
		limit = n
	}
	project := state.NormalizeProject(projectRaw)
	name := project
	if !strings.HasPrefix(name, "cloudif-") {
		name = "cloudif-" + name
	}
	repoPath := "cloudif/" + name

	if s.forgejo == nil {
		writeJSON(w, http.StatusServiceUnavailable, errorEnvelope("forgejo_not_configured", nil))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), forgejoTimeout(s.cfg.Forgejo.Timeout))
	defer cancel()
	items, err := s.forgejo.Commits(ctx, "cloudif", name, limit)
	if err != nil {
		code := "forgejo_unavailable"
		status := http.StatusBadGateway
		if errors.Is(err, forgejo.ErrTokenNotConfigured) {
			code = "forgejo_token_not_configured"
			status = http.StatusServiceUnavailable
		}
		extra := map[string]any{"items": []any{}, "repo": repoPath}
		var he *forgejo.HTTPError
		if errors.As(err, &he) {
			extra["upstream_status"] = he.Status
		}
		extra["detail"] = redactError(err)
		writeJSON(w, status, errorEnvelope(code, extra))
		return
	}
	if items == nil {
		items = []forgejo.Commit{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"project": projectRaw,
		"repo":    repoPath,
		"items":   items,
	})
}
