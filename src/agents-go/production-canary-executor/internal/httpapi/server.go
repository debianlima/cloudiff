// Package httpapi exposes the HTTP contract of the original Python executor.
//
// Routes and bodies are frozen in CONTRACT.md. Everything the Python handler
// emits — status codes, JSON keys, Cache-Control: no-store — is reproduced,
// except the documented additions (/healthz, /readyz, /metrics, 405, 413, 503).
package httpapi

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"cloudiff.local/production-canary-executor/internal/engine"
	"cloudiff.local/production-canary-executor/internal/executor"
	"cloudiff.local/production-canary-executor/internal/logging"
	"cloudiff.local/production-canary-executor/internal/metrics"
	"cloudiff.local/production-canary-executor/internal/state"
	"cloudiff.local/production-canary-executor/internal/version"
)

// Config tunes the HTTP layer.
type Config struct {
	Token        string
	MaxBodyBytes int64
	ReadyTimeout time.Duration
}

// Deps are the handler dependencies.
type Deps struct {
	Service *executor.Service
	Store   state.Store
	Engine  engine.Engine
	Metrics *metrics.Registry
	Logger  *slog.Logger
}

// Server is the http.Handler.
type Server struct {
	cfg  Config
	deps Deps
}

// New validates and returns the handler.
func New(cfg Config, deps Deps) (*Server, error) {
	if deps.Service == nil || deps.Store == nil || deps.Engine == nil {
		return nil, fmt.Errorf("httpapi: service, store and engine are required")
	}
	if deps.Metrics == nil {
		deps.Metrics = metrics.New(version.Version)
	}
	if deps.Logger == nil {
		deps.Logger = slog.Default()
	}
	if cfg.MaxBodyBytes <= 0 {
		cfg.MaxBodyBytes = 1 << 20
	}
	if cfg.ReadyTimeout <= 0 {
		cfg.ReadyTimeout = 2 * time.Second
	}
	return &Server{cfg: cfg, deps: deps}, nil
}

type recorder struct {
	http.ResponseWriter
	status int
	wrote  bool
}

func (r *recorder) WriteHeader(code int) {
	if !r.wrote {
		r.status = code
		r.wrote = true
	}
	r.ResponseWriter.WriteHeader(code)
}

func (r *recorder) Write(b []byte) (int, error) {
	if !r.wrote {
		r.status = http.StatusOK
		r.wrote = true
	}
	return r.ResponseWriter.Write(b)
}

// ServeHTTP implements http.Handler.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	op := opFor(r)
	rw := &recorder{ResponseWriter: w, status: http.StatusOK}
	traceID := logging.TraceFromHeaders(r.Header.Get)
	if traceID != "" {
		rw.Header().Set("X-Request-Id", traceID)
	}
	ctx := logging.WithTraceID(r.Context(), traceID)

	s.deps.Metrics.IncInflight(op)
	defer func() {
		s.deps.Metrics.DecInflight(op)
		s.deps.Metrics.ObserveDuration(op, time.Since(start))
		s.deps.Metrics.IncRequest(op, strconv.Itoa(rw.status))
		attrs := []any{
			"op", op,
			"method", r.Method,
			"code", rw.status,
			"duration_ms", float64(time.Since(start).Microseconds()) / 1000,
			"trace_id", traceID,
		}
		switch {
		case rw.status >= 500:
			s.deps.Logger.Warn("request", attrs...)
		case rw.status >= 400:
			s.deps.Logger.Info("request", attrs...)
		default:
			s.deps.Logger.Debug("request", attrs...)
		}
	}()

	switch r.Method {
	case http.MethodGet, http.MethodHead:
		s.handleGet(ctx, rw, r)
	case http.MethodPost:
		s.handlePost(ctx, rw, r)
	default:
		s.writeJSON(rw, http.StatusMethodNotAllowed, okError{OK: false, Error: "method_not_allowed"})
	}
}

func (s *Server) handleGet(ctx context.Context, w http.ResponseWriter, r *http.Request) {
	uri := r.URL.RequestURI()
	switch uri {
	case "/health":
		// No authentication: the Python handler answers /health before auth.
		s.writeJSON(w, http.StatusOK, HealthResponse{
			OK:            true,
			Service:       version.ServiceName,
			InternalOnly:  true,
			PublicTraffic: false,
		})
		return
	case "/healthz":
		s.writeJSON(w, http.StatusOK, livenessResponse{
			OK:            true,
			Service:       version.ServiceName,
			Version:       version.Version,
			PublicTraffic: false,
		})
		return
	case "/readyz":
		s.handleReady(ctx, w)
		return
	case "/metrics":
		s.handleMetrics(w)
		return
	}

	if !s.authorized(r) {
		s.writeJSON(w, http.StatusUnauthorized, okError{OK: false, Error: "unauthorized"})
		return
	}
	if uri != "/v1/status" {
		s.writeJSON(w, http.StatusNotFound, okError{OK: false, Error: "not_found"})
		return
	}
	status, err := s.deps.Service.Status(ctx)
	if err != nil {
		s.failExecutor(w, ctx, err)
		return
	}
	s.writeJSON(w, http.StatusOK, status)
}

func (s *Server) handlePost(ctx context.Context, w http.ResponseWriter, r *http.Request) {
	// Python checks the token before reading the body and before routing.
	if !s.authorized(r) {
		s.writeJSON(w, http.StatusUnauthorized, okError{OK: false, Error: "unauthorized"})
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, s.cfg.MaxBodyBytes))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			s.writeJSON(w, http.StatusRequestEntityTooLarge, okError{OK: false, Error: "payload_too_large"})
			return
		}
		s.writeJSON(w, http.StatusBadRequest, okError{OK: false, Error: "invalid_json"})
		return
	}
	if len(raw) == 0 {
		raw = []byte("{}")
	}
	// Syntax first, then shape. Python's json.loads accepts any JSON value and
	// the set() check rejects non-objects as invalid_request (400); a syntax
	// error is a ValueError and therefore also 400, with a normalized code here.
	var decoded any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		s.writeJSON(w, http.StatusBadRequest, okError{OK: false, Error: "invalid_json"})
		return
	}
	var payload map[string]json.RawMessage
	if err := json.Unmarshal(raw, &payload); err != nil || payload == nil {
		s.writeJSON(w, http.StatusBadRequest, okError{OK: false, Error: "invalid_request"})
		return
	}

	uri := r.URL.RequestURI()
	// Mutations are detached from client cancellation: if the broker times out
	// the deploy still completes and is recorded, instead of leaving a switched
	// container with no ledger entry. The service applies its own deadline.
	mutCtx := context.WithoutCancel(ctx)

	switch uri {
	case "/v1/deploy":
		req, fail := decodeDeploy(payload)
		if fail != nil {
			s.writeJSON(w, fail.status, fail.body)
			return
		}
		res, err := s.deps.Service.Deploy(mutCtx, req)
		if err != nil {
			s.failExecutor(w, ctx, err)
			return
		}
		s.writeJSON(w, http.StatusOK, res)
	case "/v1/rollback":
		req, fail := decodeRollback(payload)
		if fail != nil {
			s.writeJSON(w, fail.status, fail.body)
			return
		}
		res, err := s.deps.Service.Rollback(mutCtx, req)
		if err != nil {
			s.failExecutor(w, ctx, err)
			return
		}
		s.writeJSON(w, http.StatusOK, res)
	default:
		// Python parses the body first, then routes, so an unknown path with a
		// valid JSON object is a 404.
		s.writeJSON(w, http.StatusNotFound, okError{OK: false, Error: "not_found"})
	}
}

func (s *Server) handleReady(ctx context.Context, w http.ResponseWriter) {
	checks := map[string]string{}
	rctx, cancel := context.WithTimeout(ctx, s.cfg.ReadyTimeout)
	defer cancel()
	code := http.StatusOK
	if err := s.deps.Engine.Ping(rctx); err != nil {
		checks["docker"] = "error"
		code = http.StatusServiceUnavailable
	} else {
		checks["docker"] = "ok"
	}
	if _, err := s.deps.Store.Load(rctx); err != nil {
		checks["state"] = "error"
		code = http.StatusServiceUnavailable
	} else {
		checks["state"] = "ok"
	}
	s.writeJSON(w, code, readyResponse{OK: code == http.StatusOK, Version: version.Version, Checks: checks})
}

func (s *Server) handleMetrics(w http.ResponseWriter) {
	body := s.deps.Metrics.Render()
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

func (s *Server) authorized(r *http.Request) bool {
	if s.cfg.Token == "" {
		// Fail closed: a missing CLOUDIF_PRODUCTION_CANARY_TOKEN never means
		// "no auth required".
		return false
	}
	expected := "Bearer " + s.cfg.Token
	gotHash := sha256.Sum256([]byte(r.Header.Get("Authorization")))
	expHash := sha256.Sum256([]byte(expected))
	return subtle.ConstantTimeCompare(gotHash[:], expHash[:]) == 1
}

func (s *Server) writeJSON(w http.ResponseWriter, status int, body any) {
	raw, err := json.Marshal(body)
	if err != nil {
		s.deps.Logger.Error("encode_response_failed", "error", logging.Redact(err.Error()))
		status = http.StatusInternalServerError
		raw = []byte(`{"ok":false,"error":"internal_error","secrets_exposed":false}`)
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Length", strconv.Itoa(len(raw)))
	w.WriteHeader(status)
	_, _ = w.Write(raw)
}

func (s *Server) failExecutor(w http.ResponseWriter, ctx context.Context, err error) {
	var e *executor.Error
	if errors.As(err, &e) {
		switch e.Kind {
		case executor.KindValidation:
			s.writeJSON(w, http.StatusBadRequest, okError{OK: false, Error: e.Code})
			return
		case executor.KindBusy:
			w.Header().Set("Retry-After", "2")
			s.writeJSON(w, http.StatusServiceUnavailable, runtimeError{OK: false, Error: e.Code, SecretsExposed: false})
			return
		}
		s.deps.Logger.Warn("executor_failed",
			"trace_id", logging.TraceID(ctx),
			"wire", e.Wire,
			"error", logging.Redact(e.Error()),
		)
		s.writeJSON(w, http.StatusBadGateway, runtimeError{OK: false, Error: e.Wire, SecretsExposed: false})
		return
	}
	s.deps.Logger.Warn("executor_failed",
		"trace_id", logging.TraceID(ctx),
		"wire", executor.WireOperationalError,
		"error", logging.Redact(err.Error()),
	)
	s.writeJSON(w, http.StatusBadGateway, runtimeError{OK: false, Error: executor.WireOperationalError, SecretsExposed: false})
}

// HealthResponse is the original /health body.
type HealthResponse struct {
	OK            bool   `json:"ok"`
	Service       string `json:"service"`
	InternalOnly  bool   `json:"internal_only"`
	PublicTraffic bool   `json:"public_traffic"`
}

type livenessResponse struct {
	OK            bool   `json:"ok"`
	Service       string `json:"service"`
	Version       string `json:"version"`
	PublicTraffic bool   `json:"public_traffic"`
}

type readyResponse struct {
	OK      bool              `json:"ok"`
	Version string            `json:"version"`
	Checks  map[string]string `json:"checks"`
}

type okError struct {
	OK    bool   `json:"ok"`
	Error string `json:"error"`
}

type runtimeError struct {
	OK             bool   `json:"ok"`
	Error          string `json:"error"`
	SecretsExposed bool   `json:"secrets_exposed"`
}

type failure struct {
	status int
	body   any
}

func decodeDeploy(payload map[string]json.RawMessage) (executor.DeployRequest, *failure) {
	if !hasExactKeys(payload, "project_slug", "artifact_image_id", "execution_id") {
		return executor.DeployRequest{}, &failure{status: http.StatusBadRequest, body: okError{OK: false, Error: executor.CodeInvalidRequest}}
	}
	slug, ok := decodeString(payload["project_slug"])
	if !ok {
		// Python compares a non-string against SLUG and raises invalid_request.
		return executor.DeployRequest{}, &failure{status: http.StatusBadRequest, body: okError{OK: false, Error: executor.CodeInvalidRequest}}
	}
	execID, ok := decodeString(payload["execution_id"])
	if !ok {
		// Python str(value) then regex; no non-string ever matches can_<hex>.
		return executor.DeployRequest{}, &failure{status: http.StatusBadRequest, body: okError{OK: false, Error: executor.CodeInvalidExecution}}
	}
	image, ok := decodeString(payload["artifact_image_id"])
	if !ok {
		// Python re.fullmatch(None) raises TypeError -> 502.
		return executor.DeployRequest{}, &failure{status: http.StatusBadGateway, body: runtimeError{OK: false, Error: executor.WireTypeError, SecretsExposed: false}}
	}
	return executor.DeployRequest{ProjectSlug: slug, ArtifactImageID: image, ExecutionID: execID}, nil
}

func decodeRollback(payload map[string]json.RawMessage) (executor.RollbackRequest, *failure) {
	if !hasExactKeys(payload, "project_slug", "execution_id") {
		return executor.RollbackRequest{}, &failure{status: http.StatusBadRequest, body: okError{OK: false, Error: executor.CodeInvalidRequest}}
	}
	slug, ok := decodeString(payload["project_slug"])
	if !ok {
		return executor.RollbackRequest{}, &failure{status: http.StatusBadRequest, body: okError{OK: false, Error: executor.CodeInvalidRequest}}
	}
	execID, ok := decodeString(payload["execution_id"])
	if !ok {
		return executor.RollbackRequest{}, &failure{status: http.StatusBadRequest, body: okError{OK: false, Error: executor.CodeInvalidExecution}}
	}
	return executor.RollbackRequest{ProjectSlug: slug, ExecutionID: execID}, nil
}

func hasExactKeys(payload map[string]json.RawMessage, keys ...string) bool {
	if len(payload) != len(keys) {
		return false
	}
	for _, k := range keys {
		if _, ok := payload[k]; !ok {
			return false
		}
	}
	return true
}

func decodeString(raw json.RawMessage) (string, bool) {
	if len(raw) == 0 || string(raw) == "null" {
		return "", false
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", false
	}
	return s, true
}

func opFor(r *http.Request) string {
	switch r.URL.Path {
	case "/health", "/healthz":
		return "health"
	case "/readyz":
		return "readyz"
	case "/metrics":
		return "metrics"
	case "/v1/status":
		return "status"
	case "/v1/deploy":
		return "deploy"
	case "/v1/rollback":
		return "rollback"
	default:
		return "unknown"
	}
}
