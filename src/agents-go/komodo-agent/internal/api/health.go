package api

import (
	"context"
	"net"
	"net/http"
	"strconv"
	"time"

	"cloudiff.local/agents/komodo-agent/internal/config"
	"cloudiff.local/agents/komodo-agent/internal/version"
)

func legacyNow() string { return time.Now().Format("2006-01-02T15:04:05-0700") }

// handleHealthLegacy preserves the legacy /health payload while no longer
// performing a Komodo authentication on the request path. The auth fields come
// from the background probe; liveness never depends on Komodo.
func (s *Server) handleHealthLegacy(w http.ResponseWriter, _ *http.Request) {
	snap, ok := s.cachedAuth(10 * time.Minute)
	authOK := false
	method := ""
	message := "probe_pending"
	if ok {
		authOK = snap.Result.OK
		method = snap.Result.Method
		message = snap.Result.Message
	}
	body := map[string]any{
		"ok":                 true,
		"service":            "cloudif-komodo-agent",
		"implementation":     "go",
		"version":            version.Version,
		"contract":           version.Contract,
		"time":               legacyNow(),
		"bind":               s.bind(),
		"komodo_core_url":    s.cfg.Komodo.CoreURL,
		"auth_method_config": s.cfg.Komodo.MethodConfig,
		"auth_mode":          string(s.cfg.AuthMode),
		"master_auth_ok":     authOK,
		"master_method":      method,
		"master_message":     message,
	}
	if ok {
		body["auth_probe_age_seconds"] = int(time.Since(snap.At).Seconds())
	}
	writeJSON(w, http.StatusOK, body)
}

func (s *Server) bind() string {
	return net.JoinHostPort(s.cfg.Host, strconv.Itoa(s.cfg.Port))
}

// handleHealthz is pure liveness: no dependency, no auth, no state.
func (s *Server) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":             true,
		"status":         "live",
		"time":           legacyNow(),
		"version":        version.Version,
		"contract":       version.Contract,
		"uptime_seconds": int(time.Since(s.started).Seconds()),
	})
}

type readinessComponent struct {
	OK       bool   `json:"ok"`
	Error    string `json:"error,omitempty"`
	Detail   string `json:"detail,omitempty"`
	Required bool   `json:"required"`
}

// handleReadyz reports dependency readiness separately from liveness.
func (s *Server) handleReadyz(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	components := map[string]readinessComponent{}

	// 1. Agent auth configuration.
	authComp := readinessComponent{OK: true, Required: true}
	if s.cfg.AuthMode == config.AuthStrict && !s.cfg.AgentToken.Configured() {
		authComp.OK = false
		authComp.Error = "auth_not_configured"
		authComp.Detail = "KOMODO_AGENT_TOKEN is unset in strict mode"
	}
	components["auth"] = authComp

	// 2. Komodo credentials and connectivity (cached at most 30s, then live).
	komodoComp := readinessComponent{Required: true}
	switch {
	case s.komodo == nil:
		komodoComp.Error = "not_configured"
	case s.komodo.AuthMethod() == "none":
		komodoComp.Error = "auth_not_configured"
	default:
		snap, fresh := s.cachedAuth(30 * time.Second)
		if !fresh {
			pctx, cancel := context.WithTimeout(ctx, 6*time.Second)
			res := s.komodo.CheckAuth(pctx)
			cancel()
			s.storeAuthSnapshot(res)
			snap = authSnapshot{Result: res, At: time.Now()}
		}
		komodoComp.OK = snap.Result.OK
		if !snap.Result.OK {
			komodoComp.Error = snap.Result.Message
			if komodoComp.Error == "" {
				komodoComp.Error = "unavailable"
			}
		}
	}
	components["komodo"] = komodoComp
	s.metrics.SetGauge("cloudif_komodo_agent_ready", map[string]string{"component": "komodo"}, boolGauge(komodoComp.OK))

	// 3. Audit state. Only an authoritative backend is allowed to report ready:
	// JSONL/memory are forensic fallbacks, not a cutover ledger.
	stateComp := readinessComponent{Required: true}
	if s.store == nil {
		stateComp.Error = "not_configured"
	} else {
		pctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		err := s.store.Ping(pctx)
		cancel()
		stateComp.OK = err == nil && s.store.Authoritative()
		switch {
		case err != nil:
			stateComp.Error = "unavailable"
			stateComp.Detail = redactError(err)
		case !s.store.Authoritative():
			stateComp.Error = "non_authoritative_state"
			stateComp.Detail = "state mode " + s.store.Mode() + " is not a cutover ledger"
		}
	}
	components["state"] = stateComp
	s.metrics.SetGauge("cloudif_komodo_agent_ready", map[string]string{"component": "state"}, boolGauge(stateComp.OK))
	s.metrics.SetGauge("cloudif_komodo_agent_ready", map[string]string{"component": "auth"}, boolGauge(authComp.OK))

	ok := authComp.OK && komodoComp.OK && stateComp.OK
	body := map[string]any{
		"ok":         ok,
		"status":     map[bool]string{true: "ready", false: "not_ready"}[ok],
		"degraded":   !s.storeAuthoritative(),
		"time":       legacyNow(),
		"components": components,
		"warnings":   nonNilStrings(s.warnings),
		"state": map[string]any{
			"mode":          s.storeMode(),
			"authoritative": s.storeAuthoritative(),
		},
	}
	if !ok {
		for _, name := range []string{"auth", "komodo", "state"} {
			if c := components[name]; !c.OK {
				body["dep"] = name
				body["error"] = c.Error
				break
			}
		}
		writeJSON(w, http.StatusServiceUnavailable, body)
		return
	}
	writeJSON(w, http.StatusOK, body)
}

func (s *Server) storeMode() string {
	if s.store == nil {
		return "none"
	}
	return s.store.Mode()
}

func (s *Server) storeAuthoritative() bool {
	return s.store != nil && s.store.Authoritative()
}

func nonNilStrings(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}
