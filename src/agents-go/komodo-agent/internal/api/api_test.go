package api

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"cloudiff.local/agents/komodo-agent/internal/config"
	"cloudiff.local/agents/komodo-agent/internal/dockerops"
	"cloudiff.local/agents/komodo-agent/internal/forgejo"
	"cloudiff.local/agents/komodo-agent/internal/komodo"
	"cloudiff.local/agents/komodo-agent/internal/obs"
	"cloudiff.local/agents/komodo-agent/internal/state"
)

const (
	testRepoID  = "aaaaaaaaaaaaaaaaaaaaaaaa"
	testStackID = "bbbbbbbbbbbbbbbbbbbbbbbb"
)

type fakeKomodo struct {
	mu       sync.Mutex
	calls    []string
	params   []map[string]any
	force    int
	forceRaw string
	override func(op string, params map[string]any) (int, string)
}

func (f *fakeKomodo) handler(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	var body struct {
		Type   string         `json:"type"`
		Params map[string]any `json:"params"`
	}
	_ = json.Unmarshal(raw, &body)
	f.mu.Lock()
	f.calls = append(f.calls, body.Type)
	f.params = append(f.params, body.Params)
	force := f.force
	forceRaw := f.forceRaw
	override := f.override
	f.mu.Unlock()

	if force != 0 {
		w.WriteHeader(force)
		_, _ = w.Write([]byte(forceRaw))
		return
	}
	if override != nil {
		status, payload := override(body.Type, body.Params)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(payload))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(defaultKomodoResponse(body.Type)))
}

func (f *fakeKomodo) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

// paramsFor returns every captured params object for an operation, in order.
func (f *fakeKomodo) paramsFor(op string) []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := []map[string]any{}
	for i, call := range f.calls {
		if call == op {
			out = append(out, f.params[i])
		}
	}
	return out
}

// called reports whether an operation reached Komodo.
func (f *fakeKomodo) called(op string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, call := range f.calls {
		if call == op {
			return true
		}
	}
	return false
}

func defaultKomodoResponse(op string) string {
	stack := `{"_id":{"$oid":"` + testStackID + `"},"name":"cloudif-demo","info":{
		"state":"running","status":"running","missing_files":[],"remote_errors":[],
		"latest_hash":"abc123","deployed_hash":"abc123","deployed_message":"ok",
		"deployed_services":["web"],"latest_services":["web"],"server_id":"srv-1"},
		"config":{"repo":"cloudif/cloudif-demo","branch":"main","file_paths":["docker-compose.yml"],"reclone":false,"git_account":"cloudif-bot"}}`
	repo := `{"_id":{"$oid":"` + testRepoID + `"},"name":"cloudif-demo","info":{
		"last_pulled_at":"2026-12-13","latest_hash":"abc123","latest_message":"m","cloned_hash":"abc123","cloned_message":"m"},
		"config":{"repo":"cloudif/cloudif-demo","branch":"main","git_account":"cloudif-bot"}}`
	switch op {
	case "ListStacks":
		return `[` + stack + `]`
	case "GetStack":
		return stack
	case "ListRepos":
		return `[` + repo + `]`
	case "GetRepo":
		return repo
	case "GetStackActionState", "GetRepoActionState":
		return `{}`
	case "ListStackServices":
		return `[{"service":"web","container":{"name":"cloudif-demo-web-1","state":"running","health":"healthy"}}]`
	case "ListAllDockerContainers":
		return `[]`
	case "ListServers":
		return `[{"_id":"srv-1","name":"Local","info":{"state":"ok"}}]`
	default:
		return `{"ok":true}`
	}
}

type upstreamCapture struct {
	mu      sync.Mutex
	method  string
	path    string
	query   string
	auth    string
	body    string
	calls   int
	respond func(w http.ResponseWriter, r *http.Request)
}

func (u *upstreamCapture) handler(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	u.mu.Lock()
	u.method = r.Method
	u.path = r.URL.Path
	u.query = r.URL.RawQuery
	u.auth = r.Header.Get("Authorization")
	u.body = string(raw)
	u.calls++
	respond := u.respond
	u.mu.Unlock()
	if respond != nil {
		respond(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"ok":true}`))
}

func (u *upstreamCapture) snapshot() (string, string, string, string, string, int) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.method, u.path, u.query, u.auth, u.body, u.calls
}

type fakeForgejo struct {
	mu      sync.Mutex
	handler func(w http.ResponseWriter, r *http.Request)
}

func (f *fakeForgejo) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	h := f.handler
	f.mu.Unlock()
	if h != nil {
		h(w, r)
		return
	}
	_, _ = w.Write([]byte(`[{"sha":"0123456789abcdef","html_url":"https://git/c/1",
			"commit":{"message":"hello","author":{"name":"Ana","date":"2026-12-13T00:00:00Z"}}}]`))
}

type testEnv struct {
	api       *Server
	cfg       *config.Config
	komodo    *fakeKomodo
	store     *state.Memory
	upstream  *upstreamCapture
	forgejo   *fakeForgejo
	dockerOps *dockerops.Fake
}

func newTestEnv(t *testing.T, mutate func(*config.Config)) *testEnv {
	t.Helper()
	fk := &fakeKomodo{}
	komodoSrv := httptest.NewServer(http.HandlerFunc(fk.handler))
	t.Cleanup(komodoSrv.Close)

	fj := &fakeForgejo{}
	forgejoSrv := httptest.NewServer(fj)
	t.Cleanup(forgejoSrv.Close)

	up := &upstreamCapture{}
	upSrv := httptest.NewServer(http.HandlerFunc(up.handler))
	t.Cleanup(upSrv.Close)

	cfg := &config.Config{
		Host:             "127.0.0.1",
		Port:             18098,
		AuthMode:         config.AuthStrict,
		AgentToken:       "agent-token",
		PublicationToken: "pub-token",
		ExecutorToken:    "exec-token",
		Komodo: config.Komodo{
			CoreURL:     komodoSrv.URL,
			ReadPath:    "/read",
			WritePath:   "/write",
			ExecutePath: "/execute",
			APIKey:      "key",
			APISecret:   "secret",
		},
		Forgejo:           config.Forgejo{URL: forgejoSrv.URL, Token: "forgejo-token"},
		ExecutorProxy:     config.ExecutorProxy{Target: upSrv.URL, MaxBody: 2 * 1024 * 1024},
		State:             config.State{Mode: config.StateMemory},
		Limits:            config.Limits{MaxBody: 1 << 20, RequestTimeout: 5 * time.Second, ShutdownTimeout: time.Second},
		MetricsEnabled:    true,
		LogLevel:          "error",
		AuthProbeInterval: time.Hour,
	}
	if mutate != nil {
		mutate(cfg)
	}
	store := state.NewMemory()
	dockerOps := dockerops.NewFake(dockerops.DefaultPolicy())
	srv := New(Deps{
		Config:    cfg,
		Logger:    slog.New(slog.NewTextHandler(io.Discard, nil)),
		Metrics:   obs.NewMetrics(),
		Komodo:    komodo.New(cfg.Komodo, nil),
		Forgejo:   forgejo.New(cfg.Forgejo, nil),
		Docker:    nil,
		DockerOps: dockerOps,
		Store:     store,
	})
	// Tests never sleep for the legacy 4s operation poll or the 0.5s compose
	// retry backoff.
	srv.operationPollInterval = time.Millisecond
	srv.composeRetryDelay = 0
	return &testEnv{api: srv, cfg: cfg, komodo: fk, store: store, upstream: up, forgejo: fj, dockerOps: dockerOps}
}

func (e *testEnv) do(method, target, body string, headers map[string]string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, target, strings.NewReader(body))
	if body != "" {
		r.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	e.api.ServeHTTP(w, r)
	return w
}

func agentAuth() map[string]string { return map[string]string{"X-CloudIF-Token": "agent-token"} }

func decodeBody(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode body %q: %v", rec.Body.String(), err)
	}
	return out
}

func TestHealthLivenessAndMetricsArePublic(t *testing.T) {
	env := newTestEnv(t, nil)
	before := env.komodo.callCount()

	for _, path := range []string{"/healthz", "/health", "/metrics"} {
		rec := env.do(http.MethodGet, path, "", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s = %d body=%s", path, rec.Code, rec.Body)
		}
	}
	body := decodeBody(t, env.do(http.MethodGet, "/healthz", "", nil))
	if body["ok"] != true || body["status"] != "live" {
		t.Fatalf("healthz body = %#v", body)
	}
	health := decodeBody(t, env.do(http.MethodGet, "/health", "", nil))
	if health["service"] != "cloudif-komodo-agent" || health["bind"] != "127.0.0.1:18098" {
		t.Fatalf("health body = %#v", health)
	}
	if health["master_auth_ok"] != false {
		t.Fatalf("master_auth_ok should be false before any probe: %#v", health)
	}
	metrics := env.do(http.MethodGet, "/metrics", "", nil)
	if !strings.Contains(metrics.Body.String(), "cloudif_komodo_agent_build_info") {
		t.Fatalf("metrics missing build info: %s", metrics.Body.String())
	}
	if got := env.komodo.callCount(); got != before {
		t.Fatalf("/health, /healthz and /metrics must not call Komodo (calls %d -> %d)", before, got)
	}
}

func TestHealthLegacyUsesCachedProbe(t *testing.T) {
	env := newTestEnv(t, nil)
	env.api.storeAuthSnapshot(komodo.AuthResult{OK: true, Method: "api_key"})
	health := decodeBody(t, env.do(http.MethodGet, "/health", "", nil))
	if health["master_auth_ok"] != true || health["master_method"] != "api_key" {
		t.Fatalf("health = %#v", health)
	}
	if _, ok := health["auth_probe_age_seconds"]; !ok {
		t.Fatalf("missing probe age: %#v", health)
	}
}

func TestReadyzSeparatesLivenessFromReadiness(t *testing.T) {
	env := newTestEnv(t, nil)
	env.komodo.mu.Lock()
	env.komodo.force = http.StatusInternalServerError
	env.komodo.forceRaw = `{"error":"down"}`
	env.komodo.mu.Unlock()
	rec := env.do(http.MethodGet, "/readyz", "", nil)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("readyz with Komodo down = %d body=%s", rec.Code, rec.Body)
	}
	env.komodo.mu.Lock()
	env.komodo.force = 0
	env.komodo.mu.Unlock()
	env.api.storeAuthSnapshot(komodo.AuthResult{OK: true, Method: "api_key"})
	rec = env.do(http.MethodGet, "/readyz", "", nil)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("readyz with non-authoritative state = %d body=%s", rec.Code, rec.Body)
	}
	body := decodeBody(t, rec)
	if body["ok"] != false || body["status"] != "not_ready" {
		t.Fatalf("body = %#v", body)
	}
	comp, _ := body["components"].(map[string]any)
	stateComp, _ := comp["state"].(map[string]any)
	if stateComp["error"] != "non_authoritative_state" {
		t.Fatalf("state component = %#v", stateComp)
	}
}

func TestReadyzFailsClosedWhenStrictTokenMissing(t *testing.T) {
	env := newTestEnv(t, func(c *config.Config) { c.AgentToken = "" })
	env.api.storeAuthSnapshot(komodo.AuthResult{OK: true, Method: "api_key"})
	rec := env.do(http.MethodGet, "/readyz", "", nil)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("readyz = %d", rec.Code)
	}
	body := decodeBody(t, rec)
	if body["dep"] != "auth" || body["error"] != "auth_not_configured" {
		t.Fatalf("body = %#v", body)
	}
}

func TestStrictAuthGate(t *testing.T) {
	env := newTestEnv(t, nil)
	cases := []struct {
		name    string
		headers map[string]string
		want    int
	}{
		{"missing", nil, http.StatusUnauthorized},
		{"wrong", map[string]string{"X-CloudIF-Token": "wrong"}, http.StatusUnauthorized},
		{"header", agentAuth(), http.StatusOK},
		{"agent header", map[string]string{"X-CloudIF-Agent-Token": "agent-token"}, http.StatusOK},
		{"bearer", map[string]string{"Authorization": "Bearer agent-token"}, http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := env.do(http.MethodGet, "/status", "", tc.headers)
			if rec.Code != tc.want {
				t.Fatalf("status = %d body=%s", rec.Code, rec.Body)
			}
			if tc.want == http.StatusUnauthorized && rec.Header().Get("WWW-Authenticate") == "" {
				t.Fatal("missing WWW-Authenticate")
			}
		})
	}
}

func TestCompatModeReadsArePublicButWritesAreNot(t *testing.T) {
	env := newTestEnv(t, func(c *config.Config) {
		c.AuthMode = config.AuthCompat
		c.AgentToken = ""
	})
	if rec := env.do(http.MethodGet, "/status", "", nil); rec.Code != http.StatusOK {
		t.Fatalf("compat read = %d body=%s", rec.Code, rec.Body)
	}
	rec := env.do(http.MethodPost, "/komodo/project/ensure", "", nil)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("compat write = %d body=%s", rec.Code, rec.Body)
	}
	body := decodeBody(t, rec)
	if body["error"] != "auth_not_configured" {
		t.Fatalf("body = %#v", body)
	}
}

func TestNotImplementedRoutesAreExplicit(t *testing.T) {
	t.Skip("all 66 routes implemented")
	env := newTestEnv(t, nil)
	for _, path := range []string{"/komodo/project/preview/ensure", "/komodo/project/membership/reconcile", "/komodo/publication/deploy"} {
		rec := env.do(http.MethodPost, path, `{}`, map[string]string{
			"X-CloudIF-Token":          "pub-token",
			"Authorization":            "Bearer agent-token",
			"X-CloudIF-Executor-Token": "exec-token",
		})
		if rec.Code != http.StatusNotImplemented {
			t.Fatalf("%s = %d body=%s", path, rec.Code, rec.Body)
		}
		body := decodeBody(t, rec)
		if body["ok"] != false || body["error"] != "not_implemented" || body["route"] == "" || body["reason"] == "" {
			t.Fatalf("%s body = %#v", path, body)
		}
	}
}

func TestUnknownRouteAndMethodMismatch(t *testing.T) {
	env := newTestEnv(t, nil)
	rec := env.do(http.MethodGet, "/nope", "", agentAuth())
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown = %d", rec.Code)
	}
	body := decodeBody(t, rec)
	if body["error"] != "not_found" || body["path"] != "/nope" {
		t.Fatalf("body = %#v", body)
	}
	// DELETE /komodo/project/ensure is not part of the legacy contract.
	if rec := env.do(http.MethodDelete, "/komodo/project/ensure", "", agentAuth()); rec.Code != http.StatusNotFound {
		t.Fatalf("method mismatch = %d", rec.Code)
	}
}

func TestResponseHeadersAndRequestID(t *testing.T) {
	env := newTestEnv(t, nil)
	rec := env.do(http.MethodGet, "/healthz", "", map[string]string{"X-Request-Id": "abc-123"})
	if got := rec.Header().Get("Content-Type"); !strings.HasPrefix(got, "application/json") {
		t.Fatalf("content-type = %q", got)
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("cache-control = %q", rec.Header().Get("Cache-Control"))
	}
	if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("nosniff missing")
	}
	if rec.Header().Get("X-Request-Id") != "abc-123" {
		t.Fatalf("request id = %q", rec.Header().Get("X-Request-Id"))
	}
}

func TestRouteCatalogCompleteness(t *testing.T) {
	env := newTestEnv(t, nil)
	routes := env.api.Routes()
	if len(routes) != 66 {
		t.Fatalf("route count = %d, want 66 (update STATUS.md and CONTRACT.md if intentional)", len(routes))
	}
	names := map[string]bool{}
	implemented := 0
	wantPublication := map[string]bool{
		"containers_telemetry": true, "stack_http_smoke": true, "project_runtime_inspect": true, "project_runtime_info": true,
		"project_audit": true, "project_base_status": true, "project_base_ensure": true,
		"project_base_snapshot": true, "project_preview_status": true, "project_preview_ensure": true,
		"project_preview_recreate": true, "project_preview_terminal": true, "project_preview_snapshot": true,
		"project_stage_terminal": true, "project_terminal_ensure": true, "project_authz_sync": true,
		"project_membership_reconcile": true, "project_repair": true,
	}
	for _, r := range routes {
		if names[r.Name] {
			t.Fatalf("duplicate route name %s", r.Name)
		}
		names[r.Name] = true
		if r.Handler == nil {
			t.Fatalf("route %s has no handler", r.Name)
		}
		if wantPublication[r.Name] && r.Auth != AuthPublication {
			t.Fatalf("route %s auth = %s, want publication (legacy _cloudif_pub_auth)", r.Name, r.Auth)
		}
		if r.Implemented {
			implemented++
			continue
		}
		if r.Reason == "" || r.LegacyRef == "" {
			t.Fatalf("unimplemented route %s must have reason and legacy_ref", r.Name)
		}
	}
	if implemented != 66 {
		t.Fatalf("implemented routes = %d, want 66 (update STATUS.md if intentional)", implemented)
	}
	rec := env.do(http.MethodGet, "/agent/routes", "", agentAuth())
	if rec.Code != http.StatusOK {
		t.Fatalf("/agent/routes = %d body=%s", rec.Code, rec.Body)
	}
	body := decodeBody(t, rec)
	if int(body["route_count"].(float64)) != len(routes) {
		t.Fatalf("route_count = %v want %d", body["route_count"], len(routes))
	}
}

func TestLegacyPublicationAuthClassPreserved(t *testing.T) {
	env := newTestEnv(t, nil)
	// Agent token must not open a route that legacy guarded with
	// KOMODO_PUBLICATION_TOKEN.
	rec := env.do(http.MethodPost, "/komodo/project/audit", "", map[string]string{
		"Authorization": "Bearer agent-token",
	})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("agent token on publication route = %d body=%s", rec.Code, rec.Body)
	}
	rec = env.do(http.MethodPost, "/komodo/project/audit", "", map[string]string{
		"X-CloudIF-Token": "pub-token",
	})
	if rec.Code == http.StatusNotImplemented {
		t.Fatalf("publication token on implemented audit route = 501 body=%s", rec.Body)
	}
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("publication token audit = %d body=%s", rec.Code, rec.Body)
	}
	rec = env.do(http.MethodGet, "/komodo/containers/telemetry", "", map[string]string{
		"Authorization": "Bearer agent-token",
	})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("telemetry agent token = %d", rec.Code)
	}
	// stack/http-smoke is legacy _cloudif_pub_auth too: an agent token must not
	// open it.
	rec = env.do(http.MethodPost, "/komodo/stack/http-smoke", `{"project":"demo"}`, map[string]string{
		"Authorization": "Bearer agent-token",
	})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("http-smoke agent token = %d body=%s", rec.Code, rec.Body)
	}
}

func TestStatusDocumentCoversEveryRoute(t *testing.T) {
	statusRaw, err := os.ReadFile("../../STATUS.md")
	if err != nil {
		t.Fatalf("STATUS.md: %v", err)
	}
	contractRaw, err := os.ReadFile("../../CONTRACT.md")
	if err != nil {
		t.Fatalf("CONTRACT.md: %v", err)
	}
	statusDoc := string(statusRaw)
	contractDoc := string(contractRaw)
	for _, r := range newTestEnv(t, nil).api.Routes() {
		if !strings.Contains(statusDoc, r.Path) {
			t.Errorf("STATUS.md does not mention route %s", r.Path)
		}
		if !strings.Contains(contractDoc, r.Path) {
			t.Errorf("CONTRACT.md does not mention route %s", r.Path)
		}
	}
}

func TestLegacyProxyForUnimplementedRoute(t *testing.T) {
	t.Skip("no 501 routes remain")
	var seenPath, seenToken string
	legacy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenPath = r.URL.Path
		seenToken = r.Header.Get("X-CloudIF-Token")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"served_by":"legacy"}`))
	}))
	defer legacy.Close()
	t.Setenv("KOMODO_AGENT_LEGACY_URL", legacy.URL)
	t.Setenv("KOMODO_AGENT_LEGACY_TOKEN", "legacy-token")
	env := newTestEnv(t, nil)
	rec := env.do(http.MethodPost, "/komodo/project/membership/reconcile", `{"project":"demo"}`, pubAuth())
	if rec.Code != http.StatusOK {
		t.Fatalf("legacy proxy = %d body=%s", rec.Code, rec.Body)
	}
	if seenPath != "/komodo/project/membership/reconcile" || seenToken != "legacy-token" {
		t.Fatalf("legacy saw path=%q token=%q", seenPath, seenToken)
	}
	if rec.Header().Get("X-CloudIF-Served-By") != "legacy" {
		t.Fatalf("served-by = %q", rec.Header().Get("X-CloudIF-Served-By"))
	}
}
