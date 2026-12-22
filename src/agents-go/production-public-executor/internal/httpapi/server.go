// Package httpapi exposes the exact HTTP contract of the Python
// production-public executor plus additive health/readiness/metrics endpoints.
package httpapi

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"runtime"
	"strconv"
	"time"

	"github.com/debianlima/cloudiff/agents/production-public-executor/internal/executor"
)

const serviceName = "production-public-executor"

// Executor is the service surface used by the HTTP layer.
type Executor interface {
	Deploy(context.Context, executor.DeployRequest) (*executor.DeployResponse, error)
	Rollback(context.Context, executor.RollbackRequest) (*executor.RollbackResponse, error)
	Status(context.Context) (*executor.StatusResponse, error)
	Ready() error
}

// Options configures the HTTP handler.
type Options struct {
	Service     Executor
	Token       string
	ProjectSlug string
	Logger      *slog.Logger
	MaxBody     int64
	Metrics     *Metrics
	Version     string
}

type handler struct {
	svc         Executor
	token       string
	projectSlug string
	logger      *slog.Logger
	maxBody     int64
	metrics     *Metrics
}

// New returns the complete handler. It performs no network I/O.
func New(o Options) http.Handler {
	logger := o.Logger
	if logger == nil {
		logger = slog.Default()
	}
	maxBody := o.MaxBody
	if maxBody <= 0 {
		maxBody = 1 << 20
	}
	metrics := o.Metrics
	if metrics == nil {
		metrics = NewMetrics(o.Version, runtime.Version())
	}
	return &handler{
		svc:         o.Service,
		token:       o.Token,
		projectSlug: o.ProjectSlug,
		logger:      logger,
		maxBody:     maxBody,
		metrics:     metrics,
	}
}

type healthBody struct {
	OK      bool   `json:"ok"`
	Service string `json:"service"`
}

type readyBody struct {
	OK      bool   `json:"ok"`
	Ready   bool   `json:"ready"`
	Service string `json:"service,omitempty"`
	Error   string `json:"error,omitempty"`
}

type errorBody struct {
	OK    bool   `json:"ok"`
	Error string `json:"error"`
}

type executionErrorBody struct {
	OK             bool   `json:"ok"`
	Error          string `json:"error"`
	SecretsExposed bool   `json:"secrets_exposed"`
}

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
	route := routeOf(r.Method, r.URL.RequestURI())
	defer func() {
		h.metrics.ObserveRequest(r.Method, route, rec.status)
		h.logger.LogAttrs(r.Context(), slog.LevelInfo, "http request",
			slog.String("method", r.Method),
			slog.String("path", r.URL.RequestURI()),
			slog.Int("status", rec.status),
			slog.Duration("duration", time.Since(start)),
			slog.String("remote", r.RemoteAddr),
		)
	}()
	defer h.recoverPanic(rec, r)

	w.Header().Set("X-Request-Id", newRequestID())

	switch r.Method {
	case http.MethodGet:
		h.get(rec, r)
	case http.MethodPost:
		h.post(rec, r, start)
	default:
		writeJSON(rec, http.StatusMethodNotAllowed, errorBody{OK: false, Error: "method_not_allowed"})
	}
}

func (h *handler) get(w *statusRecorder, r *http.Request) {
	path := r.URL.RequestURI()
	switch path {
	case "/health", "/healthz":
		writeJSON(w, http.StatusOK, healthBody{OK: true, Service: serviceName})
		return
	case "/readyz":
		err := h.svc.Ready()
		h.metrics.SetReady(err == nil)
		if err != nil {
			writeJSON(w, http.StatusServiceUnavailable, readyBody{OK: false, Ready: false, Error: "not_ready"})
			return
		}
		writeJSON(w, http.StatusOK, readyBody{OK: true, Ready: true, Service: serviceName})
		return
	case "/metrics":
		h.metrics.SetReady(h.svc.Ready() == nil)
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, h.metrics.Render())
		return
	}

	if !h.authorized(r) {
		writeJSON(w, http.StatusUnauthorized, errorBody{OK: false, Error: "unauthorized"})
		return
	}
	if path != "/v1/status" {
		writeJSON(w, http.StatusNotFound, errorBody{OK: false, Error: "not_found"})
		return
	}
	status, err := h.svc.Status(r.Context())
	if err != nil {
		h.writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, status)
}

func (h *handler) post(w *statusRecorder, r *http.Request, start time.Time) {
	if !h.authorized(r) {
		writeJSON(w, http.StatusUnauthorized, errorBody{OK: false, Error: "unauthorized"})
		return
	}
	body, err := h.readBody(w, r)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, errorBody{OK: false, Error: "request_too_large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, errorBody{OK: false, Error: "invalid_json"})
		return
	}
	// Python parses the body before dispatching, so malformed JSON on any POST
	// path is a 400 even when the path is unknown.
	if len(body) > 0 {
		var probe any
		if err := json.Unmarshal(body, &probe); err != nil {
			writeJSON(w, http.StatusBadRequest, errorBody{OK: false, Error: "invalid_json"})
			return
		}
	}

	switch r.URL.RequestURI() {
	case "/v1/deploy":
		req, err := executor.DecodeDeploy(body, h.projectSlug)
		if err != nil {
			h.metrics.ObserveDeploy("error", time.Since(start))
			h.writeError(w, err)
			return
		}
		resp, err := h.svc.Deploy(r.Context(), req)
		if err != nil {
			h.metrics.ObserveDeploy("error", time.Since(start))
			h.writeError(w, err)
			return
		}
		result := "active"
		if resp.Idempotent {
			result = "idempotent"
		}
		h.metrics.ObserveDeploy(result, time.Since(start))
		writeJSON(w, http.StatusOK, resp)
	case "/v1/rollback":
		req, err := executor.DecodeRollback(body, h.projectSlug)
		if err != nil {
			h.metrics.ObserveRollback("error", time.Since(start))
			h.writeError(w, err)
			return
		}
		resp, err := h.svc.Rollback(r.Context(), req)
		if err != nil {
			h.metrics.ObserveRollback("error", time.Since(start))
			h.writeError(w, err)
			return
		}
		h.metrics.ObserveRollback("rolled_back", time.Since(start))
		writeJSON(w, http.StatusOK, resp)
	default:
		writeJSON(w, http.StatusNotFound, errorBody{OK: false, Error: "not_found"})
	}
}

func (h *handler) readBody(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	limited := http.MaxBytesReader(w, r.Body, h.maxBody)
	defer limited.Close()
	return io.ReadAll(limited)
}

func (h *handler) authorized(r *http.Request) bool {
	got := r.Header.Get("Authorization")
	want := "Bearer " + h.token
	return subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}

func (h *handler) writeError(w http.ResponseWriter, err error) {
	if code, ok := executor.CodeOf(err); ok {
		writeJSON(w, http.StatusBadRequest, errorBody{OK: false, Error: code})
		return
	}
	class, detail, ok := executor.ClassOf(err)
	if !ok {
		class = "RuntimeError"
		detail = "unhandled"
	}
	h.logger.Error("request failed", "class", class, "detail", detail, "error", err)
	writeJSON(w, http.StatusBadGateway, executionErrorBody{OK: false, Error: class, SecretsExposed: false})
}

func (h *handler) recoverPanic(w *statusRecorder, r *http.Request) {
	rec := recover()
	if rec == nil {
		return
	}
	h.logger.Error("panic in handler", "path", r.URL.RequestURI(), "panic", rec)
	if !w.wrote {
		writeJSON(w, http.StatusBadGateway, executionErrorBody{OK: false, Error: "RuntimeError", SecretsExposed: false})
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		http.Error(w, `{"ok":false,"error":"encode_error"}`, http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Length", strconv.Itoa(len(b)))
	w.WriteHeader(status)
	_, _ = w.Write(b)
}

type statusRecorder struct {
	http.ResponseWriter
	status int
	wrote  bool
}

func (w *statusRecorder) WriteHeader(status int) {
	if w.wrote {
		return
	}
	w.wrote = true
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}

func (w *statusRecorder) Write(b []byte) (int, error) {
	if !w.wrote {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(b)
}

func routeOf(method, path string) string {
	if method == http.MethodGet {
		switch path {
		case "/health", "/healthz", "/readyz", "/metrics", "/v1/status":
			return path
		}
		return "other"
	}
	if method == http.MethodPost {
		switch path {
		case "/v1/deploy", "/v1/rollback":
			return path
		}
	}
	return "other"
}

func newRequestID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 16)
	}
	return hex.EncodeToString(b[:])
}
