// Package httpapi exposes the frozen preview executor wire contract plus the
// additive health, readiness and metrics endpoints required by ADR-0001.
package httpapi

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"cloudiff.local/agents/multiservice-preview-executor/internal/contract"
	"cloudiff.local/agents/multiservice-preview-executor/internal/engine"
	"cloudiff.local/agents/multiservice-preview-executor/internal/metrics"
	"cloudiff.local/agents/multiservice-preview-executor/internal/preview"
	"cloudiff.local/agents/multiservice-preview-executor/internal/state"
)

const serviceName = "cloudif-multiservice-preview-executor"

var (
	previewPathRE = regexp.MustCompile(`^/v1/previews/(pv_[a-f0-9]{24})$`)
	proxyPathRE   = regexp.MustCompile(`^/v1/proxy/(pv_[a-f0-9]{24})(/.*)?$`)
)

// Options builds a Server.
type Options struct {
	Service              *preview.Service
	Store                state.Store
	Engine               engine.Engine
	Token                string
	Metrics              *metrics.Registry
	Logger               *slog.Logger
	Version              string
	MaxConcurrentCreates int
}

// Server implements http.Handler for the executor.
type Server struct {
	service           *preview.Service
	store             state.Store
	engine            engine.Engine
	token             string
	metrics           *metrics.Registry
	logger            *slog.Logger
	version           string
	createSem         chan struct{}
	retryAfterSeconds int
}

// New builds a Server.
func New(opts Options) *Server {
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	registry := opts.Metrics
	if registry == nil {
		store := opts.Store
		registry = metrics.New(opts.Version, func() map[string]int {
			counts, err := store.Counts(context.Background())
			if err != nil {
				return nil
			}
			return counts
		})
	}
	server := &Server{
		service:           opts.Service,
		store:             opts.Store,
		engine:            opts.Engine,
		token:             opts.Token,
		metrics:           registry,
		logger:            logger,
		version:           opts.Version,
		retryAfterSeconds: 5,
	}
	if opts.MaxConcurrentCreates > 0 {
		server.createSem = make(chan struct{}, opts.MaxConcurrentCreates)
	}
	return server
}

// Handler returns the HTTP handler.
func (s *Server) Handler() http.Handler { return s }

// ServeHTTP implements http.Handler.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	op := classify(r)
	requestID := requestID(r)
	recorder := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
	recorder.Header().Set("X-Request-Id", requestID)
	defer func() {
		s.metrics.InflightDec(op)
		s.metrics.Observe(op, recorder.status, time.Since(start))
		s.logRequest(r, op, recorder.status, requestID, start)
	}()
	s.metrics.InflightInc(op)
	defer func() {
		if recovered := recover(); recovered != nil {
			s.logger.Error("panic recovered", "op", op, "error", fmt.Sprint(recovered), "request_id", requestID)
			if !recorder.wrote {
				writeGenericError(recorder)
			}
		}
	}()
	s.route(recorder, r)
}

func (s *Server) route(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	switch {
	case r.Method == http.MethodGet && path == "/health":
		s.health(w, r)
	case r.Method == http.MethodGet && path == "/healthz":
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "status": "ok", "service": serviceName})
	case r.Method == http.MethodGet && path == "/readyz":
		s.readyz(w, r)
	case r.Method == http.MethodGet && path == "/metrics":
		s.metricsHandler(w)
	default:
		if !s.authorized(r) {
			s.writeError(w, contract.NewError("unauthorized", "Credencial interna inválida.", 401, nil))
			return
		}
		escaped := r.URL.EscapedPath()
		switch {
		case r.Method == http.MethodPost && path == "/v1/previews":
			s.create(w, r)
		case r.Method == http.MethodPost && path == "/v1/workspace-bridges":
			s.workspaceBridge(w, r)
		case r.Method == http.MethodGet && previewPathRE.MatchString(path):
			s.status(w, r)
		case r.Method == http.MethodDelete && previewPathRE.MatchString(path):
			s.delete(w, r)
		case proxyPathRE.MatchString(escaped) && proxyMethod(r.Method):
			s.proxy(w, r)
		default:
			// A route that only the host release (u47) implements is still a
			// legacy 404 on the wire, but it is counted and logged as contract
			// drift so the conditional cutover can see the broker calling it.
			if route, ok := preview.UnsupportedRoute(path); ok {
				s.metrics.UnsupportedRoute(route)
				s.logger.Warn("request to a host-release route that this build does not implement",
					"route", route, "method", r.Method,
					"hint", "u47-only route; see BLOCKED-HOST.md before cutover")
			}
			s.writeError(w, contract.NotFound("not_found", "Rota não encontrada."))
		}
	}
}

func (s *Server) authorized(r *http.Request) bool {
	if s.token == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+s.token)) == 1
}

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	counts, err := s.store.Counts(r.Context())
	if err != nil {
		s.writeError(w, fmt.Errorf("httpapi: state counts: %w", err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                true,
		"service":           serviceName,
		"previews":          counts,
		"networkInternal":   true,
		"portsLoopbackOnly": true,
		"ttlCleanup":        true,
	})
}

func (s *Server) readyz(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	checks := map[string]string{}
	ok := true
	if err := s.engine.Ping(ctx); err != nil {
		checks["docker"] = "unavailable"
		ok = false
	} else {
		checks["docker"] = "ok"
	}
	if _, err := s.store.Counts(ctx); err != nil {
		checks["state"] = "error"
		ok = false
	} else {
		checks["state"] = "ok"
	}
	status := http.StatusOK
	if !ok {
		status = http.StatusServiceUnavailable
	}
	writeJSON(w, status, map[string]any{"ok": ok, "checks": checks})
}

func (s *Server) metricsHandler(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Server", "CloudIFFPreviewExecutor/1")
	w.WriteHeader(http.StatusOK)
	s.metrics.Render(w)
}

func (s *Server) create(w http.ResponseWriter, r *http.Request) {
	if s.createSem != nil {
		select {
		case s.createSem <- struct{}{}:
			defer func() { <-s.createSem }()
		default:
			s.metrics.CapacityRejected()
			w.Header().Set("Retry-After", strconv.Itoa(s.retryAfterSeconds))
			s.writeError(w, contract.NewError("preview_capacity_exhausted", "O executor atingiu o limite de previews simultâneos.", 503, nil))
			return
		}
	}
	payload, err := readJSONPayload(w, r)
	if err != nil {
		s.writeError(w, err)
		return
	}
	result, err := s.service.Create(r.Context(), payload)
	if err != nil {
		s.writeError(w, err)
		return
	}
	if idempotent, _ := result["idempotent"].(bool); idempotent {
		s.metrics.IdempotentReplay()
	}
	writeJSON(w, http.StatusCreated, result)
}

func (s *Server) status(w http.ResponseWriter, r *http.Request) {
	match := previewPathRE.FindStringSubmatch(r.URL.Path)
	result, err := s.service.Status(r.Context(), match[1])
	if err != nil {
		s.writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

// workspaceBridge implements POST /v1/workspace-bridges, the u47 route that
// provisions the public W1 bridge of a running preview. The legacy release
// always answers 201 (create and replay alike); idempotency is the body flag.
func (s *Server) workspaceBridge(w http.ResponseWriter, r *http.Request) {
	payload, err := readJSONPayload(w, r)
	if err != nil {
		s.writeError(w, err)
		return
	}
	result, err := s.service.EnsureWorkspaceBridge(r.Context(), payload)
	if err != nil {
		s.writeError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, result)
}

func (s *Server) delete(w http.ResponseWriter, r *http.Request) {
	match := previewPathRE.FindStringSubmatch(r.URL.Path)
	result, err := s.service.Delete(r.Context(), match[1], "deleted")
	if err != nil {
		s.writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (s *Server) proxy(w http.ResponseWriter, r *http.Request) {
	match := proxyPathRE.FindStringSubmatch(r.URL.EscapedPath())
	subpath := match[2]
	if subpath == "" {
		subpath = "/"
	}
	if r.URL.RawQuery != "" {
		subpath += "?" + r.URL.RawQuery
	}
	var body []byte
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		raw, err := readRawBody(w, r)
		if err != nil {
			s.writeError(w, err)
			return
		}
		body = raw
	}
	result, err := s.service.Proxy(r.Context(), match[1], subpath, r.Method, r.Header, body)
	if err != nil {
		s.writeError(w, err)
		return
	}
	cacheControl := result.Header.Get("Cache-Control")
	if cacheControl == "" {
		cacheControl = "no-store"
	}
	header := w.Header()
	header.Set("Cache-Control", cacheControl)
	header.Set("X-Content-Type-Options", "nosniff")
	header.Set("Server", "CloudIFFPreviewExecutor/1")
	for key, values := range result.Header {
		if strings.EqualFold(key, "Cache-Control") {
			continue
		}
		for _, value := range values {
			header.Add(key, value)
		}
	}
	length := len(result.Body)
	if r.Method == http.MethodHead {
		length = 0
	}
	header.Set("Content-Length", strconv.Itoa(length))
	w.WriteHeader(result.Status)
	if r.Method != http.MethodHead && len(result.Body) > 0 {
		_, _ = w.Write(result.Body)
	}
}

func (s *Server) writeError(w http.ResponseWriter, err error) {
	var contractErr *contract.Error
	if errors.As(err, &contractErr) {
		writeJSON(w, contractErr.Status, map[string]any{"ok": false, "error": contractErr.Dict()})
		return
	}
	s.logger.Error("request failed", "error", err)
	writeGenericError(w)
}

func writeGenericError(w http.ResponseWriter) {
	writeJSON(w, http.StatusInternalServerError, map[string]any{
		"ok": false,
		"error": map[string]any{
			"code":    "preview_executor_failed",
			"message": "O executor de preview falhou.",
		},
	})
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		body := []byte(`{"ok":false,"error":{"code":"preview_executor_failed","message":"O executor de preview falhou."}}`)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Server", "CloudIFFPreviewExecutor/1")
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write(body)
		return
	}
	body := bytes.TrimSuffix(buffer.Bytes(), []byte("\n"))
	header := w.Header()
	header.Set("Content-Type", "application/json")
	header.Set("Cache-Control", "no-store")
	header.Set("X-Content-Type-Options", "nosniff")
	header.Set("Server", "CloudIFFPreviewExecutor/1")
	header.Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

func readJSONPayload(w http.ResponseWriter, r *http.Request) (any, error) {
	raw, err := readRawBody(w, r)
	if err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return map[string]any{}, nil
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var payload any
	if err := decoder.Decode(&payload); err != nil {
		return nil, contract.BadRequest("invalid_json", "O corpo da solicitação não é um JSON válido.")
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		return nil, contract.BadRequest("invalid_json", "O corpo da solicitação não é um JSON válido.")
	}
	return payload, nil
}

func readRawBody(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	if r.ContentLength > contract.MaxBody {
		return nil, contract.NewError("request_too_large", "A solicitação excede 2 MiB.", 413, nil)
	}
	limited := http.MaxBytesReader(w, r.Body, contract.MaxBody)
	raw, err := io.ReadAll(limited)
	if err != nil {
		var maxBytes *http.MaxBytesError
		if errors.As(err, &maxBytes) {
			return nil, contract.NewError("request_too_large", "A solicitação excede 2 MiB.", 413, nil)
		}
		return nil, fmt.Errorf("httpapi: read body: %w", err)
	}
	return raw, nil
}

func proxyMethod(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		return true
	default:
		return false
	}
}

func classify(r *http.Request) string {
	path := r.URL.Path
	switch {
	case r.Method == http.MethodGet && path == "/health":
		return "health"
	case r.Method == http.MethodGet && path == "/healthz":
		return "healthz"
	case r.Method == http.MethodGet && path == "/readyz":
		return "readyz"
	case r.Method == http.MethodGet && path == "/metrics":
		return "metrics"
	case r.Method == http.MethodPost && path == "/v1/previews":
		return "preview_create"
	case r.Method == http.MethodPost && path == "/v1/workspace-bridges":
		return "workspace_bridge"
	case r.Method == http.MethodGet && previewPathRE.MatchString(path):
		return "preview_status"
	case r.Method == http.MethodDelete && previewPathRE.MatchString(path):
		return "preview_delete"
	case proxyPathRE.MatchString(r.URL.EscapedPath()):
		return "proxy"
	default:
		if _, ok := preview.UnsupportedRoute(path); ok {
			return "unsupported_route"
		}
		return "unknown"
	}
}

func (s *Server) logRequest(r *http.Request, op string, status int, requestID string, start time.Time) {
	if op == "healthz" || op == "readyz" || op == "metrics" {
		return
	}
	s.logger.Info("request",
		"op", op,
		"method", r.Method,
		"path", r.URL.Path,
		"status", status,
		"duration_ms", float64(time.Since(start).Microseconds())/1000.0,
		"request_id", requestID,
	)
}

func requestID(r *http.Request) string {
	if candidate := strings.TrimSpace(r.Header.Get("X-Request-Id")); candidate != "" && len(candidate) <= 128 {
		return candidate
	}
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 16)
	}
	return hex.EncodeToString(raw[:])
}

type statusRecorder struct {
	http.ResponseWriter
	status int
	wrote  bool
}

func (r *statusRecorder) WriteHeader(code int) {
	if r.wrote {
		return
	}
	r.status = code
	r.wrote = true
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Write(body []byte) (int, error) {
	if !r.wrote {
		r.WriteHeader(http.StatusOK)
	}
	return r.ResponseWriter.Write(body)
}
