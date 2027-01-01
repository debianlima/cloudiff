package sealed

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Paths of the frozen wire contract.
const (
	pathHealth  = "/health"
	pathStatus  = "/v1/status"
	pathHealthz = "/healthz"
	pathReadyz  = "/readyz"
	pathMetrics = "/metrics"
)

// Canonical response bodies. These strings are byte-identical to the legacy
// Python json.dumps(..., separators=(",", ":")) output, including key order.
const (
	bodyHealth = `{"ok":true,"service":"` + ServiceName + `","project_slug":"` + ProjectSlug + `","sealed":true,"activation_allowed":false,"secrets_exposed":false}`

	bodySealed = `{"ok":false,"error":"production_target_sealed","project_slug":"` + ProjectSlug + `","sealed":true,"activation_allowed":false,"retry_after_seconds":0,"secrets_exposed":false}`

	bodyEffectsNotSupported = `{"ok":false,"error":"effects_not_supported","sealed":true,"activation_allowed":false,"secrets_exposed":false}`

	// Additive, documented in CONTRACT.md. The legacy service answered 501
	// with an HTML body for methods it did not implement.
	bodyUnsupportedMethod = `{"ok":false,"error":"unsupported_method","secrets_exposed":false}`
	bodyUnauthorized      = `{"ok":false,"error":"unauthorized","secrets_exposed":false}`

	// /v1/status is assembled around the state document so the document is
	// echoed with its own key order and formatting (compacted), as the
	// Python service did by loading and re-dumping it.
	statusPrefix = `{"ok":true,"state":`
	statusSuffix = `,"secrets_exposed":false}`
)

// liveResponse and readyResponse are the additive operations payloads.
type liveResponse struct {
	OK             bool   `json:"ok"`
	Service        string `json:"service"`
	Live           bool   `json:"live"`
	Version        string `json:"version"`
	SecretsExposed bool   `json:"secrets_exposed"`
}

type readyResponse struct {
	OK             bool   `json:"ok"`
	Service        string `json:"service"`
	Ready          bool   `json:"ready"`
	StateSource    string `json:"state_source"`
	Error          string `json:"error,omitempty"`
	SecretsExposed bool   `json:"secrets_exposed"`
}

// Server serves the sealed contract over HTTP.
type Server struct {
	cfg       Config
	store     *Store
	log       *slog.Logger
	metrics   *Metrics
	liveBody  []byte
	stateWarn stateWarner
}

// stateWarner logs a state problem once per distinct error, so a probe hitting
// /readyz every few seconds cannot flood the journal.
type stateWarner struct {
	mu   sync.Mutex
	last string
}

func (w *stateWarner) log(log *slog.Logger, snap Snapshot) {
	key := ""
	if snap.Err != nil {
		key = snap.Err.Error()
	}
	w.mu.Lock()
	changed := key != w.last
	w.last = key
	w.mu.Unlock()
	if changed && key != "" {
		log.Warn("state_unreadable", "source", string(snap.Source), "error", snap.Err)
	}
}

// New builds a server. It validates the configuration and never touches the
// state document.
func New(cfg Config, log *slog.Logger) (*Server, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	live, err := marshalJSON(liveResponse{
		OK:             true,
		Service:        ServiceName,
		Live:           true,
		Version:        Version,
		SecretsExposed: false,
	})
	if err != nil {
		return nil, fmt.Errorf("sealed: encode live payload: %w", err)
	}
	return &Server{
		cfg:      cfg,
		store:    NewStore(cfg.StatePath),
		log:      log,
		metrics:  newMetrics(),
		liveBody: live,
	}, nil
}

// Handler returns the HTTP handler. Route matching is exact against the raw
// request target (path plus query), which is what the Python service compared:
// "/health?probe=1" was not a health check, it fell through to the sealed 503.
// The single exception is the leading-slash normalization CPython applies
// before the comparison; see normalizeRequestTarget.
func (s *Server) Handler() http.Handler {
	return http.HandlerFunc(s.serveHTTP)
}

// ListenAndServe binds cfg.Addr and serves until ctx is cancelled, then drains
// in-flight requests for up to cfg.ShutdownTimeout.
func (s *Server) ListenAndServe(ctx context.Context) error {
	ln, err := net.Listen("tcp", s.cfg.Addr)
	if err != nil {
		return fmt.Errorf("sealed: listen %s: %w", s.cfg.Addr, err)
	}
	return s.Serve(ctx, ln)
}

// Serve serves an already bound listener. It returns nil on graceful shutdown.
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	httpServer := &http.Server{
		Handler:           s.Handler(),
		ReadHeaderTimeout: s.cfg.ReadHeaderTimeout,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    64 << 10,
		// Request contexts must survive SIGTERM so Shutdown can drain them.
		BaseContext: func(net.Listener) context.Context { return context.WithoutCancel(ctx) },
	}

	serveErr := make(chan error, 1)
	go func() { serveErr <- httpServer.Serve(ln) }()

	s.log.Info("listening",
		"service", ServiceName,
		"addr", ln.Addr().String(),
		"state_file", s.store.Path(),
		"version", Version,
		"token_required", s.cfg.Token != "",
	)

	select {
	case err := <-serveErr:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return fmt.Errorf("sealed: serve: %w", err)
	case <-ctx.Done():
	}

	s.log.Info("draining", "timeout", s.cfg.ShutdownTimeout.String())
	shutdownCtx, cancel := context.WithTimeout(context.Background(), s.cfg.ShutdownTimeout)
	defer cancel()
	if err := httpServer.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("sealed: shutdown: %w", err)
	}
	if err := <-serveErr; err != nil && !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("sealed: serve: %w", err)
	}
	s.log.Info("stopped")
	return nil
}

func (s *Server) serveHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	rec := &statusWriter{ResponseWriter: w, status: http.StatusOK}
	raw := r.RequestURI
	if raw == "" { // HTTP/2 requests do not carry RequestURI.
		raw = r.URL.RequestURI()
	}
	raw = normalizeRequestTarget(raw)
	route := routeLabel(raw)

	defer func() {
		elapsed := time.Since(start)
		s.metrics.observe(route, rec.status, elapsed)
		s.log.Info("request",
			"method", r.Method,
			"route", route,
			"status", rec.status,
			"bytes", rec.bytes,
			"duration_ms", float64(elapsed.Microseconds())/1000,
			"remote", r.RemoteAddr,
		)
	}()

	switch r.Method {
	case http.MethodGet:
		s.serveGET(rec, r, raw)
	case http.MethodPost:
		// The Python target refused every POST the same way; no effects exist.
		writeJSONPayload(rec, http.StatusMethodNotAllowed, bodyEffectsNotSupported)
	default:
		writeJSONPayload(rec, http.StatusNotImplemented, bodyUnsupportedMethod)
	}
}

func (s *Server) serveGET(w http.ResponseWriter, r *http.Request, raw string) {
	// Frozen legacy routes: exact match on the normalized request target,
	// query string included. "/health?probe=1" must keep answering 503.
	switch raw {
	case pathHealth:
		writeJSONPayload(w, http.StatusOK, bodyHealth)
		return
	case pathStatus:
		if !s.authorized(r) {
			writeJSONPayload(w, http.StatusUnauthorized, bodyUnauthorized)
			return
		}
		s.serveStatus(w)
		return
	}

	// Additive routes (CONTRACT.md §2). They have no legacy counterpart, so
	// they match on the path alone: a Prometheus scrape configured with
	// `params:` must not turn into the sealed 503, and /metrics?format=…
	// answered 200 before this rule existed only by accident of no one using it.
	switch requestPath(raw) {
	case pathHealthz:
		writeJSON(w, http.StatusOK, s.liveBody)
	case pathReadyz:
		s.serveReady(w)
	case pathMetrics:
		s.serveMetrics(w)
	default:
		writeJSONPayload(w, http.StatusServiceUnavailable, bodySealed)
	}
}

// normalizeRequestTarget reproduces the only normalization CPython performs
// before comparing self.path, in BaseHTTPRequestHandler.parse_request:
//
//	if self.path.startswith('//'):
//	    self.path = '/' + self.path.lstrip('/')  # Reduce to a single /
//
// Without it the legacy service answered 200 for "GET //health" (a proxy or a
// malformed monitor can emit that) while this router answered 503 — a false
// "sealed" on the health route during cutover. The normalization is applied
// once, exactly like CPython: "///health" becomes "/health" and "//" becomes
// "/", while "/health//" is left untouched and still falls through to 503.
func normalizeRequestTarget(raw string) string {
	if strings.HasPrefix(raw, "//") {
		return "/" + strings.TrimLeft(raw, "/")
	}
	return raw
}

// requestPath strips the query string without percent-decoding. Decoding would
// invent routes the legacy service never had ("/%68ealthz" answered 503 there
// and must keep answering 503 here).
func requestPath(raw string) string {
	if i := strings.IndexByte(raw, '?'); i >= 0 {
		return raw[:i]
	}
	return raw
}

// serveStatus reproduces the legacy /v1/status exactly: 200 with the state
// document inside {"ok":true,"state":…,"secrets_exposed":false}.
func (s *Server) serveStatus(w http.ResponseWriter) {
	snap := s.store.Read()
	s.metrics.recordStateRead(snap.Source)
	s.stateWarn.log(s.log, snap)

	body := make([]byte, 0, len(statusPrefix)+len(snap.Raw)+len(statusSuffix))
	body = append(body, statusPrefix...)
	body = append(body, snap.Raw...)
	body = append(body, statusSuffix...)
	writeJSON(w, http.StatusOK, body)
}

// serveReady is additive: liveness is /healthz, readiness reports whether the
// state document is usable. A missing document is ready (sealed by design); an
// unreadable or malformed document is degraded.
func (s *Server) serveReady(w http.ResponseWriter) {
	snap := s.store.Read()
	s.metrics.recordStateRead(snap.Source)

	resp := readyResponse{
		OK:             snap.Err == nil,
		Service:        ServiceName,
		Ready:          snap.Err == nil,
		StateSource:    string(snap.Source),
		SecretsExposed: false,
	}
	status := http.StatusOK
	if snap.Err != nil {
		status = http.StatusServiceUnavailable
		resp.Error = "state_unreadable"
		s.stateWarn.log(s.log, snap)
	}
	body, err := marshalJSON(resp)
	if err != nil {
		writeJSONPayload(w, http.StatusInternalServerError, `{"ok":false,"error":"internal_error","secrets_exposed":false}`)
		return
	}
	writeJSON(w, status, body)
}

func (s *Server) serveMetrics(w http.ResponseWriter) {
	body := s.metrics.render()
	h := w.Header()
	h.Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

// authorized implements the opt-in bearer token. With no token configured the
// contract is unchanged: the sealed target is protected by network policy
// (IPAddressDeny=any + allowlist), exactly as in the legacy unit.
func (s *Server) authorized(r *http.Request) bool {
	if s.cfg.Token == "" {
		return true
	}
	const prefix = "Bearer "
	header := r.Header.Get("Authorization")
	if len(header) <= len(prefix) || !strings.EqualFold(header[:len(prefix)], prefix) {
		return false
	}
	got := strings.TrimSpace(header[len(prefix):])
	return subtle.ConstantTimeCompare([]byte(got), []byte(s.cfg.Token)) == 1
}

func routeLabel(raw string) string {
	switch raw {
	case pathHealth:
		return "health"
	case pathStatus:
		return "status"
	}
	// Additive routes are matched on the path, so their label must be too;
	// otherwise /metrics?x=1 would be counted as "other" while answering 200.
	switch requestPath(raw) {
	case pathHealthz:
		return "healthz"
	case pathReadyz:
		return "readyz"
	case pathMetrics:
		return "metrics"
	default:
		return "other"
	}
}

func writeJSON(w http.ResponseWriter, status int, body []byte) {
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

func writeJSONPayload(w http.ResponseWriter, status int, payload string) {
	writeJSON(w, status, []byte(payload))
}

// statusWriter records the status code and byte count for logs and metrics.
type statusWriter struct {
	http.ResponseWriter
	status int
	bytes  int
}

func (w *statusWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	n, err := w.ResponseWriter.Write(b)
	w.bytes += n
	return n, err
}
