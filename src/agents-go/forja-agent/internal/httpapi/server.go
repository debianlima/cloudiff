package httpapi

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net/http"
	"runtime/debug"
	"strings"
	"time"

	"cloudiff.local/agents/forja-agent/internal/agent"
	"cloudiff.local/agents/forja-agent/internal/config"
	"cloudiff.local/agents/forja-agent/internal/obs"
)

// Server is the HTTP front end of the forja-agent.
type Server struct {
	cfg     config.Config
	svc     *agent.Service
	log     *slog.Logger
	metrics *obs.Metrics
	started time.Time
}

// New builds the server.
func New(cfg config.Config, svc *agent.Service, log *slog.Logger, metrics *obs.Metrics) *Server {
	if log == nil {
		log = slog.Default()
	}
	if metrics == nil {
		metrics = obs.NewMetrics(config.Version)
	}
	return &Server{cfg: cfg, svc: svc, log: log, metrics: metrics, started: time.Now()}
}

// Handler returns the root handler.
func (s *Server) Handler() http.Handler { return http.HandlerFunc(s.serve) }

// recorder captures the status code so metrics can label the response.
type recorder struct {
	http.ResponseWriter
	status int
}

func (r *recorder) WriteHeader(code int) {
	if r.status == 0 {
		r.status = code
	}
	r.ResponseWriter.WriteHeader(code)
}

func (r *recorder) Write(data []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	return r.ResponseWriter.Write(data)
}

func statusOf(w http.ResponseWriter) int {
	if rec, ok := w.(*recorder); ok && rec.status != 0 {
		return rec.status
	}
	return http.StatusOK
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	rec := &recorder{ResponseWriter: w}
	w = rec
	traceID := newTraceID()
	ctx := obs.WithTrace(r.Context(), traceID)
	ctx, cancel := context.WithTimeout(ctx, requestTimeout(r.URL.Path, s.cfg.RequestTimeout))
	defer cancel()
	route := canonicalRoute(r.Method, r.URL.Path)
	started := time.Now()
	s.metrics.IncInflight()
	defer s.metrics.DecInflight()

	defer func() {
		if recovered := recover(); recovered != nil {
			s.log.ErrorContext(ctx, "panic serving request", "trace_id", traceID, "route", route,
				"panic", fmt.Sprint(recovered), "stack", string(debug.Stack()))
			writeJSON(w, r, http.StatusInternalServerError, errorBody("internal_error"))
		}
		s.metrics.Observe(route, statusOf(w), time.Since(started))
		s.log.InfoContext(ctx, "request",
			"trace_id", traceID, "method", r.Method, "path", r.URL.Path,
			"remote", r.RemoteAddr, "status", statusOf(w), "duration_ms", time.Since(started).Milliseconds())
	}()

	switch r.Method {
	case http.MethodHead:
		s.handleHead(w, r)
	case http.MethodGet:
		s.handleGet(ctx, w, r)
	case http.MethodPost:
		s.handlePost(ctx, w, r)
	default:
		// The Python server answers 501 for unsupported verbs.
		writeJSON(w, r, http.StatusNotImplemented, errorBody("method_not_allowed"))
	}
}

// requestTimeout gives the multi-commit routes their own budget; everything
// else uses FORJA_REQUEST_TIMEOUT.
func requestTimeout(path string, base time.Duration) time.Duration {
	switch canonicalPath(path) {
	case "/project/proposal/change-set/create":
		return 5 * time.Minute
	case "/project/import-bundle":
		// A 256 MiB bundle plus bundle verify, clone and push.
		return 10 * time.Minute
	case "/project/ensure", "/project/release/prepare", "/project/release/finalize", "/project/membership/reconcile",
		"/project/rollback", "/project/archive", "/project/file/commit", "/project/file/rollback":
		if base < 2*time.Minute {
			return 2 * time.Minute
		}
	}
	return base
}

// bodyLimit raises the JSON ceiling for routes that legitimately carry a file
// body: a change set or a single-file commit can exceed the default 1 MiB.
func bodyLimit(path string, cfg config.Config) int64 {
	switch canonicalPath(path) {
	case "/project/proposal/change-set/create", "/project/file/commit":
		return cfg.ArtifactMaxBytes
	}
	return cfg.MaxBodyBytes
}

func (s *Server) handleHead(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/health") {
		writeJSON(w, r, http.StatusOK, map[string]any{"ok": true, "service": "cloudif-forja-agent-v4"})
		return
	}
	writeJSON(w, r, http.StatusNotFound, map[string]any{"ok": false})
}

func (s *Server) handleGet(ctx context.Context, w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path

	// New operational endpoints, additive to the legacy contract.
	switch path {
	case "/healthz":
		writeJSON(w, r, http.StatusOK, map[string]any{
			"ok": true, "service": "cloudif-forja-agent", "version": config.Version,
			"uptime_seconds": int(time.Since(s.started).Seconds()),
		})
		return
	case "/readyz":
		if err := s.ready(); err != nil {
			writeJSON(w, r, http.StatusServiceUnavailable, map[string]any{
				"ok": false, "checks": map[string]any{"state_dir": err.Error()},
			})
			return
		}
		writeJSON(w, r, http.StatusOK, map[string]any{"ok": true, "checks": map[string]any{"state_dir": "ok"}})
		return
	case "/metrics":
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(s.metrics.Render()))
		return
	}

	if requiresProjectAuth(path) && !isWebhookPath(path) && !s.authorized(r) {
		deny(w, r)
		return
	}

	switch path {
	case "/project/archive":
		s.handleArchive(ctx, w, r)
		return
	case "/project/file/history":
		status, body := s.svc.FileHistory(ctx, r.URL.Query())
		writeJSON(w, r, status, body)
		return
	case "/project/file/debug":
		status, body := s.svc.FileDebug(ctx, r.URL.Query())
		writeJSON(w, r, status, body)
		return
	case "/project/proposals":
		status, body := s.svc.ProposalList(ctx, r.URL.Query())
		writeJSON(w, r, status, body)
		return
	case "/project/proposal":
		status, body := s.svc.ProposalGet(ctx, r.URL.Query())
		writeJSON(w, r, status, body)
		return
	case "/health":
		writeJSON(w, r, http.StatusOK, map[string]any{"ok": true, "service": "cloudif-forja-agent-v4", "time": now()})
		return
	}

	if !isWebhookPath(path) && !s.authorized(r) {
		deny(w, r)
		return
	}

	switch path {
	case "/status":
		status, body := s.svc.Status(ctx)
		writeJSON(w, r, status, body)
	case "/projects":
		status, body := s.svc.Projects(ctx)
		writeJSON(w, r, status, body)
	case "/project/status":
		status, body := s.svc.ProjectStatus(ctx, strings.TrimSpace(r.URL.Query().Get("slug")))
		writeJSON(w, r, status, body)
	// Short aliases (documented as additive in CONTRACT.md).
	case "/proposals":
		status, body := s.svc.ProposalList(ctx, r.URL.Query())
		writeJSON(w, r, status, body)
	case "/proposal":
		status, body := s.svc.ProposalGet(ctx, r.URL.Query())
		writeJSON(w, r, status, body)
	default:
		writeJSON(w, r, http.StatusNotFound, errorBody("not_found"))
	}
}

func (s *Server) handlePost(ctx context.Context, w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	route := canonicalPath(path)

	if requiresProjectAuth(route) && !isWebhookPath(path) && !s.authorized(r) {
		deny(w, r)
		return
	}

	if strings.HasPrefix(path, "/webhook/forgejo/") {
		slug := strings.TrimPrefix(path, "/webhook/forgejo/")
		raw, err := readRaw(r, s.cfg.MaxBodyBytes*8)
		if err != nil {
			writeJSON(w, r, http.StatusRequestEntityTooLarge, errorBody("body_too_large"))
			return
		}
		status, body := s.svc.ForgejoWebhook(ctx, slug, r.Header, raw)
		writeJSON(w, r, status, body)
		return
	}
	if strings.HasPrefix(path, "/webhook/komodo/") {
		slug := strings.TrimPrefix(path, "/webhook/komodo/")
		raw, err := readRaw(r, s.cfg.MaxBodyBytes*8)
		if err != nil {
			writeJSON(w, r, http.StatusRequestEntityTooLarge, errorBody("body_too_large"))
			return
		}
		status, body := s.svc.KomodoWebhook(ctx, slug, r.URL.Query(), r.Header, raw)
		writeJSON(w, r, status, body)
		return
	}

	if !s.authorized(r) {
		deny(w, r)
		return
	}

	// The artifact staging route carries its metadata in headers and a raw
	// body, so it must not be JSON-decoded.
	if route == "/project/proposal/artifact/stage" {
		raw, err := readRaw(r, s.cfg.ArtifactMaxBytes)
		if err != nil {
			writeJSON(w, r, http.StatusRequestEntityTooLarge, errorBody("artifact_too_large"))
			return
		}
		status, body := s.svc.ArtifactStage(ctx, r.Header, raw)
		writeJSON(w, r, status, body)
		return
	}

	// The bundle import is the second raw-body route: the payload is a Git
	// bundle whose size and digest come from headers.
	if route == "/project/import-bundle" {
		status, body := s.svc.ImportBundle(ctx, r.Header, r.Body, r.ContentLength)
		writeJSON(w, r, status, body)
		return
	}

	payload, ok := readJSON(w, r, bodyLimit(path, s.cfg))
	if !ok {
		return
	}

	switch route {
	case "/project/ensure":
		status, body := s.svc.EnsureProject(ctx, payload)
		writeJSON(w, r, status, body)
	case "/project/rollback":
		status, body := s.svc.ProjectRollback(ctx, payload)
		writeJSON(w, r, status, body)
	case "/project/file/commit":
		status, body := s.svc.FileCommit(ctx, payload)
		writeJSON(w, r, status, body)
	case "/project/file/rollback":
		status, body := s.svc.FileRollback(ctx, payload)
		writeJSON(w, r, status, body)
	case "/forgejo/ensure-repo":
		status, body := s.svc.EnsureRepo(ctx, payload)
		writeJSON(w, r, status, body)
	case "/forgejo/ensure-webhook":
		status, body := s.svc.EnsureWebhook(ctx, payload)
		writeJSON(w, r, status, body)
	case "/komodo/ensure-webhook":
		status, body := s.svc.EnsureKomodoWebhook(ctx, payload)
		writeJSON(w, r, status, body)
	case "/komodo/trigger":
		status, body := s.svc.TriggerKomodo(ctx, payload)
		writeJSON(w, r, status, body)
	case "/project/release/prepare":
		status, body := s.svc.PrepareRelease(ctx, payload)
		writeJSON(w, r, status, body)
	case "/project/release/finalize":
		status, body := s.svc.FinalizeRelease(ctx, payload)
		writeJSON(w, r, status, body)
	case "/identity/lookup":
		status, body := s.svc.IdentityLookup(ctx, payload)
		writeJSON(w, r, status, body)
	case "/project/membership/reconcile":
		status, body := s.svc.MembershipReconcile(ctx, payload)
		writeJSON(w, r, status, body)
	case "/project/proposal/create":
		status, body := s.svc.ProposalCreate(ctx, payload)
		writeJSON(w, r, status, body)
	case "/project/proposal/ready-for-review":
		status, body := s.svc.ProposalReadyForReview(ctx, payload)
		writeJSON(w, r, status, body)
	case "/project/proposal/close":
		status, body := s.svc.ProposalClose(ctx, payload)
		writeJSON(w, r, status, body)
	case "/project/proposal/delete-branch":
		status, body := s.svc.ProposalDeleteBranch(ctx, payload)
		writeJSON(w, r, status, body)
	case "/project/proposal/action":
		status, body := s.svc.ProposalAction(ctx, payload)
		writeJSON(w, r, status, body)
	case "/project/proposal/merge":
		status, body := s.svc.ProposalMergeRoute(ctx, payload)
		writeJSON(w, r, status, body)
	case "/project/proposal/change-set/create":
		status, body := s.svc.ChangeSetCreate(ctx, payload)
		writeJSON(w, r, status, body)
	default:
		writeJSON(w, r, http.StatusNotFound, errorBody("not_found"))
	}
}

func (s *Server) ready() error {
	return s.svc.Ready()
}

// canonicalPath maps the documented short aliases onto the legacy paths.
// /komodo/* is already the legacy prefix and is not rewritten.
func canonicalPath(path string) string {
	switch {
	case path == "/proposals":
		return "/project/proposals"
	case path == "/proposal":
		return "/project/proposal"
	case strings.HasPrefix(path, "/proposal/"):
		return "/project" + path
	case strings.HasPrefix(path, "/release/"):
		return "/project" + path
	default:
		return path
	}
}

func now() string { return time.Now().Format("2006-01-02T15:04:05") }

func newTraceID() string {
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		return "trace-unavailable"
	}
	return hex.EncodeToString(buf)
}
