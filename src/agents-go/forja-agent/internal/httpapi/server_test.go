package httpapi

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"cloudiff.local/agents/forja-agent/internal/agent"
	"cloudiff.local/agents/forja-agent/internal/config"
	"cloudiff.local/agents/forja-agent/internal/fileops"
	"cloudiff.local/agents/forja-agent/internal/forgejo"
	"cloudiff.local/agents/forja-agent/internal/identity"
	"cloudiff.local/agents/forja-agent/internal/komodo"
	"cloudiff.local/agents/forja-agent/internal/obs"
	"cloudiff.local/agents/forja-agent/internal/state"
)

type harness struct {
	server *Server
	store  *state.Store
	cfg    config.Config
}

func newHarness(t *testing.T, mutate func(*config.Config)) *harness {
	t.Helper()
	root := t.TempDir()
	cfg := config.Config{
		Addr:           "127.0.0.1:18095",
		Token:          "test-token",
		AllowedClients: []string{"127.0.0.1", "::1"},
		PrivateURL:     "http://127.0.0.1:18095",
		StateDir:       filepath.Join(root, "projects"),
		EventDir:       filepath.Join(root, "events"),
		ArtifactDir:    filepath.Join(root, "artifacts"),
		FileopsDir:     filepath.Join(root, "fileops"),
		Forgejo:        config.Forgejo{Owner: "cloudif", Prefix: "cloudif-"},
		IdentityMode:   "disabled",
		RequestTimeout: 5 * time.Second, IntegrationTimeout: time.Second, ShutdownTimeout: time.Second,
		MaxBodyBytes: 64, ArtifactMaxBytes: 128, ArchiveMaxBytes: 256, ImportMaxBytes: 512,
		UserAgent: "test",
	}
	if mutate != nil {
		mutate(&cfg)
	}
	store, err := state.New(cfg.StateDir, cfg.EventDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ArtifactDir, 0o750); err != nil {
		t.Fatal(err)
	}
	ledger, err := fileops.New(cfg.FileopsDir, nil)
	if err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
	fj := forgejo.New(forgejo.Config{BaseURL: cfg.Forgejo.URL, Token: cfg.Forgejo.Token, Timeout: time.Second})
	fk := komodo.New(komodo.Config{BaseURL: cfg.Komodo.URL, Token: cfg.Komodo.Token, Timeout: time.Second})
	service := agent.New(agent.Deps{
		Config: cfg, Store: store, Fileops: ledger, Repos: fj, Releases: fj, Pulls: fj, Files: fj, Collaborators: fj,
		Archives: fj, Komodo: fk, KomodoAgent: fk, Directory: identity.Disabled{}, Log: logger,
		Metrics: obs.NewMetrics("test"),
	})
	return &harness{
		server: New(cfg, service, logger, obs.NewMetrics("test")),
		store:  store,
		cfg:    cfg,
	}
}

func (h *harness) request(method, path string, body string, headers map[string]string) *httptest.ResponseRecorder {
	var reader *strings.Reader
	if body == "" {
		reader = strings.NewReader("")
	} else {
		reader = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, reader)
	req.RemoteAddr = "127.0.0.1:34567"
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	rec := httptest.NewRecorder()
	h.server.Handler().ServeHTTP(rec, req)
	return rec
}

func decode(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	payload := map[string]any{}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("invalid JSON body %q: %v", rec.Body.String(), err)
	}
	return payload
}

func authHeader() map[string]string {
	return map[string]string{"X-CloudIF-Token": "test-token"}
}

func TestHealthIsPublic(t *testing.T) {
	h := newHarness(t, nil)
	rec := h.request(http.MethodGet, "/health", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("cache-control = %q", got)
	}
	if got := rec.Header().Get("Content-Type"); got != "application/json; charset=utf-8" {
		t.Fatalf("content-type = %q", got)
	}
	body := decode(t, rec)
	if body["ok"] != true || body["service"] != "cloudif-forja-agent-v4" {
		t.Fatalf("body = %v", body)
	}
	if _, exists := body["time"]; !exists {
		t.Fatalf("GET /health must include time: %v", body)
	}
}

func TestHeadHealth(t *testing.T) {
	h := newHarness(t, nil)
	rec := h.request(http.MethodHead, "/health", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if rec.Body.Len() != 0 {
		t.Fatalf("HEAD must not return a body: %q", rec.Body.String())
	}
	rec = h.request(http.MethodHead, "/nope", "", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d", rec.Code)
	}
}

func TestAuthIsRequiredAndFailClosed(t *testing.T) {
	h := newHarness(t, nil)
	rec := h.request(http.MethodGet, "/projects", "", nil)
	if rec.Code != http.StatusForbidden || decode(t, rec)["error"] != "invalid_token" {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = h.request(http.MethodGet, "/projects", "", map[string]string{"X-CloudIF-Token": "wrong"})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("wrong token status = %d", rec.Code)
	}
	rec = h.request(http.MethodGet, "/projects", "", authHeader())
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	body := decode(t, rec)
	if body["ok"] != true || len(body["projects"].([]any)) != 0 {
		t.Fatalf("body = %v", body)
	}
}

func TestBearerTokenAccepted(t *testing.T) {
	h := newHarness(t, nil)
	rec := h.request(http.MethodGet, "/status", "", map[string]string{"Authorization": "Bearer test-token"})
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	body := decode(t, rec)
	forgejoStatus := body["forgejo"].(map[string]any)
	if forgejoStatus["message"] != "FORGEJO_URL vazio." {
		t.Fatalf("forgejo = %v", forgejoStatus)
	}
}

func TestClientAllowlistRejectsValidToken(t *testing.T) {
	h := newHarness(t, nil)
	req := httptest.NewRequest(http.MethodGet, "/projects", nil)
	req.RemoteAddr = "10.62.92.7:5000"
	req.Header.Set("X-CloudIF-Token", "test-token")
	rec := httptest.NewRecorder()
	h.server.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d (allowlist must come before the token)", rec.Code)
	}
}

func TestEmptyServerTokenDeniesEverything(t *testing.T) {
	h := newHarness(t, func(cfg *config.Config) { cfg.Token = "" })
	rec := h.request(http.MethodGet, "/projects", "", authHeader())
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d", rec.Code)
	}
	rec = h.request(http.MethodGet, "/health", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("health must still answer: %d", rec.Code)
	}
}

func TestOperationalEndpoints(t *testing.T) {
	h := newHarness(t, nil)
	for _, path := range []string{"/healthz", "/readyz"} {
		rec := h.request(http.MethodGet, path, "", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s status = %d body=%s", path, rec.Code, rec.Body.String())
		}
	}
	rec := h.request(http.MethodGet, "/metrics", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("metrics status = %d", rec.Code)
	}
	text := rec.Body.String()
	for _, want := range []string{"cloudiff_forja_agent_up 1", "cloudiff_forja_agent_requests_total", "cloudiff_forja_agent_build_info"} {
		if !strings.Contains(text, want) {
			t.Fatalf("metrics missing %q:\n%s", want, text)
		}
	}
}

func TestProjectStatusAndRouting(t *testing.T) {
	h := newHarness(t, nil)
	if _, err := h.store.Save("projeto-a", state.Doc{"name": "A"}); err != nil {
		t.Fatal(err)
	}
	rec := h.request(http.MethodGet, "/project/status?slug=projeto-a", "", authHeader())
	if rec.Code != http.StatusOK || decode(t, rec)["ok"] != true {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = h.request(http.MethodGet, "/project/status?slug=ausente", "", authHeader())
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d", rec.Code)
	}
	rec = h.request(http.MethodGet, "/desconhecido", "", authHeader())
	if rec.Code != http.StatusNotFound || decode(t, rec)["error"] != "not_found" {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestEnsureInvalidSlugReturnsLegacyShape(t *testing.T) {
	h := newHarness(t, nil)
	rec := h.request(http.MethodPost, "/project/ensure", `{"project_slug":"X!"}`,
		map[string]string{"X-CloudIF-Token": "test-token", "Content-Type": "application/json"})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	body := decode(t, rec)
	if body["ok"] != false || body["message"] != "project_slug inválido." {
		t.Fatalf("body = %v", body)
	}
}

func TestAliases(t *testing.T) {
	h := newHarness(t, nil)
	auth := map[string]string{"X-CloudIF-Token": "test-token", "Content-Type": "application/json"}

	rec := h.request(http.MethodPost, "/release/prepare", `{"project":"projeto-a"}`, auth)
	if rec.Code != http.StatusBadRequest || decode(t, rec)["error"] != "invalid_version" {
		t.Fatalf("release alias status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = h.request(http.MethodPost, "/project/release/prepare", `{"project":"projeto-a"}`, auth)
	if rec.Code != http.StatusBadRequest || decode(t, rec)["error"] != "invalid_version" {
		t.Fatalf("release canonical status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = h.request(http.MethodPost, "/proposal/close", `{"project_slug":"projeto-a"}`, auth)
	if rec.Code != http.StatusBadRequest || decode(t, rec)["error"] != "invalid_request" {
		t.Fatalf("proposal alias status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestBodyLimit(t *testing.T) {
	h := newHarness(t, nil)
	big := `{"project_slug":"` + strings.Repeat("a", 200) + `"}`
	rec := h.request(http.MethodPost, "/project/ensure", big,
		map[string]string{"X-CloudIF-Token": "test-token", "Content-Type": "application/json"})
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestInvalidJSON(t *testing.T) {
	h := newHarness(t, nil)
	rec := h.request(http.MethodPost, "/project/ensure", `{`,
		map[string]string{"X-CloudIF-Token": "test-token", "Content-Type": "application/json"})
	if rec.Code != http.StatusBadRequest || decode(t, rec)["error"] != "invalid_json" {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = h.request(http.MethodPost, "/project/ensure", `[]`,
		map[string]string{"X-CloudIF-Token": "test-token", "Content-Type": "application/json"})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("array body status = %d", rec.Code)
	}
}

func TestWebhookAuthBypassAndUnknownProject(t *testing.T) {
	h := newHarness(t, nil)
	rec := h.request(http.MethodPost, "/webhook/forgejo/ausente", `{}`, map[string]string{"X-Forgejo-Signature": "x"})
	if rec.Code != http.StatusNotFound || decode(t, rec)["error"] != "project_not_found" {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = h.request(http.MethodPost, "/webhook/komodo/ausente?token=x", `{}`, nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d", rec.Code)
	}
}

func TestArtifactStageBodyLimit(t *testing.T) {
	h := newHarness(t, func(cfg *config.Config) { cfg.ArtifactMaxBytes = 4 })
	headers := map[string]string{
		"X-CloudIF-Token":            "test-token",
		"X-CloudIF-Artifact-Id":      "art_aaaaaaaaaaaaaaaaaaaaaaaa",
		"X-CloudIF-Project-Slug":     "projeto-a",
		"X-CloudIF-Artifact-Sha256":  strings.Repeat("a", 64),
		"X-CloudIF-Artifact-Size":    "32",
		"X-CloudIF-Artifact-Expires": "9999999999",
	}
	rec := h.request(http.MethodPost, "/project/proposal/artifact/stage", "0123456789", headers)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestArtifactStageOverHTTP(t *testing.T) {
	h := newHarness(t, func(cfg *config.Config) { cfg.ArtifactMaxBytes = 1024 })
	if _, err := h.store.Save("projeto-a", state.Doc{"name": "A"}); err != nil {
		t.Fatal(err)
	}
	payload := []byte("conteudo")
	sum := sha256.Sum256(payload)
	headers := map[string]string{
		"X-CloudIF-Token":            "test-token",
		"X-CloudIF-Artifact-Id":      "art_" + strings.Repeat("a", 24),
		"X-CloudIF-Project-Slug":     "projeto-a",
		"X-CloudIF-Artifact-Sha256":  hex.EncodeToString(sum[:]),
		"X-CloudIF-Artifact-Size":    strconv.Itoa(len(payload)),
		"X-CloudIF-Artifact-Expires": strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10),
	}
	rec := h.request(http.MethodPost, "/project/proposal/artifact/stage", string(payload), headers)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = h.request(http.MethodPost, "/proposal/artifact/stage", string(payload), headers)
	if rec.Code != http.StatusOK || decode(t, rec)["idempotent"] != true {
		t.Fatalf("alias status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestChangeSetInvalidPayload(t *testing.T) {
	h := newHarness(t, nil)
	rec := h.request(http.MethodPost, "/project/proposal/change-set/create", `{"project_slug":"projeto-a"}`,
		map[string]string{"X-CloudIF-Token": "test-token", "Content-Type": "application/json"})
	if rec.Code != http.StatusBadRequest || decode(t, rec)["error"] != "invalid_request_fields" {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestProjectRollbackOverHTTP(t *testing.T) {
	h := newHarness(t, nil)
	if _, err := h.store.Save("projeto-a", state.Doc{"name": "A"}); err != nil {
		t.Fatal(err)
	}
	rec := h.request(http.MethodPost, "/project/rollback",
		`{"project_slug":"projeto-a","skip_komodo":true}`,
		map[string]string{"X-CloudIF-Token": "test-token", "Content-Type": "application/json"})
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if decode(t, rec)["mode"] != "dry-run" {
		t.Fatalf("body = %s", rec.Body.String())
	}
	rec = h.request(http.MethodPost, "/project/rollback",
		`{"project_slug":"projeto-b","execute":true}`,
		map[string]string{"X-CloudIF-Token": "test-token", "Content-Type": "application/json"})
	if rec.Code != http.StatusBadRequest || decode(t, rec)["error"] != "confirmacao_invalida" {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestProjectArchiveOverHTTP(t *testing.T) {
	h := newHarness(t, nil)
	if _, err := h.store.Save("projeto-a", state.Doc{"name": "A"}); err != nil {
		t.Fatal(err)
	}
	rec := h.request(http.MethodGet, "/project/archive?slug=projeto-a", "", nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d", rec.Code)
	}
	rec = h.request(http.MethodGet, "/project/archive?slug=projeto-a&ref=../main", "", authHeader())
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	// The harness has no FORGEJO_URL/TOKEN, so a valid request is refused
	// before any network call.
	rec = h.request(http.MethodGet, "/project/archive?slug=projeto-a", "", authHeader())
	if rec.Code != http.StatusServiceUnavailable || decode(t, rec)["error"] != "forgejo_not_configured" {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestMetricsRecordsRequests(t *testing.T) {
	h := newHarness(t, nil)
	metrics := obs.NewMetrics("test")
	server := New(h.cfg, agent.New(agent.Deps{
		Config: h.cfg, Store: h.store,
		Repos: forgejo.New(forgejo.Config{}), Releases: forgejo.New(forgejo.Config{}),
		Pulls: forgejo.New(forgejo.Config{}), Files: forgejo.New(forgejo.Config{}),
		Collaborators: forgejo.New(forgejo.Config{}),
		Komodo:        komodo.New(komodo.Config{}), KomodoAgent: komodo.New(komodo.Config{}),
		Directory: identity.Disabled{}, Metrics: metrics,
		Log: slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError})),
	}), slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError})), metrics)
	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	req.RemoteAddr = "127.0.0.1:1234"
	server.Handler().ServeHTTP(httptest.NewRecorder(), req)
	text := metrics.Render()
	if !strings.Contains(text, `route="GET /health",code="200"`) {
		t.Fatalf("metrics did not record the request:\n%s", text)
	}
}
