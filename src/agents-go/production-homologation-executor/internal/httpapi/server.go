// Package httpapi serves the frozen v1 HTTP contract of the
// production-homologation executor.
package httpapi

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"time"

	"cloudiff.dev/agents/production-homologation-executor/internal/domain"
	"cloudiff.dev/agents/production-homologation-executor/internal/metrics"
)

// Service is the executor behaviour behind the HTTP surface.
type Service interface {
	Deploy(ctx context.Context, req domain.DeployRequest) (domain.DeployOutcome, error)
	Rollback(ctx context.Context, req domain.RollbackRequest) (domain.RollbackResponse, error)
	Status(ctx context.Context) (domain.StatusResponse, error)
	Ready(ctx context.Context) error
}

// Options configures the server.
type Options struct {
	Service      Service
	Token        string
	ProjectSlug  string
	MaxBodyBytes int64
	Metrics      *metrics.Registry
	Logger       *slog.Logger
	ReadyTimeout time.Duration
}

// Server owns the http.Server and its handler.
type Server struct {
	opts Options
	srv  *http.Server
}

// New builds the server. It does not bind a socket.
func New(opts Options) (*Server, error) {
	if opts.Service == nil {
		return nil, errors.New("httpapi: nil service")
	}
	if opts.Metrics == nil {
		return nil, errors.New("httpapi: nil metrics registry")
	}
	if opts.MaxBodyBytes <= 0 {
		opts.MaxBodyBytes = 64 << 10
	}
	if opts.ReadyTimeout <= 0 {
		opts.ReadyTimeout = 3 * time.Second
	}
	if opts.ProjectSlug == "" {
		opts.ProjectSlug = domain.DefaultProjectSlug
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	s := &Server{opts: opts}
	handler := s.withObservability(http.HandlerFunc(s.route))
	s.srv = &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		// Deploy waits on Docker and smoke probes; the service enforces its
		// own, shorter deadlines, so the transport timeout is generous.
		WriteTimeout: 5 * time.Minute,
		IdleTimeout:  2 * time.Minute,
		ErrorLog:     slog.NewLogLogger(opts.Logger.Handler(), slog.LevelWarn),
	}
	return s, nil
}

// Handler exposes the middleware-wrapped handler (httptest friendly).
func (s *Server) Handler() http.Handler { return s.srv.Handler }

// Serve serves on ln until Shutdown or a fatal listener error.
func (s *Server) Serve(ln net.Listener) error { return s.srv.Serve(ln) }

// ListenAndServe binds addr and serves.
func (s *Server) ListenAndServe(addr string) error {
	s.srv.Addr = addr
	return s.srv.ListenAndServe()
}

// Shutdown drains in-flight requests.
func (s *Server) Shutdown(ctx context.Context) error { return s.srv.Shutdown(ctx) }

func (s *Server) route(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		s.get(w, r)
	case http.MethodPost:
		s.post(w, r)
	default:
		w.Header().Set("Allow", "GET, POST")
		writeJSON(w, http.StatusMethodNotAllowed, domain.ErrorResponse{OK: false, Error: string(domain.CodeMethodNotAllowed)})
	}
}

func (s *Server) get(w http.ResponseWriter, r *http.Request) {
	// /health and /healthz are public liveness probes and never touch a
	// dependency. Everything else requires the bearer token, in the same
	// order as the Python executor (unknown paths also return 401 first).
	switch r.URL.Path {
	case "/health", "/healthz":
		writeJSON(w, http.StatusOK, domain.HealthResponse{
			OK:             true,
			Service:        domain.ServiceName,
			ProjectSlug:    s.opts.ProjectSlug,
			AtomicSwitch:   true,
			SecretsExposed: false,
		})
		return
	case "/readyz":
		s.ready(w, r)
		return
	case "/metrics":
		s.opts.Metrics.Handler().ServeHTTP(w, r)
		return
	}
	if !s.authorized(r) {
		s.unauthorized(w)
		return
	}
	if r.URL.Path != "/v1/status" {
		s.notFound(w)
		return
	}
	resp, err := s.opts.Service.Status(r.Context())
	if err != nil {
		s.fail(w, "status", err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) post(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(r) {
		s.unauthorized(w)
		return
	}
	// The body is parsed before routing, matching the Python handler, so an
	// unknown POST path with malformed JSON returns invalid_json.
	body, err := s.readBody(r)
	if err != nil {
		var tooLarge *bodyTooLargeError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, domain.ErrorResponse{OK: false, Error: string(domain.CodePayloadTooLarge)})
			return
		}
		writeJSON(w, http.StatusBadRequest, domain.ErrorResponse{OK: false, Error: string(domain.CodeInvalidJSON)})
		return
	}
	// Python's handler parses the body before routing, so malformed JSON on
	// an unknown POST path still returns invalid_json.
	if trimmed := bytes.TrimSpace(body); len(trimmed) > 0 && !json.Valid(trimmed) {
		writeJSON(w, http.StatusBadRequest, domain.ErrorResponse{OK: false, Error: string(domain.CodeInvalidJSON)})
		return
	}

	// Mutating operations are detached from the request context: an atomic
	// alias switch must not be aborted halfway because the caller hung up
	// (Python's handler never observed a client disconnect). The service
	// applies its own deploy/rollback deadline, so the work stays bounded.
	opCtx := context.WithoutCancel(r.Context())

	switch r.URL.Path {
	case "/v1/deploy":
		req, err := decodeDeploy(body)
		if err != nil {
			s.fail(w, "deploy", err)
			return
		}
		outcome, err := s.opts.Service.Deploy(opCtx, req)
		if err != nil {
			s.fail(w, "deploy", err)
			return
		}
		switch {
		case outcome.Replay != nil:
			writeJSON(w, http.StatusOK, outcome.Replay)
		case outcome.Created != nil:
			writeJSON(w, http.StatusOK, outcome.Created)
		default:
			writeJSON(w, http.StatusInternalServerError, domain.OperationFailedResponse{OK: false, Error: string(domain.CodeOperationFailed), SecretsExposed: false})
		}
	case "/v1/rollback":
		req, err := decodeRollback(body)
		if err != nil {
			s.fail(w, "rollback", err)
			return
		}
		resp, err := s.opts.Service.Rollback(opCtx, req)
		if err != nil {
			s.fail(w, "rollback", err)
			return
		}
		writeJSON(w, http.StatusOK, resp)
	default:
		s.notFound(w)
	}
}

func (s *Server) ready(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), s.opts.ReadyTimeout)
	defer cancel()
	if err := s.opts.Service.Ready(ctx); err != nil {
		s.opts.Logger.Warn("readiness probe failed", "error", err)
		writeJSON(w, http.StatusServiceUnavailable, domain.ReadyResponse{OK: false, Error: "not_ready"})
		return
	}
	writeJSON(w, http.StatusOK, domain.ReadyResponse{OK: true})
}

func (s *Server) authorized(r *http.Request) bool {
	if s.opts.Token == "" {
		// Fail closed: a missing token never authorizes anyone.
		return false
	}
	expected := "Bearer " + s.opts.Token
	got := r.Header.Get("Authorization")
	return subtle.ConstantTimeCompare([]byte(got), []byte(expected)) == 1
}

func (s *Server) unauthorized(w http.ResponseWriter) {
	writeJSON(w, http.StatusUnauthorized, domain.ErrorResponse{OK: false, Error: string(domain.CodeUnauthorized)})
}

func (s *Server) notFound(w http.ResponseWriter) {
	writeJSON(w, http.StatusNotFound, domain.ErrorResponse{OK: false, Error: string(domain.CodeNotFound)})
}

// fail maps domain errors to the frozen envelopes: validation errors are 400
// with the code, everything else is 502 operation_failed without detail.
func (s *Server) fail(w http.ResponseWriter, op string, err error) {
	if v, ok := domain.AsValidation(err); ok {
		writeJSON(w, http.StatusBadRequest, domain.ErrorResponse{OK: false, Error: string(v.Code)})
		return
	}
	code := domain.CodeOperationFailed
	if o, ok := domain.AsOperational(err); ok {
		code = o.Code
	}
	s.opts.Logger.Error("operation failed", "op", op, "code", code, "error", err)
	writeJSON(w, http.StatusBadGateway, domain.OperationFailedResponse{
		OK:             false,
		Error:          string(domain.CodeOperationFailed),
		SecretsExposed: false,
	})
}

type bodyTooLargeError struct{ limit int64 }

func (e *bodyTooLargeError) Error() string { return "request body exceeds limit" }

func (s *Server) readBody(r *http.Request) ([]byte, error) {
	if r.Body == nil {
		return nil, nil
	}
	defer func() { _ = r.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(r.Body, s.opts.MaxBodyBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > s.opts.MaxBodyBytes {
		return nil, &bodyTooLargeError{limit: s.opts.MaxBodyBytes}
	}
	return body, nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		http.Error(w, `{"ok":false,"error":"operation_failed"}`, http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Length", strconv.Itoa(len(b)))
	w.WriteHeader(status)
	_, _ = w.Write(b)
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	if r.status != 0 {
		return
	}
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Write(b []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	return r.ResponseWriter.Write(b)
}

func (s *Server) withObservability(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w}
		defer func() {
			if p := recover(); p != nil {
				s.opts.Logger.Error("panic serving request", "method", r.Method, "path", r.URL.Path, "panic", p)
				if rec.status == 0 {
					writeJSON(rec, http.StatusBadGateway, domain.OperationFailedResponse{OK: false, Error: string(domain.CodeOperationFailed), SecretsExposed: false})
				}
			}
			status := rec.status
			if status == 0 {
				status = http.StatusOK
			}
			s.opts.Metrics.ObserveHTTP(routeLabel(r.URL.Path), status)
			s.opts.Logger.Info("request",
				"method", r.Method,
				"route", routeLabel(r.URL.Path),
				"status", status,
				"duration_ms", time.Since(start).Milliseconds(),
			)
		}()
		next.ServeHTTP(rec, r)
	})
}

// routeLabel bounds metric cardinality to the documented route set.
func routeLabel(path string) string {
	switch path {
	case "/health", "/healthz", "/readyz", "/metrics", "/v1/status", "/v1/deploy", "/v1/rollback":
		return path
	default:
		return "other"
	}
}
