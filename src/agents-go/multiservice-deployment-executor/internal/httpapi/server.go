// Package httpapi exposes the executor's HTTP contract.
//
// Routing is intentionally hand-written: the reference implementation compares
// the raw request target for POST/DELETE and parses the query only for
// GET /v1/projects/{slug}/runtime-state. A ServeMux would clean paths and
// change status codes, so this package keeps the exact table.
package httpapi

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"cloudiff.local/agents/multiservice-deployment-executor/internal/config"
	"cloudiff.local/agents/multiservice-deployment-executor/internal/contract"
	"cloudiff.local/agents/multiservice-deployment-executor/internal/executor"
	"cloudiff.local/agents/multiservice-deployment-executor/internal/jsonx"
	"cloudiff.local/agents/multiservice-deployment-executor/internal/metrics"
)

// Server is the HTTP front end.
type Server struct {
	cfg     config.Config
	engine  *executor.Executor
	metrics *metrics.Registry
	logger  *slog.Logger
}

// New builds the HTTP server.
func New(cfg config.Config, engine *executor.Executor, registry *metrics.Registry, logger *slog.Logger) *Server {
	if registry == nil {
		registry = metrics.New()
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Server{cfg: cfg, engine: engine, metrics: registry, logger: logger}
}

var (
	runtimeStatePattern    = regexp.MustCompile(`^/v1/projects/([a-z0-9][a-z0-9-]{0,62})/runtime-state$`)
	composeSourcePattern   = regexp.MustCompile(`^/v1/compose-sources/([a-z0-9][a-z0-9-]{0,62})$`)
	composeSnapshotPattern = regexp.MustCompile(`^/v1/compose-snapshots/(snap_[a-f0-9]{24})$`)
	deploymentPattern      = regexp.MustCompile(`^/v1/deployments/(dep_[a-f0-9]{24})$`)
)

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(status int) {
	r.status = status
	r.ResponseWriter.WriteHeader(status)
}

func (r *statusRecorder) Write(payload []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	return r.ResponseWriter.Write(payload)
}

// Handler returns the root handler with metrics and request accounting.
func (s *Server) Handler() http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		started := time.Now()
		s.metrics.IncInflight()
		defer s.metrics.DecInflight()
		recorder := &statusRecorder{ResponseWriter: writer}
		s.route(recorder, request)
		status := recorder.status
		if status == 0 {
			status = http.StatusOK
		}
		s.metrics.Observe(metricOp(request.Method, request.URL.Path), status, time.Since(started))
	})
}

func metricOp(method, path string) string {
	switch {
	case deploymentPattern.MatchString(path):
		return method + " /v1/deployments/{deployment_id}"
	case composeSnapshotPattern.MatchString(path):
		return method + " /v1/compose-snapshots/{snapshot_id}"
	case composeSourcePattern.MatchString(path):
		return method + " /v1/compose-sources/{project_slug}"
	case runtimeStatePattern.MatchString(path):
		return method + " /v1/projects/{project_slug}/runtime-state"
	default:
		return method + " " + path
	}
}

func (s *Server) route(writer http.ResponseWriter, request *http.Request) {
	path := request.URL.Path
	if request.Method == http.MethodGet {
		switch {
		case path == "/health":
			s.health(writer)
			return
		case path == "/healthz":
			s.liveness(writer)
			return
		case path == "/readyz":
			s.readiness(writer, request)
			return
		case path == "/metrics":
			s.prometheus(writer)
			return
		}
	}
	if !s.authorized(request) {
		s.writeError(writer, contract.Unauthorized())
		return
	}
	switch request.Method {
	case http.MethodGet:
		s.handleGet(writer, request)
	case http.MethodPost:
		s.handlePost(writer, request)
	case http.MethodDelete:
		s.handleDelete(writer, request)
	default:
		s.writeError(writer, contract.NotFound("not_found", "Rota não encontrada.", nil))
	}
}

func (s *Server) authorized(request *http.Request) bool {
	if s.cfg.Token == "" {
		return false
	}
	presented := request.Header.Get("Authorization")
	expected := "Bearer " + s.cfg.Token
	return subtle.ConstantTimeCompare([]byte(presented), []byte(expected)) == 1
}

func (s *Server) handleGet(writer http.ResponseWriter, request *http.Request) {
	path := request.URL.Path
	if match := runtimeStatePattern.FindStringSubmatch(path); match != nil {
		environment := request.URL.Query().Get("environment")
		result, err := s.engine.ProjectRuntimeState(match[1], environment)
		s.respond(writer, http.StatusOK, result, err)
		return
	}
	if match := composeSourcePattern.FindStringSubmatch(path); match != nil {
		result, err := s.engine.ComposeSourceState(request.Context(), match[1])
		s.respond(writer, http.StatusOK, result, err)
		return
	}
	if match := composeSnapshotPattern.FindStringSubmatch(path); match != nil {
		result, err := s.engine.ComposeSnapshotStatus(match[1])
		s.respond(writer, http.StatusOK, result, err)
		return
	}
	if match := deploymentPattern.FindStringSubmatch(path); match != nil {
		result, err := s.engine.StatusDeployment(request.Context(), match[1])
		s.respond(writer, http.StatusOK, result, err)
		return
	}
	s.writeError(writer, contract.NotFound("not_found", "Rota não encontrada.", nil))
}

func (s *Server) handlePost(writer http.ResponseWriter, request *http.Request) {
	target := request.RequestURI
	// The reference compares the raw request target, query included.
	if index := strings.Index(target, "?"); index >= 0 {
		switch target[:index] {
		case "/v1/deployments", "/v1/preview-runtime-snapshots", "/v1/compose-snapshots/deploy",
			"/v1/compose-deployments/reconfigure", "/v1/compose-deployments/promote",
			"/v1/deployments/deactivate", "/v1/compose-source-preview-bridge",
			"/v1/publication-bridges", "/v1/publication-bridges/activate", "/v1/publication-bridges/deactivate":
			s.writeError(writer, contract.NotFound("not_found", "Rota não encontrada.", nil))
			return
		}
	}
	switch target {
	case "/v1/deployments":
		payload, err := s.body(request)
		if err != nil {
			s.writeError(writer, err)
			return
		}
		result, callErr := s.engine.CreateDeployment(request.Context(), payload)
		s.respond(writer, http.StatusCreated, result, callErr)
	case "/v1/preview-runtime-snapshots":
		payload, err := s.body(request)
		if err != nil {
			s.writeError(writer, err)
			return
		}
		result, callErr := s.engine.CreatePreviewRuntimeSnapshot(request.Context(), payload)
		s.respond(writer, http.StatusCreated, result, callErr)
	case "/v1/compose-snapshots/deploy":
		payload, err := s.body(request)
		if err != nil {
			s.writeError(writer, err)
			return
		}
		result, callErr := s.engine.DeployComposeSnapshot(request.Context(), payload)
		s.respond(writer, http.StatusCreated, result, callErr)
	case "/v1/compose-deployments/reconfigure":
		payload, err := s.body(request)
		if err != nil {
			s.writeError(writer, err)
			return
		}
		result, callErr := s.engine.ReconfigureComposeDeployment(request.Context(), payload)
		s.respond(writer, http.StatusOK, result, callErr)
	case "/v1/compose-deployments/promote":
		payload, err := s.body(request)
		if err != nil {
			s.writeError(writer, err)
			return
		}
		result, callErr := s.engine.PromoteComposeDeployment(request.Context(), payload)
		s.respond(writer, http.StatusOK, result, callErr)
	case "/v1/deployments/deactivate":
		payload, err := s.body(request)
		if err != nil {
			s.writeError(writer, err)
			return
		}
		result, callErr := s.engine.DeactivateDeployment(request.Context(), payload)
		s.respond(writer, http.StatusOK, result, callErr)
	case "/v1/compose-source-preview-bridge":
		payload, err := s.body(request)
		if err != nil {
			s.writeError(writer, err)
			return
		}
		result, callErr := s.engine.EnsureSourcePreviewBridge(request.Context(), payload)
		s.respond(writer, http.StatusCreated, result, callErr)
	case "/v1/publication-bridges":
		payload, err := s.body(request)
		if err != nil {
			s.writeError(writer, err)
			return
		}
		result, callErr := s.engine.EnsurePublicationBridge(request.Context(), payload)
		s.respond(writer, http.StatusCreated, result, callErr)
	case "/v1/publication-bridges/activate":
		payload, err := s.body(request)
		if err != nil {
			s.writeError(writer, err)
			return
		}
		result, callErr := s.engine.ActivatePublicationBridge(request.Context(), payload)
		s.respond(writer, http.StatusOK, result, callErr)
	case "/v1/publication-bridges/deactivate":
		payload, err := s.body(request)
		if err != nil {
			s.writeError(writer, err)
			return
		}
		result, callErr := s.engine.DeactivatePublicationBridges(request.Context(), payload)
		s.respond(writer, http.StatusOK, result, callErr)
	default:
		s.writeError(writer, contract.NotFound("not_found", "Rota não encontrada.", nil))
	}
}

func (s *Server) handleDelete(writer http.ResponseWriter, request *http.Request) {
	target := request.RequestURI
	if index := strings.Index(target, "?"); index >= 0 {
		s.writeError(writer, contract.NotFound("not_found", "Rota não encontrada.", nil))
		return
	}
	if match := deploymentPattern.FindStringSubmatch(target); match != nil {
		result, err := s.engine.RemoveDeployment(request.Context(), match[1], "removed")
		s.respond(writer, http.StatusOK, result, err)
		return
	}
	if match := composeSnapshotPattern.FindStringSubmatch(target); match != nil {
		result, err := s.engine.RemoveComposeSnapshot(request.Context(), match[1])
		s.respond(writer, http.StatusOK, result, err)
		return
	}
	s.writeError(writer, contract.NotFound("not_found", "Rota não encontrada.", nil))
}

// body mirrors Handler.body(): Content-Length must be within [2, MAX_BODY].
// A JSON decoding failure surfaces as the generic 500, exactly like the
// reference implementation's uncaught json.JSONDecodeError.
func (s *Server) body(request *http.Request) (map[string]any, error) {
	length := request.ContentLength
	if length < 2 || length > contract.MaxBodyBytes {
		return nil, contract.BadRequest("invalid_length", "Corpo inválido.", nil)
	}
	reader := io.LimitReader(request.Body, contract.MaxBodyBytes)
	raw, err := io.ReadAll(reader)
	if err != nil {
		return nil, contract.InternalFailure()
	}
	payload, err := contract.DecodeObject(raw)
	if err != nil {
		s.logger.Warn("invalid json body", "error", err)
		return nil, contract.InternalFailure()
	}
	return payload, nil
}

func (s *Server) health(writer http.ResponseWriter) {
	counts := map[string]int{}
	if s.engine != nil {
		counts = s.engine.Counts()
	}
	s.write(writer, http.StatusOK, jsonx.O(
		"ok", true,
		"service", "cloudif-multiservice-deployment-executor",
		"deployments", counts,
		"portsLoopbackOnly", true,
		"persistent", true,
		"variableValuesReturned", false,
	))
}

func (s *Server) liveness(writer http.ResponseWriter) {
	s.write(writer, http.StatusOK, jsonx.O("ok", true, "service", "cloudif-multiservice-deployment-executor"))
}

func (s *Server) readiness(writer http.ResponseWriter, request *http.Request) {
	ctx, cancel := context.WithTimeout(request.Context(), 3*time.Second)
	defer cancel()
	if err := s.engine.Ping(ctx); err != nil {
		s.write(writer, http.StatusServiceUnavailable, jsonx.O("ok", false, "service", "cloudif-multiservice-deployment-executor", "docker", "unavailable"))
		return
	}
	s.write(writer, http.StatusOK, jsonx.O("ok", true, "service", "cloudif-multiservice-deployment-executor", "docker", "ok"))
}

func (s *Server) prometheus(writer http.ResponseWriter) {
	body := []byte(s.metrics.Render())
	writer.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	writer.Header().Set("Cache-Control", "no-store")
	writer.WriteHeader(http.StatusOK)
	_, _ = writer.Write(body)
}

func (s *Server) respond(writer http.ResponseWriter, status int, result any, err error) {
	if err != nil {
		s.writeError(writer, err)
		return
	}
	s.write(writer, status, result)
}

func (s *Server) writeError(writer http.ResponseWriter, err error) {
	typed, ok := contract.AsError(err)
	if !ok {
		if err != nil && !errors.Is(err, context.Canceled) {
			s.logger.Error("executor failure", "error", err)
		}
		typed = contract.InternalFailure()
	}
	s.write(writer, typed.Status, typed.Payload())
}

func (s *Server) write(writer http.ResponseWriter, status int, payload any) {
	raw, err := jsonx.Marshal(payload)
	if err != nil {
		raw, _ = json.Marshal(jsonx.O("ok", false, "error", jsonx.O("code", "deployment_executor_failed", "message", "O executor falhou.")))
		status = http.StatusInternalServerError
	}
	writer.Header().Set("Content-Type", "application/json")
	writer.Header().Set("Cache-Control", "no-store")
	writer.Header().Set("X-Content-Type-Options", "nosniff")
	writer.Header().Set("Content-Length", strconv.Itoa(len(raw)))
	writer.WriteHeader(status)
	_, _ = writer.Write(raw)
}
