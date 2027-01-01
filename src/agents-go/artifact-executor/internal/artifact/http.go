package artifact

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var artifactPathRe = regexp.MustCompile(`^/v1/artifacts/([0-9a-f-]{36})$`)

// Handle is the http.Handler entry point.
func (e *Engine) Handle(w http.ResponseWriter, r *http.Request) {
	route := classifyRoute(r)
	recorder := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
	requestCtx, cancel := context.WithTimeout(r.Context(), e.opts.RequestTimeout)
	defer cancel()
	defer func() {
		if recovered := recover(); recovered != nil {
			e.logger.Error("panic while handling request", "path", r.URL.RequestURI(), "panic", recovered)
			writeJSON(recorder, http.StatusInternalServerError, map[string]any{
				"ok": false, "error": "artifact_pipeline_failed", "secrets_exposed": false,
			})
		}
	}()
	defer func() {
		e.metrics.ObserveRequest(r.Method, route, recorder.status)
	}()
	e.handle(recorder, r.WithContext(requestCtx))
}

func (e *Engine) handle(w http.ResponseWriter, r *http.Request) {
	uri := r.URL.RequestURI()
	switch {
	case r.Method == http.MethodGet && uri == "/health":
		writeJSON(w, http.StatusOK, map[string]any{
			"ok": true, "service": "artifact-executor",
			"base_image": BaseImage, "secrets_exposed": false,
		})
		return
	case r.Method == http.MethodGet && uri == "/healthz":
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "service": "artifact-executor"})
		return
	case r.Method == http.MethodGet && uri == "/readyz":
		e.handleReady(w)
		return
	case r.Method == http.MethodGet && uri == "/metrics":
		var builder strings.Builder
		e.metrics.Render(&builder)
		body := []byte(builder.String())
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
		return
	}

	standard := e.standardAuth(r.Header.Get("Authorization"))
	classic := e.classicAuth(r.Header.Get("Authorization"))

	if r.Method == http.MethodGet {
		if !standard {
			if classic {
				writeJSON(w, http.StatusForbidden, map[string]any{"ok": false, "error": "artifact_token_scope"})
				return
			}
			writeJSON(w, http.StatusUnauthorized, map[string]any{"ok": false, "error": "unauthorized"})
			return
		}
		match := artifactPathRe.FindStringSubmatch(uri)
		if match == nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": "not_found"})
			return
		}
		e.handleGetArtifact(w, r.Context(), match[1])
		return
	}
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "method_not_allowed"})
		return
	}
	if !standard && !classic {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"ok": false, "error": "unauthorized"})
		return
	}
	body, err := readBody(r, e.opts.MaxBodyBytes)
	if err != nil {
		var tooLarge errTooLarge
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]any{"ok": false, "error": "body_too_large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid_json"})
		return
	}
	decoded, decodeErr := decodeBody(body)
	if decodeErr != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid_json"})
		return
	}
	payload, isObject := objValue(decoded)
	profile := ""
	if isObject {
		profile = textValue(payload["profile"])
	}
	classicRequest := uri == "/v1/build" && profile == "classic-static-v2"
	if standard && classicRequest {
		writeJSON(w, http.StatusForbidden, map[string]any{"ok": false, "error": "classic_token_required"})
		return
	}
	if !standard && !classicRequest {
		writeJSON(w, http.StatusForbidden, map[string]any{"ok": false, "error": "artifact_token_scope"})
		return
	}
	if !isObject {
		if uri == "/v1/multiservice/build" || strings.HasPrefix(uri, "/v1/toolchain/") {
			writeError(w, artifactError("invalid_request", "A solicitação deve ser um objeto.", "", 400, nil))
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "artifact_pipeline_failed", "secrets_exposed": false})
		return
	}

	switch uri {
	case "/v1/artifacts":
		result, err := e.buildStatic(r.Context(), payload)
		e.writeResult(w, result, err)
	case "/v1/build":
		if classicRequest {
			result, err := e.buildClassicV2(r.Context(), payload)
			e.writeResult(w, result, err)
			return
		}
		effective := effectiveProfile(uri, payload)
		switch effective {
		case "static-v1":
			result, err := e.buildStatic(r.Context(), payload)
			e.writeResult(w, result, err)
		case "multiservice-v1":
			result, err := e.buildMultiservice(r.Context(), payload)
			e.writeResult(w, result, err)
		default:
			writeInvalidProfile(w)
		}
	case "/v1/multiservice/build":
		switch effectiveProfile(uri, payload) {
		case "multiservice-v1":
			result, err := e.buildMultiservice(r.Context(), payload)
			e.writeResult(w, result, err)
		case "static-v1":
			result, err := e.buildStatic(r.Context(), payload)
			e.writeResult(w, result, err)
		default:
			writeInvalidProfile(w)
		}
	case "/v1/toolchain/validate":
		result, err := e.validateToolchainArchive(r.Context(), payload)
		e.writeResult(w, result, err)
	case "/v1/toolchain/build":
		result, err := e.buildToolchainBundle(r.Context(), payload)
		e.writeResult(w, result, err)
	default:
		writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": "not_found"})
	}
}

func (e *Engine) handleGetArtifact(w http.ResponseWriter, ctx context.Context, buildID string) {
	record, found, err := e.store.Get(ctx, buildID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "artifact_pipeline_failed", "secrets_exposed": false})
		return
	}
	if !found {
		writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": "artifact_not_found"})
		return
	}
	var artifact any
	if len(record.Result) > 0 {
		if err := decodeJSONBytes(record.Result, &artifact); err != nil {
			artifact = nil
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "status": record.Status, "artifact": artifact})
}

func (e *Engine) handleReady(w http.ResponseWriter) {
	checks := map[string]any{}
	ready := true
	if err := os.MkdirAll(e.opts.StateRoot, 0o755); err != nil {
		checks["state_writable"] = false
		ready = false
	} else {
		probe := filepath.Join(e.opts.StateRoot, ".ready-probe")
		if err := os.WriteFile(probe, []byte("ok"), 0o600); err != nil {
			checks["state_writable"] = false
			ready = false
		} else {
			_ = os.Remove(probe)
			checks["state_writable"] = true
		}
	}
	checks["token_configured"] = e.opts.Token != ""
	if e.opts.Token == "" {
		ready = false
	}
	status := http.StatusOK
	if !ready {
		status = http.StatusServiceUnavailable
	}
	writeJSON(w, status, map[string]any{"ok": ready, "service": "artifact-executor", "checks": checks})
}

func (e *Engine) standardAuth(header string) bool {
	if e.opts.Token == "" {
		return false
	}
	return constantTimeEqual(header, "Bearer "+e.opts.Token)
}

func (e *Engine) classicAuth(header string) bool {
	if e.opts.ClassicToken == "" {
		return false
	}
	return constantTimeEqual(header, "Bearer "+e.opts.ClassicToken)
}

func constantTimeEqual(left, right string) bool {
	return subtle.ConstantTimeCompare([]byte(left), []byte(right)) == 1
}

func (e *Engine) writeResult(w http.ResponseWriter, result map[string]any, err error) {
	if err == nil {
		writeJSON(w, http.StatusOK, result)
		return
	}
	if err != nil {
		writeError(w, err)
	}
}

func writeError(w http.ResponseWriter, err error) {
	var contractErr *Error
	if errors.As(err, &contractErr) {
		writeJSON(w, contractErr.Status, map[string]any{
			"ok": false, "error": contractErr.Dict(), "secrets_exposed": false,
		})
		return
	}
	var valueErr *ValueError
	if errors.As(err, &valueErr) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": valueErr.Message})
		return
	}
	if errors.Is(err, context.DeadlineExceeded) {
		writeJSON(w, http.StatusGatewayTimeout, map[string]any{"ok": false, "error": "request_timeout", "secrets_exposed": false})
		return
	}
	writeJSON(w, http.StatusInternalServerError, map[string]any{
		"ok": false, "error": "artifact_pipeline_failed", "secrets_exposed": false,
	})
}

func writeInvalidProfile(w http.ResponseWriter) {
	writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
		"ok": false,
		"error": map[string]any{
			"code":    "invalid_profile",
			"message": "profile deve ser static-v1 ou multiservice-v1.",
		},
	})
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	raw, err := marshalJSON(body)
	if err != nil {
		raw = []byte(`{"ok":false,"error":"artifact_pipeline_failed","secrets_exposed":false}`)
		status = http.StatusInternalServerError
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Length", strconv.Itoa(len(raw)))
	w.WriteHeader(status)
	_, _ = w.Write(raw)
}

func readBody(r *http.Request, limit int64) ([]byte, error) {
	if limit <= 0 {
		limit = 4 * 1024 * 1024
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > limit {
		return nil, errTooLarge{}
	}
	return body, nil
}

func decodeBody(body []byte) (any, error) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return map[string]any{}, nil
	}
	decoder := json.NewDecoder(bytes.NewReader(trimmed))
	decoder.UseNumber()
	var decoded any
	if err := decoder.Decode(&decoded); err != nil {
		return nil, err
	}
	return decoded, nil
}

func effectiveProfile(uri string, payload map[string]any) string {
	profile := textValue(payload["profile"])
	if profile == "" && strings.HasSuffix(uri, "/multiservice/build") {
		return "multiservice-v1"
	}
	return profile
}

func classifyRoute(r *http.Request) string {
	uri := r.URL.RequestURI()
	if r.Method == http.MethodGet {
		switch uri {
		case "/health", "/healthz", "/readyz", "/metrics":
			return strings.TrimPrefix(uri, "/")
		}
		if artifactPathRe.MatchString(uri) {
			return "artifact_get"
		}
		return "other"
	}
	if r.Method == http.MethodPost {
		switch uri {
		case "/v1/artifacts":
			return "artifact_build"
		case "/v1/build":
			return "build"
		case "/v1/multiservice/build":
			return "multiservice_build"
		case "/v1/toolchain/validate":
			return "toolchain_validate"
		case "/v1/toolchain/build":
			return "toolchain_build"
		}
	}
	return "other"
}

// Handler exposes the engine as an http.Handler together with a graceful
// shutdown helper used by main.
func (e *Engine) Handler() http.Handler { return http.HandlerFunc(e.Handle) }

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(status int) {
	r.status = status
	r.ResponseWriter.WriteHeader(status)
}

// ServerTimeouts returns the HTTP server timeouts applied by main.
func ServerTimeouts() (readHeader, read, write, idle time.Duration) {
	return 10 * time.Second, 30 * time.Second, 0, 120 * time.Second
}
