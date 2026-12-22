package httpapi

import (
	"crypto/subtle"
	"net"
	"net/http"
	"strings"
)

// clientAllowed reproduces _cloudif_v110_allowed_client: loopback is always
// allowed and FORJA_ALLOWED_CLIENT adds addresses. A request from any other
// address is rejected before the token is even compared.
func (s *Server) clientAllowed(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	host = strings.TrimSpace(host)
	for _, allowed := range s.cfg.AllowedClients {
		if allowed == host {
			return true
		}
	}
	return false
}

// requestToken reproduces _cloudif_v110_received_token: X-CloudIF-Token wins,
// then Authorization: Bearer.
func requestToken(r *http.Request) string {
	if token := strings.TrimSpace(r.Header.Get("X-CloudIF-Token")); token != "" {
		return token
	}
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(auth) > 7 && strings.EqualFold(auth[:7], "bearer ") {
		return strings.TrimSpace(auth[7:])
	}
	return ""
}

// authorized reports whether the request carries the agent token and comes
// from an allowed client. An unset token denies everything (fail closed).
func (s *Server) authorized(r *http.Request) bool {
	if !s.clientAllowed(r) {
		return false
	}
	expected := strings.TrimSpace(s.cfg.Token)
	if expected == "" {
		return false
	}
	got := requestToken(r)
	if got == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(got), []byte(expected)) == 1
}

// isWebhookPath mirrors _cloudif_v114_is_webhook_path.
func isWebhookPath(path string) bool {
	return strings.HasPrefix(path, "/webhook/forgejo/") || strings.HasPrefix(path, "/webhook/komodo/")
}

// requiresProjectAuth mirrors the early auth gate: those paths are checked
// before routing, so an unauthenticated caller always receives 403.
func requiresProjectAuth(path string) bool {
	return path == "/status" || path == "/project/ensure" || strings.HasPrefix(path, "/project/")
}

func deny(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, r, http.StatusForbidden, errorBody("invalid_token"))
}
