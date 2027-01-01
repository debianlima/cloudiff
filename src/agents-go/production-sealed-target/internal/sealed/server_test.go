package sealed

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// Independent literals: these are the wire contract, not the implementation.
const (
	wantHealthBody    = `{"ok":true,"service":"production-sealed-target","project_slug":"atalhos-cloudif-iff1860746","sealed":true,"activation_allowed":false,"secrets_exposed":false}`
	wantSealedBody    = `{"ok":false,"error":"production_target_sealed","project_slug":"atalhos-cloudif-iff1860746","sealed":true,"activation_allowed":false,"retry_after_seconds":0,"secrets_exposed":false}`
	wantEffectsBody   = `{"ok":false,"error":"effects_not_supported","sealed":true,"activation_allowed":false,"secrets_exposed":false}`
	wantNoMethodBody  = `{"ok":false,"error":"unsupported_method","secrets_exposed":false}`
	wantNoAuthBody    = `{"ok":false,"error":"unauthorized","secrets_exposed":false}`
	wantFallbackReady = `{"ok":true,"service":"production-sealed-target","ready":true,"state_source":"fallback","secrets_exposed":false}`
)

type testEnv struct {
	srv *Server
	ts  *httptest.Server
}

func newTestServer(t *testing.T, mutate func(*Config)) *testEnv {
	t.Helper()
	cfg := Config{
		Addr:              "127.0.0.1:0",
		StatePath:         filepath.Join(t.TempDir(), "state.json"),
		ShutdownTimeout:   2 * time.Second,
		ReadHeaderTimeout: time.Second,
	}
	if mutate != nil {
		mutate(&cfg)
	}
	srv, err := New(cfg, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	srv.store.now = func() time.Time { return time.Unix(1765660000, 0) }
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return &testEnv{srv: srv, ts: ts}
}

func (e *testEnv) writeState(t *testing.T, content string) {
	t.Helper()
	if err := os.WriteFile(e.srv.store.Path(), []byte(content), 0o600); err != nil {
		t.Fatalf("write state: %v", err)
	}
}

func (e *testEnv) do(t *testing.T, method, target string, header http.Header) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(method, e.ts.URL+target, nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	for k, values := range header {
		for _, v := range values {
			req.Header.Add(k, v)
		}
	}
	resp, err := e.ts.Client().Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, target, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return resp, string(body)
}

func TestLegacyWireContract(t *testing.T) {
	env := newTestServer(t, nil)

	cases := []struct {
		name   string
		method string
		target string
		status int
		body   string
	}{
		{"health", http.MethodGet, "/health", http.StatusOK, wantHealthBody},
		{"status falls back", http.MethodGet, "/v1/status", http.StatusOK, `{"ok":true,"state":` + wantFallbackDoc + `,"secrets_exposed":false}`},
		{"root is sealed", http.MethodGet, "/", http.StatusServiceUnavailable, wantSealedBody},
		{"unknown path is sealed", http.MethodGet, "/v1/deploy", http.StatusServiceUnavailable, wantSealedBody},
		{"trailing slash is not health", http.MethodGet, "/health/", http.StatusServiceUnavailable, wantSealedBody},
		{"query is part of the raw target", http.MethodGet, "/health?probe=1", http.StatusServiceUnavailable, wantSealedBody},
		{"status with query", http.MethodGet, "/v1/status?compact=1", http.StatusServiceUnavailable, wantSealedBody},
		{"double slash is one slash", http.MethodGet, "//health", http.StatusOK, wantHealthBody},
		{"triple slash is one slash", http.MethodGet, "///health", http.StatusOK, wantHealthBody},
		{"double slash keeps the query", http.MethodGet, "//health?probe=1", http.StatusServiceUnavailable, wantSealedBody},
		{"double slash status", http.MethodGet, "//v1/status", http.StatusOK, `{"ok":true,"state":` + wantFallbackDoc + `,"secrets_exposed":false}`},
		{"double slash root is sealed", http.MethodGet, "//", http.StatusServiceUnavailable, wantSealedBody},
		{"post to status", http.MethodPost, "/v1/status", http.StatusMethodNotAllowed, wantEffectsBody},
		{"post to health", http.MethodPost, "/health", http.StatusMethodNotAllowed, wantEffectsBody},
		{"post ignores the normalized path", http.MethodPost, "//health", http.StatusMethodNotAllowed, wantEffectsBody},
		{"put", http.MethodPut, "/health", http.StatusNotImplemented, wantNoMethodBody},
		{"delete", http.MethodDelete, "/v1/status", http.StatusNotImplemented, wantNoMethodBody},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp, body := env.do(t, tc.method, tc.target, nil)
			if resp.StatusCode != tc.status {
				t.Fatalf("status = %d, want %d", resp.StatusCode, tc.status)
			}
			if body != tc.body {
				t.Fatalf("body mismatch\n got: %s\nwant: %s", body, tc.body)
			}
			if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
				t.Fatalf("Content-Type = %q", ct)
			}
			if cc := resp.Header.Get("Cache-Control"); cc != "no-store" {
				t.Fatalf("Cache-Control = %q", cc)
			}
			if opts := resp.Header.Get("X-Content-Type-Options"); opts != "nosniff" {
				t.Fatalf("X-Content-Type-Options = %q", opts)
			}
			if resp.ContentLength != int64(len(body)) {
				t.Fatalf("Content-Length = %d, body = %d bytes", resp.ContentLength, len(body))
			}
		})
	}
}

func TestStatusEchoesStateFileVerbatim(t *testing.T) {
	env := newTestServer(t, nil)
	env.writeState(t, `{
  "project_slug": "atalhos-cloudif-iff1860746",
  "sealed": true,
  "note": "a < b & c",
  "published_ports": []
}`)

	resp, body := env.do(t, http.MethodGet, "/v1/status", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	want := `{"ok":true,"state":{"project_slug":"atalhos-cloudif-iff1860746","sealed":true,"note":"a < b & c","published_ports":[]},"secrets_exposed":false}`
	if body != want {
		t.Fatalf("body mismatch\n got: %s\nwant: %s", body, want)
	}
	if strings.Contains(body, `\u003c`) {
		t.Fatal("state document was HTML-escaped; the legacy target did not escape it")
	}
}

func TestStatusReadsFilePerRequest(t *testing.T) {
	env := newTestServer(t, nil)

	env.writeState(t, `{"generation":1}`)
	if _, body := env.do(t, http.MethodGet, "/v1/status", nil); body != `{"ok":true,"state":{"generation":1},"secrets_exposed":false}` {
		t.Fatalf("first read: %s", body)
	}

	env.writeState(t, `{"generation":2}`)
	if _, body := env.do(t, http.MethodGet, "/v1/status", nil); body != `{"ok":true,"state":{"generation":2},"secrets_exposed":false}` {
		t.Fatalf("second read: %s", body)
	}
}

func TestProblemStateFileStillAnswersLegacyStatus(t *testing.T) {
	env := newTestServer(t, nil)
	env.writeState(t, `{"sealed":`)

	resp, body := env.do(t, http.MethodGet, "/v1/status", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (legacy swallowed parse errors)", resp.StatusCode)
	}
	want := `{"ok":true,"state":` + wantFallbackDoc + `,"secrets_exposed":false}`
	if body != want {
		t.Fatalf("body mismatch\n got: %s\nwant: %s", body, want)
	}
}

func TestOperationsEndpoints(t *testing.T) {
	env := newTestServer(t, nil)

	t.Run("healthz", func(t *testing.T) {
		resp, body := env.do(t, http.MethodGet, "/healthz", nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d", resp.StatusCode)
		}
		want := fmt.Sprintf(`{"ok":true,"service":"production-sealed-target","live":true,"version":%q,"secrets_exposed":false}`, Version)
		if body != want {
			t.Fatalf("body mismatch\n got: %s\nwant: %s", body, want)
		}
	})

	t.Run("readyz missing state is ready", func(t *testing.T) {
		resp, body := env.do(t, http.MethodGet, "/readyz", nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d", resp.StatusCode)
		}
		if body != wantFallbackReady {
			t.Fatalf("body mismatch\n got: %s\nwant: %s", body, wantFallbackReady)
		}
	})

	t.Run("readyz valid state", func(t *testing.T) {
		env.writeState(t, `{"sealed":true}`)
		resp, body := env.do(t, http.MethodGet, "/readyz", nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d", resp.StatusCode)
		}
		want := `{"ok":true,"service":"production-sealed-target","ready":true,"state_source":"file","secrets_exposed":false}`
		if body != want {
			t.Fatalf("body mismatch\n got: %s\nwant: %s", body, want)
		}
	})

	t.Run("readyz corrupt state is degraded", func(t *testing.T) {
		env.writeState(t, `not json`)
		resp, body := env.do(t, http.MethodGet, "/readyz", nil)
		if resp.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503", resp.StatusCode)
		}
		want := `{"ok":false,"service":"production-sealed-target","ready":false,"state_source":"fallback","error":"state_unreadable","secrets_exposed":false}`
		if body != want {
			t.Fatalf("body mismatch\n got: %s\nwant: %s", body, want)
		}
	})
}

func TestMetricsExposeBoundedLabels(t *testing.T) {
	env := newTestServer(t, nil)

	env.do(t, http.MethodGet, "/health", nil)
	env.do(t, http.MethodGet, "/v1/status", nil)
	env.do(t, http.MethodGet, "/definitely-not-a-route/with/a/path", nil)

	resp, body := env.do(t, http.MethodGet, "/metrics", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/plain; version=0.0.4") {
		t.Fatalf("Content-Type = %q", ct)
	}

	for _, want := range []string{
		`cloudiff_sealed_target_requests_total{route="health",code="200"} 1`,
		`cloudiff_sealed_target_requests_total{route="status",code="200"} 1`,
		`cloudiff_sealed_target_requests_total{route="other",code="503"} 1`,
		`cloudiff_sealed_target_state_reads_total{source="fallback"} 1`,
		`cloudiff_sealed_target_request_duration_seconds_count 3`,
		`cloudiff_sealed_target_request_duration_seconds_bucket{le="+Inf"} 3`,
		`cloudiff_sealed_target_uptime_seconds`,
		`cloudiff_sealed_target_info{version="`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("metrics missing %q\n%s", want, body)
		}
	}
	if strings.Contains(body, "definitely-not-a-route") {
		t.Fatal("metrics leaked the raw request path (unbounded cardinality)")
	}
}

func TestOptionalBearerToken(t *testing.T) {
	const token = "a-very-long-test-token-0001"
	env := newTestServer(t, func(cfg *Config) { cfg.Token = token })

	if _, body := env.do(t, http.MethodGet, "/health", nil); body != wantHealthBody {
		t.Fatalf("/health changed with auth enabled: %s", body)
	}

	resp, body := env.do(t, http.MethodGet, "/v1/status", nil)
	if resp.StatusCode != http.StatusUnauthorized || body != wantNoAuthBody {
		t.Fatalf("missing token: status=%d body=%s", resp.StatusCode, body)
	}

	_, body = env.do(t, http.MethodGet, "/v1/status", http.Header{"Authorization": {"Bearer wrong-token-000000000"}})
	if body != wantNoAuthBody {
		t.Fatalf("wrong token accepted: %s", body)
	}

	resp, body = env.do(t, http.MethodGet, "/v1/status", http.Header{"Authorization": {"Bearer " + token}})
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(body, `{"ok":true,"state":`) {
		t.Fatalf("valid token rejected: status=%d body=%s", resp.StatusCode, body)
	}

	for _, target := range []string{"/health", "/healthz", "/readyz", "/metrics", "/v1/status"} {
		_, body := env.do(t, http.MethodGet, target, http.Header{"Authorization": {"Bearer " + token}})
		if strings.Contains(body, token) {
			t.Fatalf("%s leaked the token", target)
		}
	}
}

func TestConcurrentStatusReads(t *testing.T) {
	env := newTestServer(t, nil)
	env.writeState(t, `{"sealed":true}`)
	want := `{"ok":true,"state":{"sealed":true},"secrets_exposed":false}`

	client := env.ts.Client()
	var wg sync.WaitGroup
	errs := make(chan error, 64)
	for range 32 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 20 {
				resp, err := client.Get(env.ts.URL + "/v1/status")
				if err != nil {
					errs <- err
					return
				}
				body, err := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				if err != nil {
					errs <- err
					return
				}
				if resp.StatusCode != http.StatusOK {
					errs <- fmt.Errorf("status %d", resp.StatusCode)
					return
				}
				if string(body) != want {
					errs <- fmt.Errorf("body %s", body)
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent read failed: %v", err)
	}
}

func TestServeDrainsAndStops(t *testing.T) {
	cfg := Config{
		Addr:              "127.0.0.1:0",
		StatePath:         filepath.Join(t.TempDir(), "state.json"),
		ShutdownTimeout:   2 * time.Second,
		ReadHeaderTimeout: time.Second,
	}
	srv, err := New(cfg, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(ctx, ln) }()

	client := &http.Client{Timeout: time.Second}
	base := "http://" + ln.Addr().String()
	deadline := time.Now().Add(3 * time.Second)
	for {
		resp, err := client.Get(base + "/health")
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("health status = %d", resp.StatusCode)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("server never became ready: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}

	cancel()
	select {
	case err := <-serveErr:
		if err != nil {
			t.Fatalf("Serve returned %v, want nil on graceful shutdown", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("graceful shutdown did not finish")
	}

	if resp, err := client.Get(base + "/health"); err == nil {
		_ = resp.Body.Close()
		t.Fatal("listener still accepts connections after shutdown")
	}
}

func TestConfigDefaultsMatchLegacy(t *testing.T) {
	cfg, err := ConfigFromEnv(func(string) string { return "" })
	if err != nil {
		t.Fatalf("ConfigFromEnv: %v", err)
	}
	if cfg.Addr != "10.62.91.2:18218" {
		t.Fatalf("Addr = %q", cfg.Addr)
	}
	if cfg.StatePath != "/var/lib/cloudif/production-sealed-target/state.json" {
		t.Fatalf("StatePath = %q", cfg.StatePath)
	}
	if cfg.Token != "" {
		t.Fatalf("Token = %q, want empty (legacy has no auth)", cfg.Token)
	}
	if cfg.ShutdownTimeout != 30*time.Second {
		t.Fatalf("ShutdownTimeout = %s", cfg.ShutdownTimeout)
	}
}

func TestConfigOverrides(t *testing.T) {
	env := map[string]string{
		"CLOUDIFF_SEALED_ADDR":                "127.0.0.1:18218",
		"CLOUDIFF_SEALED_STATE_FILE":          "/tmp/state.json",
		"CLOUDIFF_SEALED_TOKEN":               "0123456789abcdef",
		"CLOUDIFF_SEALED_SHUTDOWN_TIMEOUT":    "5s",
		"CLOUDIFF_SEALED_READ_HEADER_TIMEOUT": "2s",
	}
	cfg, err := ConfigFromEnv(func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("ConfigFromEnv: %v", err)
	}
	if cfg.Addr != "127.0.0.1:18218" || cfg.StatePath != "/tmp/state.json" {
		t.Fatalf("unexpected config: %+v", cfg)
	}
	if cfg.ShutdownTimeout != 5*time.Second || cfg.ReadHeaderTimeout != 2*time.Second {
		t.Fatalf("durations not parsed: %+v", cfg)
	}
}

func TestConfigRejectsInvalidValues(t *testing.T) {
	cases := map[string]map[string]string{
		"short token":  {"CLOUDIFF_SEALED_TOKEN": "abc"},
		"bad duration": {"CLOUDIFF_SEALED_SHUTDOWN_TIMEOUT": "30"},
		"bad address":  {"CLOUDIFF_SEALED_ADDR": "10.62.91.2"},
	}
	for name, env := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := ConfigFromEnv(func(k string) string { return env[k] }); err == nil {
				t.Fatal("expected an error")
			}
		})
	}
}

func TestNewRejectsNilLoggerAndBadConfig(t *testing.T) {
	cfg := Config{Addr: "127.0.0.1:0", StatePath: "state.json", ShutdownTimeout: time.Second, ReadHeaderTimeout: time.Second}
	srv, err := New(cfg, nil)
	if err != nil {
		t.Fatalf("New with nil logger: %v", err)
	}
	if srv.log == nil {
		t.Fatal("nil logger was not replaced")
	}
	if _, err := New(Config{}, nil); err == nil {
		t.Fatal("empty config accepted")
	}
}

// rawExchange sends a literal request target over a raw connection.
// http.Client rewrites or rejects some targets ("//health" is mangled by the
// client's own URL handling), and the CPython normalization is exactly what is
// under test, so the bytes on the wire must be ours.
func rawExchange(t *testing.T, addr, method, target string) (int, string, http.Header) {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("dial %s: %v", addr, err)
	}
	defer func() { _ = conn.Close() }()

	if _, err := fmt.Fprintf(conn, "%s %s HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n\r\n", method, target, addr); err != nil {
		t.Fatalf("write %s %s: %v", method, target, err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: method})
	if err != nil {
		t.Fatalf("read response for %s %s: %v", method, target, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body of %s %s: %v", method, target, err)
	}
	return resp.StatusCode, string(body), resp.Header
}

// TestDoubleSlashTargetsMatchLegacy is the regression test for RC-1.
//
// The production Python service compares self.path against "/health" and
// "/v1/status", but BaseHTTPRequestHandler.parse_request rewrites a target that
// starts with "//" to a single leading slash before do_GET runs:
//
//	if self.path.startswith('//'):
//	    self.path = '/' + self.path.lstrip('/')
//
// So "GET //health" answered 200 in production while this router — which
// compared the raw target — answered 503 production_target_sealed. A path-
// rewriting proxy or a malformed monitor would have read the cutover as
// "sealed" exactly when it was meant to prove liveness.
func TestDoubleSlashTargetsMatchLegacy(t *testing.T) {
	env := newTestServer(t, nil)
	env.writeState(t, `{"sealed":true}`)
	addr := env.ts.Listener.Addr().String()
	statusBody := `{"ok":true,"state":{"sealed":true},"secrets_exposed":false}`

	cases := []struct {
		target string
		status int
		body   string
	}{
		{"//health", http.StatusOK, wantHealthBody},
		{"///health", http.StatusOK, wantHealthBody},
		{"////health", http.StatusOK, wantHealthBody},
		{"//v1/status", http.StatusOK, statusBody},
		{"///v1/status", http.StatusOK, statusBody},
		// The normalization happens before the '?' split, so a query string on
		// a double-slashed target still fails the exact legacy comparison.
		{"//health?probe=1", http.StatusServiceUnavailable, wantSealedBody},
		{"//v1/status?x=1", http.StatusServiceUnavailable, wantSealedBody},
		{"//nope", http.StatusServiceUnavailable, wantSealedBody},
		{"//", http.StatusServiceUnavailable, wantSealedBody},
		{"//health/", http.StatusServiceUnavailable, wantSealedBody},
		{"/health//", http.StatusServiceUnavailable, wantSealedBody},
		{"///health/", http.StatusServiceUnavailable, wantSealedBody},
	}

	for _, tc := range cases {
		status, body, hdr := rawExchange(t, addr, http.MethodGet, tc.target)
		if status != tc.status || body != tc.body {
			t.Fatalf("GET %s = %d %q, want %d %q", tc.target, status, body, tc.status, tc.body)
		}
		if ct := hdr.Get("Content-Type"); ct != "application/json" {
			t.Fatalf("GET %s Content-Type = %q", tc.target, ct)
		}
		if cl := hdr.Get("Content-Length"); cl != fmt.Sprint(len(tc.body)) {
			t.Fatalf("GET %s Content-Length = %q, body = %d bytes", tc.target, cl, len(tc.body))
		}
	}

	// POST ignores the path in the legacy service, normalization or not.
	if status, body, _ := rawExchange(t, addr, http.MethodPost, "//health"); status != http.StatusMethodNotAllowed || body != wantEffectsBody {
		t.Fatalf("POST //health = %d %q", status, body)
	}
}

// TestAdditiveRoutesTolerateQuery pins the one deliberate deviation of the
// additive routes: they are matched on the path, so a Prometheus scrape with
// `params:` (or any probe that appends a cache-buster) still reaches them.
// Before this rule "/metrics?x=1" fell through to the sealed 503 and a scrape
// would have failed silently. The frozen routes keep the legacy exact-target
// comparison, query string included.
func TestAdditiveRoutesTolerateQuery(t *testing.T) {
	env := newTestServer(t, nil)
	env.writeState(t, `{"sealed":true}`)

	live := fmt.Sprintf(`{"ok":true,"service":"production-sealed-target","live":true,"version":%q,"secrets_exposed":false}`, Version)
	ready := `{"ok":true,"service":"production-sealed-target","ready":true,"state_source":"file","secrets_exposed":false}`

	ok := []struct {
		target string
		body   string
	}{
		{"/healthz?x=1", live},
		{"/healthz?verbose=true&probe=1", live},
		{"/readyz?x=1", ready},
		{"/metrics?format=prometheus", ""},
	}
	for _, tc := range ok {
		resp, body := env.do(t, http.MethodGet, tc.target, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s = %d, want 200", tc.target, resp.StatusCode)
		}
		if tc.body != "" && body != tc.body {
			t.Fatalf("GET %s body = %q, want %q", tc.target, body, tc.body)
		}
	}

	sealed := []string{
		"/health?x=1", "/v1/status?x=1",
		"/healthz/", "/metrics/x", "/readyz/",
		"/healthz%2F", "/metrics%3Fx=1",
	}
	for _, target := range sealed {
		resp, body := env.do(t, http.MethodGet, target, nil)
		if resp.StatusCode != http.StatusServiceUnavailable || body != wantSealedBody {
			t.Fatalf("GET %s = %d %q, want 503 %q", target, resp.StatusCode, body, wantSealedBody)
		}
	}
}

func TestAdditiveRouteLabelsCoverQueryTargets(t *testing.T) {
	env := newTestServer(t, nil)

	env.do(t, http.MethodGet, "/metrics?x=1", nil)
	env.do(t, http.MethodGet, "/healthz?x=1", nil)

	_, body := env.do(t, http.MethodGet, "/metrics", nil)
	for _, want := range []string{`route="metrics",code="200"`, `route="healthz",code="200"`} {
		if !strings.Contains(body, want) {
			t.Fatalf("metrics missing %q; a query target was labelled \"other\"\n%s", want, body)
		}
	}
	if strings.Contains(body, `route="other"`) {
		t.Fatalf("a query target on an additive route landed in route=\"other\"\n%s", body)
	}
}
