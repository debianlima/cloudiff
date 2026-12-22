package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"runtime/debug"
	"sort"
	"strings"
	"sync"
	"time"

	"cloudiff.local/agents/komodo-agent/internal/authz"
	"cloudiff.local/agents/komodo-agent/internal/config"
	"cloudiff.local/agents/komodo-agent/internal/docker"
	"cloudiff.local/agents/komodo-agent/internal/dockerops"
	"cloudiff.local/agents/komodo-agent/internal/forgejo"
	"cloudiff.local/agents/komodo-agent/internal/hostcmd"
	"cloudiff.local/agents/komodo-agent/internal/komodo"
	"cloudiff.local/agents/komodo-agent/internal/obs"
	"cloudiff.local/agents/komodo-agent/internal/state"
	"cloudiff.local/agents/komodo-agent/internal/version"
)

// Deps are the server dependencies. All external systems are interfaces or
// narrow clients so handlers can be tested without a live Komodo.
type Deps struct {
	Config    *config.Config
	Logger    *slog.Logger
	Metrics   *obs.Metrics
	Komodo    *komodo.Client
	Forgejo   *forgejo.Client
	Docker    *docker.Client
	DockerOps dockerops.DockerOps
	Authz     authz.AuthzSyncer
	Store     state.Store
	Host      hostcmd.Runner
	Warnings  []string
}

type authSnapshot struct {
	Result komodo.AuthResult
	At     time.Time
}

// Server implements the komodo-agent HTTP contract.
type Server struct {
	cfg       *config.Config
	log       *slog.Logger
	metrics   *obs.Metrics
	komodo    *komodo.Client
	forgejo   *forgejo.Client
	docker    *docker.Client
	dockerOps dockerops.DockerOps
	authzSync authz.AuthzSyncer
	store     state.Store
	host      hostcmd.Runner
	warnings  []string
	started   time.Time
	routes    []Route

	// Legacy host paths, injectable for tests.
	stackRoot          string
	baseStateDir       string
	checkoutTimeout    time.Duration
	checkoutPoll       time.Duration
	stackPollDelay     time.Duration
	metadataPollDelay  time.Duration
	publicationRoot    string
	stageRuntimeRoot   string
	previewDataRoot    string
	deployCheckoutWait time.Duration
	authzHelper        string
	authzStateDir      string
	projectStateDir    string
	repairDelay        time.Duration

	// Legacy derived-resource roots for stack destroy (injectable for tests).
	publicationsRoot       string
	publicationSecretsRoot string

	// Operation polling and compose retry cadence for the lifecycle routes
	// (injectable so tests do not sleep for the legacy 4s/0.5s intervals).
	operationPollInterval time.Duration
	composeRetryDelay     time.Duration

	proxyHTTP *http.Client

	// legacyProxy is the strangler fallback for routes that are still 501 in
	// the Go catalog. It is enabled only when KOMODO_AGENT_LEGACY_URL is set;
	// the URL must be a loopback sidecar (the legacy Python on 127.0.0.1:18097).
	legacyProxy *httputil.ReverseProxy
	legacyToken string

	// smokeTargets is the fixed local smoke allowlist. The legacy handler only
	// knows one project; keeping the map internal means a caller can never
	// choose an arbitrary URL (SSRF).
	smokeTargets map[string]string
	smokeClient  *http.Client

	authMu   sync.RWMutex
	authSnap authSnapshot
}

// New builds the server.
func New(d Deps) *Server {
	log := d.Logger
	if log == nil {
		log = obs.NewLogger("info", nil)
	}
	metrics := d.Metrics
	if metrics == nil {
		metrics = obs.NewMetrics()
	}
	host := d.Host
	if host == nil {
		host = hostcmd.Exec{}
	}
	s := &Server{
		cfg:                d.Config,
		log:                log,
		metrics:            metrics,
		komodo:             d.Komodo,
		forgejo:            d.Forgejo,
		docker:             d.Docker,
		dockerOps:          d.DockerOps,
		authzSync:          d.Authz,
		store:              d.Store,
		host:               host,
		warnings:           append([]string(nil), d.Warnings...),
		started:            time.Now(),
		stackRoot:          "/etc/komodo/stacks",
		baseStateDir:       "/var/lib/cloudiff/komodo-agent",
		stackPollDelay:     time.Second,
		metadataPollDelay:  2 * time.Second,
		publicationRoot:    "/srv/cloudif/publications",
		stageRuntimeRoot:   "/srv/cloudif/stage-runtime",
		previewDataRoot:    "/srv/cloudif/preview-data",
		deployCheckoutWait: 180 * time.Second,
		checkoutTimeout:    180 * time.Second,
		checkoutPoll:       3 * time.Second,
		authzHelper:        "/usr/local/sbin/cloudif-komodo-project-authz.py",
		authzStateDir:      legacyAuthzStateDir,
		projectStateDir:    legacyProjectStateDir,
		repairDelay:        4 * time.Second,

		publicationsRoot:       "/srv/cloudif/publications",
		publicationSecretsRoot: "/srv/cloudif/publication-secrets",
		operationPollInterval:  4 * time.Second,
		composeRetryDelay:      500 * time.Millisecond,
		proxyHTTP: &http.Client{
			// No overall timeout: each proxied route applies its own deadline.
			Transport: &http.Transport{
				Proxy:                 nil, // executor is internal
				MaxIdleConns:          20,
				IdleConnTimeout:       90 * time.Second,
				TLSHandshakeTimeout:   10 * time.Second,
				ExpectContinueTimeout: 2 * time.Second,
			},
		},
		// Fixed legacy target for /komodo/stack/http-smoke. It is a variable so
		// tests can point it at an httptest server; callers cannot set it.
		smokeTargets: map[string]string{
			"sistema-de-biblioteca-teste": "http://127.0.0.1:18080/",
		},
		smokeClient: &http.Client{
			Timeout: 8 * time.Second,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= 5 {
					return errors.New("too many redirects")
				}
				if req.URL.Host != via[0].URL.Host {
					return errors.New("cross-host redirect refused")
				}
				return nil
			},
		},
	}
	s.routes = s.buildRoutes()
	if raw := strings.TrimSpace(os.Getenv("KOMODO_AGENT_LEGACY_URL")); raw != "" {
		u, err := url.Parse(raw)
		if err == nil && (u.Hostname() == "127.0.0.1" || u.Hostname() == "localhost" || u.Hostname() == "::1") {
			s.legacyToken = strings.TrimSpace(os.Getenv("KOMODO_AGENT_LEGACY_TOKEN"))
			s.legacyProxy = &httputil.ReverseProxy{
				Director: func(req *http.Request) {
					req.URL.Scheme = u.Scheme
					req.URL.Host = u.Host
					req.Host = u.Host
					req.Header.Set("X-CloudIF-Served-By", "go-proxy")
					if s.legacyToken != "" {
						req.Header.Set("X-CloudIF-Token", s.legacyToken)
					}
				},
				ModifyResponse: func(resp *http.Response) error {
					resp.Header.Set("X-CloudIF-Served-By", "legacy")
					return nil
				},
				ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
					s.metrics.Inc("cloudif_komodo_agent_legacy_proxy_errors_total", map[string]string{"route": r.URL.Path})
					writeJSON(w, http.StatusBadGateway, errorEnvelope("legacy_unavailable", map[string]any{"path": r.URL.Path}))
				},
			}
		} else {
			s.warnings = append(s.warnings, "KOMODO_AGENT_LEGACY_URL ignored: sidecar must be loopback (127.0.0.1/localhost/::1)")
		}
	}
	metrics.SetBuildInfo(version.Version, version.Contract, runtimeVersion())
	metrics.SetGauge("cloudif_komodo_agent_config_warnings", nil, float64(len(s.warnings)))
	return s
}

func runtimeVersion() string { return strings.TrimSpace(debugBuild()) }

func debugBuild() string {
	if bi, ok := debug.ReadBuildInfo(); ok {
		return bi.GoVersion
	}
	return "unknown"
}

// Routes exposes the catalog (read-only, used by tests).
func (s *Server) Routes() []Route { return append([]Route(nil), s.routes...) }

// StartBackground runs the Komodo auth probe until ctx is cancelled. The first
// probe is asynchronous so a slow or unreachable Komodo never delays the HTTP
// listener.
func (s *Server) StartBackground(ctx context.Context) {
	if s.komodo == nil {
		return
	}
	probe := func() {
		pctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		res := s.komodo.CheckAuth(pctx)
		s.authMu.Lock()
		s.authSnap = authSnapshot{Result: res, At: time.Now()}
		s.authMu.Unlock()
		s.metrics.SetGauge("cloudif_komodo_agent_ready", map[string]string{"component": "komodo"}, boolGauge(res.OK))
	}
	go probe()
	go func() {
		t := time.NewTicker(s.cfg.AuthProbeInterval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				probe()
			}
		}
	}()
}

func boolGauge(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

func (s *Server) cachedAuth(maxAge time.Duration) (authSnapshot, bool) {
	s.authMu.RLock()
	defer s.authMu.RUnlock()
	if s.authSnap.At.IsZero() {
		return authSnapshot{}, false
	}
	if maxAge > 0 && time.Since(s.authSnap.At) > maxAge {
		return s.authSnap, false
	}
	return s.authSnap, true
}

func (s *Server) storeAuthSnapshot(res komodo.AuthResult) {
	s.authMu.Lock()
	s.authSnap = authSnapshot{Result: res, At: time.Now()}
	s.authMu.Unlock()
	s.metrics.SetGauge("cloudif_komodo_agent_ready", map[string]string{"component": "komodo"}, boolGauge(res.OK))
}

// ServeHTTP implements the dispatcher, auth gate, body limit, timeout,
// panic recovery, metrics and structured access log.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	rec := &responseRecorder{ResponseWriter: w, status: http.StatusOK}
	rid := requestID(r)
	rec.Header().Set("X-Request-Id", rid)
	rec.Header().Set("Cache-Control", "no-store")
	rec.Header().Set("X-Content-Type-Options", "nosniff")
	s.metrics.Add("cloudif_komodo_agent_http_inflight_requests", nil, 1)
	defer s.metrics.Add("cloudif_komodo_agent_http_inflight_requests", nil, -1)

	routeName := "unmatched"
	route := Route{Name: "unmatched"}
	defer func() {
		elapsed := time.Since(start)
		s.metrics.Inc("cloudif_komodo_agent_http_requests_total", map[string]string{
			"route": routeName, "method": r.Method, "code": fmt.Sprintf("%d", rec.status),
		})
		s.metrics.Observe("cloudif_komodo_agent_http_request_duration_seconds",
			map[string]string{"route": routeName, "method": r.Method}, elapsed.Seconds())
		attrs := []any{
			"route", routeName,
			"method", r.Method,
			"path", r.URL.Path,
			"status", rec.status,
			"duration_ms", float64(elapsed.Microseconds()) / 1000.0,
			"bytes", rec.bytes,
			"remote", remoteIP(r),
			"request_id", rid,
		}
		switch {
		case rec.status >= 500:
			s.log.Error("http_request", attrs...)
		case rec.status >= 400:
			s.log.Warn("http_request", attrs...)
		default:
			s.log.Info("http_request", attrs...)
		}
	}()

	found := false
	for _, candidate := range s.routes {
		if candidate.matches(r.Method, r.URL.Path) {
			route = candidate
			found = true
			break
		}
	}
	if !found {
		writeJSON(rec, http.StatusNotFound, errorEnvelope("not_found", map[string]any{"path": r.URL.RequestURI()}))
		return
	}
	routeName = route.Name

	if !route.DeferredAuth {
		if !s.authorize(rec, r, route) {
			return
		}
	}

	if r.Body != nil {
		r.Body = http.MaxBytesReader(rec, r.Body, s.cfg.Limits.MaxBody)
	}

	ctx := r.Context()
	cancel := func() {}
	switch {
	case route.Timeout < 0:
		// Handler owns the deadline (executor proxy routes).
	case route.Timeout > 0:
		ctx, cancel = context.WithTimeout(ctx, route.Timeout)
	default:
		ctx, cancel = context.WithTimeout(ctx, s.cfg.Limits.RequestTimeout)
	}
	defer cancel()
	r = r.WithContext(ctx)

	defer func() {
		if p := recover(); p != nil {
			s.log.Error("panic_recovered", "route", routeName, "panic", fmt.Sprintf("%v", p), "stack", truncate(string(debug.Stack()), 2000))
			if !rec.wrote {
				writeJSON(rec, http.StatusInternalServerError, errorEnvelope("internal_error", nil))
			}
		}
	}()

	if !route.Implemented && s.legacyProxy != nil {
		s.metrics.Inc("cloudif_komodo_agent_legacy_proxy_total", map[string]string{"route": route.Name, "method": r.Method})
		s.legacyProxy.ServeHTTP(rec, r)
		return
	}

	route.Handler(rec, r)
}

func remoteIP(r *http.Request) string {
	host := r.RemoteAddr
	if i := strings.LastIndexByte(host, ':'); i > 0 && strings.Count(host, ":") == 1 {
		return host[:i]
	}
	return host
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	if !s.cfg.MetricsEnabled {
		writeJSON(w, http.StatusNotFound, errorEnvelope("not_found", map[string]any{"path": r.URL.Path}))
		return
	}
	s.metrics.Handler().ServeHTTP(w, r)
}

func (s *Server) handleAgentRoutes(w http.ResponseWriter, _ *http.Request) {
	type routeView struct {
		Name        string `json:"name"`
		Method      string `json:"method"`
		Path        string `json:"path"`
		Prefix      bool   `json:"prefix,omitempty"`
		Auth        string `json:"auth"`
		ReadOnly    bool   `json:"read_only"`
		Implemented bool   `json:"implemented"`
		Reason      string `json:"reason,omitempty"`
		LegacyRef   string `json:"legacy_ref,omitempty"`
	}
	views := make([]routeView, 0, len(s.routes))
	implemented := 0
	for _, r := range s.routes {
		if r.Implemented {
			implemented++
		}
		views = append(views, routeView{
			Name: r.Name, Method: r.Method, Path: r.Path, Prefix: r.Prefix,
			Auth: string(r.Auth), ReadOnly: r.ReadOnly, Implemented: r.Implemented,
			Reason: r.Reason, LegacyRef: r.LegacyRef,
		})
	}
	sort.SliceStable(views, func(i, j int) bool {
		if views[i].Path == views[j].Path {
			return views[i].Method < views[j].Method
		}
		return views[i].Path < views[j].Path
	})
	stateInfo := map[string]any{"mode": "none", "authoritative": false}
	if s.store != nil {
		stateInfo = map[string]any{"mode": s.store.Mode(), "authoritative": s.store.Authoritative()}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                  true,
		"service":             "cloudif-komodo-agent",
		"implementation":      "go",
		"version":             version.Version,
		"contract":            version.Contract,
		"auth_mode":           string(s.cfg.AuthMode),
		"state":               stateInfo,
		"warnings":            nonNilStrings(s.warnings),
		"route_count":         len(views),
		"implemented_count":   implemented,
		"unimplemented_count": len(views) - implemented,
		"routes":              views,
	})
}

func (s *Server) handleNotImplemented(w http.ResponseWriter, r *http.Request, route Route) {
	s.metrics.Inc("cloudif_komodo_agent_not_implemented_total", map[string]string{"route": route.Name})
	writeJSON(w, http.StatusNotImplemented, map[string]any{
		"ok":             false,
		"error":          "not_implemented",
		"route":          route.Path,
		"method":         route.Method,
		"implementation": "pending",
		"reason":         route.Reason,
		"legacy_ref":     route.LegacyRef,
		"status_doc":     "STATUS.md#route-matrix",
	})
}
