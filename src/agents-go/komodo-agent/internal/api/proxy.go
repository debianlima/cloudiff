package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

const proxyPrefix = "/cloudif/executor"

var (
	proxyDeploymentPath = regexp.MustCompile(`^/cloudif/executor/v1/deployments/(dep_[a-f0-9]{24})$`)
	proxyRuntimePath    = regexp.MustCompile(`^/cloudif/executor/v1/projects/([a-z0-9][a-z0-9-]{0,62})/runtime-state$`)
	proxyComposeSource  = regexp.MustCompile(`^/cloudif/executor/v1/compose-sources/([a-z0-9][a-z0-9-]{0,62})$`)
	proxyComposeSnap    = regexp.MustCompile(`^/cloudif/executor/v1/compose-snapshots/(snap_[a-f0-9]{24})$`)
)

type proxyPlan struct {
	name       string
	downstream string
	timeout    time.Duration
	payload    map[string]any
}

// handleExecutorProxy implements the exact legacy allowlist for
// /cloudif/executor/*: method, path, query, body limit, per-route timeout,
// upstream token and the secret-contract check.
func (s *Server) handleExecutorProxy(w http.ResponseWriter, r *http.Request) {
	plan, status, code := s.planProxy(w, r)
	if code != "" {
		s.metrics.Inc("cloudif_komodo_agent_executor_proxy_total", map[string]string{
			"route": "invalid", "code": fmt.Sprintf("%d", status),
		})
		writeJSON(w, status, errorEnvelope(code, nil))
		return
	}

	// Legacy ordering: unknown subpaths answer 404 before auth is checked.
	if !s.authorize(w, r, Route{Auth: AuthExecutor}) {
		return
	}

	target := strings.TrimRight(s.cfg.ExecutorProxy.Target, "/") + plan.downstream
	var body io.Reader
	if plan.payload != nil {
		raw, err := json.Marshal(plan.payload)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, errorEnvelope("invalid_request", nil))
			return
		}
		body = bytes.NewReader(raw)
	}

	ctx, cancel := context.WithTimeout(r.Context(), plan.timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, r.Method, target, body)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, errorEnvelope("executor_proxy_unavailable", map[string]any{
			"error_type": "build_request_failed",
		}))
		return
	}
	req.Header.Set("Authorization", "Bearer "+s.cfg.ExecutorToken.Reveal())
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "CloudIF-Komodo-Executor-Gateway/1.0")
	if rid := r.Header.Get("X-Request-Id"); rid != "" {
		req.Header.Set("X-Request-Id", rid)
	} else if rid := w.Header().Get("X-Request-Id"); rid != "" {
		req.Header.Set("X-Request-Id", rid)
	}

	resp, err := s.proxyHTTP.Do(req)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			s.proxyMetric(plan.name, http.StatusBadGateway)
			writeJSON(w, http.StatusBadGateway, errorEnvelope("executor_proxy_unavailable", map[string]any{
				"error_type": "timeout",
			}))
			return
		}
		s.proxyMetric(plan.name, http.StatusBadGateway)
		writeJSON(w, http.StatusBadGateway, errorEnvelope("executor_proxy_unavailable", map[string]any{
			"error_type": proxyErrorType(err),
		}))
		return
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 16*1024*1024+1))
	if err != nil {
		s.proxyMetric(plan.name, http.StatusBadGateway)
		writeJSON(w, http.StatusBadGateway, errorEnvelope("executor_proxy_unavailable", map[string]any{
			"error_type": "read_response_failed",
		}))
		return
	}
	if len(raw) > 16*1024*1024 {
		s.proxyMetric(plan.name, http.StatusBadGateway)
		writeJSON(w, http.StatusBadGateway, errorEnvelope("executor_proxy_contract_invalid", map[string]any{
			"detail": "response too large",
		}))
		return
	}

	var decoded map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&decoded); err != nil || decoded == nil {
		if resp.StatusCode >= 200 && resp.StatusCode <= 299 {
			s.proxyMetric(plan.name, http.StatusBadGateway)
			writeJSON(w, http.StatusBadGateway, errorEnvelope("executor_proxy_contract_invalid", nil))
			return
		}
		s.proxyMetric(plan.name, resp.StatusCode)
		writeJSON(w, resp.StatusCode, errorEnvelope("executor_request_failed", nil))
		return
	}
	if err := requireEOF(dec); err != nil {
		if resp.StatusCode >= 200 && resp.StatusCode <= 299 {
			s.proxyMetric(plan.name, http.StatusBadGateway)
			writeJSON(w, http.StatusBadGateway, errorEnvelope("executor_proxy_contract_invalid", nil))
			return
		}
		s.proxyMetric(plan.name, resp.StatusCode)
		writeJSON(w, resp.StatusCode, errorEnvelope("executor_request_failed", nil))
		return
	}

	if truthy(decoded["secretValuesIncluded"]) || truthy(decoded["secretReferencesIncluded"]) {
		s.proxyMetric(plan.name, http.StatusBadGateway)
		writeJSON(w, http.StatusBadGateway, errorEnvelope("executor_proxy_secret_contract_invalid", nil))
		return
	}

	s.proxyMetric(plan.name, resp.StatusCode)
	writeJSON(w, resp.StatusCode, decoded)
}

func (s *Server) proxyMetric(route string, code int) {
	s.metrics.Inc("cloudif_komodo_agent_executor_proxy_total", map[string]string{
		"route": route, "code": fmt.Sprintf("%d", code),
	})
}

func truthy(v any) bool {
	b, ok := v.(bool)
	return ok && b
}

func proxyErrorType(err error) string {
	if err == nil {
		return ""
	}
	msg := strings.ToLower(err.Error())
	switch {
	case errors.Is(err, context.Canceled):
		return "canceled"
	case strings.Contains(msg, "connection refused"):
		return "connection_refused"
	case strings.Contains(msg, "no such host"):
		return "dns_failure"
	case strings.Contains(msg, "timeout"), strings.Contains(msg, "deadline"):
		return "timeout"
	default:
		return "transport_error"
	}
}

// planProxy validates method/path/query/body and returns the downstream route.
func (s *Server) planProxy(w http.ResponseWriter, r *http.Request) (proxyPlan, int, string) {
	path := r.URL.Path
	switch r.Method {
	case http.MethodGet:
		if m := proxyDeploymentPath.FindStringSubmatch(path); m != nil {
			if r.URL.RawQuery != "" {
				return proxyPlan{}, http.StatusNotFound, "not_found"
			}
			return proxyPlan{name: "deployments.get", downstream: "/v1/deployments/" + m[1], timeout: 30 * time.Second}, 0, ""
		}
		if m := proxyRuntimePath.FindStringSubmatch(path); m != nil {
			env, ok := runtimeEnvironment(r.URL.Query())
			if !ok {
				return proxyPlan{}, http.StatusBadRequest, "invalid_environment"
			}
			return proxyPlan{
				name:       "runtime_state.get",
				downstream: "/v1/projects/" + m[1] + "/runtime-state?environment=" + url.QueryEscape(env),
				timeout:    30 * time.Second,
			}, 0, ""
		}
		if m := proxyComposeSource.FindStringSubmatch(path); m != nil {
			if r.URL.RawQuery != "" {
				return proxyPlan{}, http.StatusNotFound, "not_found"
			}
			return proxyPlan{name: "compose_sources.get", downstream: "/v1/compose-sources/" + m[1], timeout: 30 * time.Second}, 0, ""
		}
		if m := proxyComposeSnap.FindStringSubmatch(path); m != nil {
			if r.URL.RawQuery != "" {
				return proxyPlan{}, http.StatusNotFound, "not_found"
			}
			return proxyPlan{name: "compose_snapshots.get", downstream: "/v1/compose-snapshots/" + m[1], timeout: 30 * time.Second}, 0, ""
		}
		return proxyPlan{}, http.StatusNotFound, "not_found"

	case http.MethodPost:
		if r.URL.RawQuery != "" {
			return proxyPlan{}, http.StatusNotFound, "not_found"
		}
		route, ok := proxyPostRoutes[strings.TrimPrefix(path, proxyPrefix)]
		if !ok {
			return proxyPlan{}, http.StatusNotFound, "not_found"
		}
		if r.ContentLength > s.cfg.ExecutorProxy.MaxBody {
			return proxyPlan{}, http.StatusRequestEntityTooLarge, "request_too_large"
		}
		payload, err := readProxyObject(w, r, s.cfg.ExecutorProxy.MaxBody)
		if err != nil {
			if errors.Is(err, errBodyTooLarge) {
				return proxyPlan{}, http.StatusRequestEntityTooLarge, "request_too_large"
			}
			if errors.Is(err, errInvalidRequest) {
				return proxyPlan{}, http.StatusBadRequest, "invalid_request"
			}
			return proxyPlan{}, http.StatusBadRequest, "invalid_json"
		}
		return proxyPlan{name: strings.TrimPrefix(path, proxyPrefix), downstream: strings.TrimPrefix(path, proxyPrefix), timeout: route, payload: payload}, 0, ""

	case http.MethodDelete:
		if r.URL.RawQuery != "" {
			return proxyPlan{}, http.StatusNotFound, "not_found"
		}
		if m := proxyDeploymentPath.FindStringSubmatch(path); m != nil {
			return proxyPlan{name: "deployments.delete", downstream: "/v1/deployments/" + m[1], timeout: 120 * time.Second}, 0, ""
		}
		if m := proxyComposeSnap.FindStringSubmatch(path); m != nil {
			return proxyPlan{name: "compose_snapshots.delete", downstream: "/v1/compose-snapshots/" + m[1], timeout: 360 * time.Second}, 0, ""
		}
		return proxyPlan{}, http.StatusNotFound, "not_found"

	default:
		return proxyPlan{}, http.StatusNotFound, "not_found"
	}
}

var proxyPostRoutes = map[string]time.Duration{
	"/v1/deployments":                            600 * time.Second,
	"/v1/preview-runtime-snapshots":              1200 * time.Second,
	"/v1/compose-snapshots/deploy":               1200 * time.Second,
	"/v1/compose-deployments/reconfigure":        600 * time.Second,
	"/v1/compose-deployments/promote":            180 * time.Second,
	"/v1/deployments/deactivate":                 120 * time.Second,
	"/v1/publication-bridges/deactivate":         60 * time.Second,
	"/v1/compose-snapshots/rehydrate-historical": 1200 * time.Second,
	"/v1/compose-source-preview-bridge":          120 * time.Second,
	"/v1/publication-bridges":                    120 * time.Second,
	"/v1/publication-bridges/activate":           60 * time.Second,
}

func runtimeEnvironment(q url.Values) (string, bool) {
	if len(q) != 1 {
		return "", false
	}
	values, ok := q["environment"]
	if !ok || len(values) != 1 {
		return "", false
	}
	env := values[0]
	if env != "homologation" && env != "production" {
		return "", false
	}
	return env, true
}

// readProxyObject is stricter than readJSONObject: the upstream contract is a
// JSON object, so arrays/scalars are invalid_request rather than invalid_json.
func readProxyObject(w http.ResponseWriter, r *http.Request, max int64) (map[string]any, error) {
	if r.Body == nil {
		return map[string]any{}, nil
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, max))
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			return nil, errBodyTooLarge
		}
		return nil, errInvalidJSON
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return map[string]any{}, nil
	}
	var v any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		return nil, errInvalidJSON
	}
	if err := requireEOF(dec); err != nil {
		return nil, errInvalidJSON
	}
	m, ok := v.(map[string]any)
	if !ok {
		return nil, errInvalidRequest
	}
	return m, nil
}
