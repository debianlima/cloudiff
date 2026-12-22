package api

import (
	"crypto/sha256"
	"crypto/subtle"
	"net/http"
	"strings"

	"cloudiff.local/agents/komodo-agent/internal/config"
)

// AuthClass selects the credential gate for a route.
type AuthClass string

const (
	// AuthPublic routes never require a caller token.
	AuthPublic AuthClass = "public"
	// AuthAgent routes are gated by KOMODO_AGENT_TOKEN (strict mode).
	AuthAgent AuthClass = "agent"
	// AuthPublication routes are gated by KOMODO_PUBLICATION_TOKEN, as today.
	AuthPublication AuthClass = "publication"
	// AuthExecutor routes are gated by the executor proxy token, as today.
	AuthExecutor AuthClass = "executor"
)

// authorize enforces the route's auth class. It writes the rejection response
// and returns false when the request must stop.
func (s *Server) authorize(w http.ResponseWriter, r *http.Request, route Route) bool {
	switch route.Auth {
	case AuthPublic:
		return true

	case AuthPublication:
		if !s.cfg.PublicationToken.Configured() {
			s.authFailure("publication", "not_configured")
			writeJSON(w, http.StatusServiceUnavailable, errorEnvelope("auth_not_configured", map[string]any{
				"auth": "publication",
			}))
			return false
		}
		if !tokenMatches(s.cfg.PublicationToken, headerTokens(r, "X-CloudIF-Token")) {
			s.authFailure("publication", "invalid")
			writeJSON(w, http.StatusForbidden, errorEnvelope("forbidden", nil))
			return false
		}
		return true

	case AuthExecutor:
		if !s.cfg.ExecutorToken.Configured() {
			s.authFailure("executor", "not_configured")
			writeJSON(w, http.StatusServiceUnavailable, errorEnvelope("auth_not_configured", map[string]any{
				"auth": "executor",
			}))
			return false
		}
		if !tokenMatches(s.cfg.ExecutorToken, headerTokens(r, "X-CloudIF-Executor-Token")) {
			s.authFailure("executor", "invalid")
			writeJSON(w, http.StatusForbidden, errorEnvelope("forbidden", nil))
			return false
		}
		return true

	case AuthAgent:
		if s.cfg.AuthMode == config.AuthCompat && route.ReadOnly {
			return true
		}
		if !s.cfg.AgentToken.Configured() {
			s.authFailure("agent", "not_configured")
			writeJSON(w, http.StatusServiceUnavailable, errorEnvelope("auth_not_configured", map[string]any{
				"auth": "agent",
			}))
			return false
		}
		if !tokenMatches(s.cfg.AgentToken, agentTokens(r)) {
			s.authFailure("agent", "invalid")
			w.Header().Set("WWW-Authenticate", `Bearer realm="cloudiff-komodo-agent"`)
			writeJSON(w, http.StatusUnauthorized, errorEnvelope("unauthorized", nil))
			return false
		}
		return true
	}
	return true
}

func agentTokens(r *http.Request) []string {
	out := headerTokens(r, "X-CloudIF-Token")
	if v := strings.TrimSpace(r.Header.Get("X-CloudIF-Agent-Token")); v != "" {
		out = append(out, v)
	}
	return out
}

// headerTokens extracts candidate tokens from the named header and from
// Authorization: Bearer. Both legacy clients send both headers.
func headerTokens(r *http.Request, extraHeader string) []string {
	var out []string
	if extraHeader != "" {
		if v := strings.TrimSpace(r.Header.Get(extraHeader)); v != "" {
			out = append(out, v)
		}
	}
	if v := strings.TrimSpace(r.Header.Get("Authorization")); v != "" {
		if len(v) >= 7 && strings.EqualFold(v[:7], "bearer ") {
			out = append(out, strings.TrimSpace(v[7:]))
		}
	}
	return out
}

// tokenMatches compares hashes so the comparison time does not depend on the
// supplied length or on prefix equality.
func tokenMatches(expected config.Secret, candidates []string) bool {
	if !expected.Configured() || len(candidates) == 0 {
		return false
	}
	want := sha256.Sum256([]byte(expected.Reveal()))
	for _, c := range candidates {
		if c == "" {
			continue
		}
		got := sha256.Sum256([]byte(c))
		if subtle.ConstantTimeCompare(want[:], got[:]) == 1 {
			return true
		}
	}
	return false
}

func (s *Server) authFailure(class, reason string) {
	if s.metrics != nil {
		s.metrics.Inc("cloudif_komodo_agent_auth_failures_total", map[string]string{
			"class": class, "reason": reason,
		})
	}
}
