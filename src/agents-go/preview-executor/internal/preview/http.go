package preview

import (
	"bytes"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"time"
)

type handler struct {
	cfg     Config
	svc     *Service
	metrics *Metrics
	log     *slog.Logger
	mux     *http.ServeMux
}

func newHandler(cfg Config, svc *Service, metrics *Metrics, logger *slog.Logger) http.Handler {
	if logger == nil {
		logger = slog.Default()
	}
	h := &handler{cfg: cfg, svc: svc, metrics: metrics, log: logger, mux: http.NewServeMux()}
	h.mux.HandleFunc("GET /health", h.handleLegacyHealth)
	h.mux.HandleFunc("GET /healthz", h.handleHealthz)
	h.mux.HandleFunc("GET /readyz", h.handleReadyz)
	h.mux.HandleFunc("GET /metrics", h.handleMetrics)
	h.mux.HandleFunc("GET /v1/previews/{id}", h.handleGetPreview)
	h.mux.HandleFunc("POST /v1/previews", h.handleCreatePreview)
	h.mux.HandleFunc("POST /v1/previews/{id}/remove", h.handleRemovePreview)
	h.mux.HandleFunc("/", h.handleUnmatched)
	return h
}

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	h.metrics.incInflight()
	defer h.metrics.decInflight()

	sw := &statusWriter{ResponseWriter: w}
	h.mux.ServeHTTP(sw, r)

	status := sw.status
	if status == 0 {
		status = http.StatusOK
	}
	route := r.Pattern
	if route == "" || route == "/" {
		route = "other"
	}
	elapsed := time.Since(start)
	h.metrics.observeRequest(route, status, elapsed)

	attrs := []any{
		"method", r.Method,
		"route", route,
		"status", status,
		"duration_ms", float64(elapsed.Microseconds()) / 1000.0,
		"remote", remoteIP(r),
	}
	if trace := r.Header.Get("X-Request-Id"); trace != "" {
		attrs = append(attrs, "trace_id", trace)
	}
	h.log.Info("request", attrs...)
}

func (h *handler) handleLegacyHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, LegacyHealth{
		OK:             true,
		Service:        ServiceName,
		Mode:           LegacyMode,
		ListenPort:     LegacyListenPort,
		SecretsExposed: false,
	}, nil)
}

func (h *handler) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, Liveness{OK: true, Service: ServiceName, Version: Version}, nil)
}

func (h *handler) handleReadyz(w http.ResponseWriter, r *http.Request) {
	if err := h.svc.Ready(r.Context()); err != nil {
		h.log.Warn("readiness check failed", "dep", "docker", "error", err.Error())
		writeJSON(w, http.StatusServiceUnavailable, ReadinessFailure{OK: false, Dep: "docker", Error: "docker_unreachable"}, nil)
		return
	}
	writeJSON(w, http.StatusOK, Readiness{OK: true, Checks: map[string]string{"docker": "ok"}}, nil)
}

func (h *handler) handleMetrics(w http.ResponseWriter, _ *http.Request) {
	body := h.metrics.render()
	header := w.Header()
	header.Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	header.Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

func (h *handler) handleGetPreview(w http.ResponseWriter, r *http.Request) {
	if !h.authorized(r) {
		h.writeError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	id := r.PathValue("id")
	if !PreviewIDPattern.MatchString(id) {
		h.writeError(w, http.StatusNotFound, "not_found")
		return
	}
	view, aerr := h.svc.Get(r.Context(), id)
	if aerr != nil {
		h.writeAPIError(w, aerr)
		return
	}
	if view == nil {
		h.writeError(w, http.StatusNotFound, "preview_not_found")
		return
	}
	var extra http.Header
	if view.SourceCommit != "" {
		extra = http.Header{SourceCommitHeader: []string{view.SourceCommit}}
	}
	writeJSON(w, http.StatusOK, struct {
		OK      bool         `json:"ok"`
		Preview *PreviewView `json:"preview"`
	}{OK: true, Preview: view}, extra)
}

func (h *handler) handleCreatePreview(w http.ResponseWriter, r *http.Request) {
	if !h.authorized(r) {
		h.writeError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	body, aerr := h.readBody(w, r)
	if aerr != nil {
		h.writeAPIError(w, aerr)
		return
	}
	req, aerr := ParseCreateRequest(body, r.Header.Get(SourceCommitHeader))
	if aerr != nil {
		h.writeAPIError(w, aerr)
		return
	}
	outcome, aerr := h.svc.Create(r.Context(), req)
	if aerr != nil {
		h.writeAPIError(w, aerr)
		return
	}
	var extra http.Header
	if outcome.SourceCommit != "" {
		extra = http.Header{SourceCommitHeader: []string{outcome.SourceCommit}}
	}
	if outcome.Replay {
		writeJSON(w, http.StatusCreated, outcome.Replayed, extra)
		return
	}
	writeJSON(w, http.StatusCreated, outcome.Created, extra)
}

func (h *handler) handleRemovePreview(w http.ResponseWriter, r *http.Request) {
	if !h.authorized(r) {
		h.writeError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	body, aerr := h.readBody(w, r)
	if aerr != nil {
		h.writeAPIError(w, aerr)
		return
	}
	if len(bytes.TrimSpace(body)) > 0 && !json.Valid(body) {
		h.writeError(w, http.StatusBadRequest, "invalid_json")
		return
	}
	id := r.PathValue("id")
	if !PreviewIDPattern.MatchString(id) {
		h.writeError(w, http.StatusNotFound, "not_found")
		return
	}
	result, aerr := h.svc.Remove(r.Context(), id)
	if aerr != nil {
		h.writeAPIError(w, aerr)
		return
	}
	writeJSON(w, http.StatusOK, result, nil)
}

// handleUnmatched reproduces the legacy order for unknown paths: bearer auth
// first (GET/POST), JSON validation for POST, then not_found.
func (h *handler) handleUnmatched(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet, http.MethodPost:
		if !h.authorized(r) {
			h.writeError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		if r.Method == http.MethodPost {
			body, aerr := h.readBody(w, r)
			if aerr != nil {
				h.writeAPIError(w, aerr)
				return
			}
			if len(bytes.TrimSpace(body)) > 0 && !json.Valid(body) {
				h.writeError(w, http.StatusBadRequest, "invalid_json")
				return
			}
		}
	}
	h.writeError(w, http.StatusNotFound, "not_found")
}

func (h *handler) authorized(r *http.Request) bool {
	if h.cfg.Token == "" {
		return false
	}
	want := "Bearer " + h.cfg.Token
	got := r.Header.Get("Authorization")
	return subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}

func (h *handler) readBody(w http.ResponseWriter, r *http.Request) ([]byte, *APIError) {
	if r.Body == nil {
		return nil, nil
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, h.cfg.MaxBodyBytes))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return nil, apiError(400, "request_too_large")
		}
		return nil, apiError(400, "invalid_json")
	}
	return body, nil
}

func (h *handler) writeAPIError(w http.ResponseWriter, aerr *APIError) {
	var extra http.Header
	if aerr.RetryAfterSeconds > 0 {
		extra = http.Header{"Retry-After": []string{strconv.Itoa(aerr.RetryAfterSeconds)}}
	}
	if aerr.Status >= 500 {
		h.log.Error("request failed", "error", aerr.Code)
	}
	writeJSON(w, aerr.Status, ErrorResponse{OK: false, Error: aerr.Code}, extra)
}

func (h *handler) writeError(w http.ResponseWriter, status int, code string) {
	writeJSON(w, status, ErrorResponse{OK: false, Error: code}, nil)
}

func writeJSON(w http.ResponseWriter, status int, payload any, extra http.Header) {
	body, err := json.Marshal(payload)
	if err != nil {
		body = []byte(`{"ok":false,"error":"internal_error"}`)
		status = http.StatusInternalServerError
	}
	header := w.Header()
	header.Set("Content-Type", "application/json")
	header.Set("Cache-Control", "no-store")
	header.Set("X-Content-Type-Options", "nosniff")
	header.Set("Content-Length", strconv.Itoa(len(body)))
	for key, values := range extra {
		for _, value := range values {
			header.Set(key, value)
		}
	}
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

// statusWriter records the status code for metrics and logging.
type statusWriter struct {
	http.ResponseWriter
	status int
}

func (s *statusWriter) WriteHeader(code int) {
	if s.status == 0 {
		s.status = code
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusWriter) Write(body []byte) (int, error) {
	if s.status == 0 {
		s.status = http.StatusOK
	}
	return s.ResponseWriter.Write(body)
}

func remoteIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}
