package api

import (
	"context"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"cloudiff.local/agents/access-telemetry-go/internal/config"
	"cloudiff.local/agents/access-telemetry-go/internal/store"
)

func doReq(s *Server, method, target, remote, auth string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, nil)
	req.RemoteAddr = remote
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	rr := httptest.NewRecorder()
	s.ServeHTTP(rr, req)
	return rr
}

func TestAPIHealthAndAuth(t *testing.T) {
	s := newLoadedServer(t, "127.0.0.1,10.62.91.25")

	rr := doReq(s, "GET", "/health", "127.0.0.1:5555", "")
	if rr.Code != 200 {
		t.Fatalf("health code=%d body=%s", rr.Code, rr.Body.String())
	}
	wantHealth := `{"ok":true,"service":"cloudif-access-telemetry","last_run":"2026-12-21T02:15:00Z","last_parsed":761}`
	if rr.Body.String() != wantHealth {
		t.Errorf("health body=%s want %s", rr.Body.String(), wantHealth)
	}
	if ct := rr.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type=%q", ct)
	}
	if rr.Header().Get("Cache-Control") != "no-store" || rr.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("headers=%v", rr.Header())
	}
	if rr.Header().Get("Content-Length") != "100" {
		t.Errorf("Content-Length=%q", rr.Header().Get("Content-Length"))
	}

	// health works without auth, and with a bogus Authorization header.
	if rr := doReq(s, "GET", "/health", "127.0.0.1:1", "Bearer nope"); rr.Code != 200 {
		t.Errorf("health with bad auth code=%d", rr.Code)
	}
	// query string on health is ignored.
	if rr := doReq(s, "GET", "/health?x=1", "127.0.0.1:1", ""); rr.Code != 200 {
		t.Errorf("health?x=1 code=%d", rr.Code)
	}

	// unauthorized summary, no auth and wrong token.
	rr = doReq(s, "GET", "/v1/summary", "127.0.0.1:1", "")
	if rr.Code != 401 || rr.Body.String() != `{"ok":false,"error":"unauthorized"}` {
		t.Errorf("summary no auth: %d %s", rr.Code, rr.Body.String())
	}
	rr = doReq(s, "GET", "/v1/summary", "127.0.0.1:1", "Bearer wrong")
	if rr.Code != 401 {
		t.Errorf("summary wrong auth: %d", rr.Code)
	}
	// unknown path is 401 before auth, 404 after auth.
	if rr := doReq(s, "GET", "/nope", "127.0.0.1:1", ""); rr.Code != 401 {
		t.Errorf("unknown no auth: %d", rr.Code)
	}
	if rr := doReq(s, "GET", "/nope", "127.0.0.1:1", "Bearer secret-token"); rr.Code != 404 || rr.Body.String() != `{"ok":false,"error":"not_found"}` {
		t.Errorf("unknown auth: %d %s", rr.Code, rr.Body.String())
	}
	// /health/ is not /health -> auth path.
	if rr := doReq(s, "GET", "/health/", "127.0.0.1:1", ""); rr.Code != 401 {
		t.Errorf("/health/: %d", rr.Code)
	}
}

func TestAPISourceAllowlist(t *testing.T) {
	s := newLoadedServer(t, "10.62.91.25")
	rr := doReq(s, "GET", "/health", "10.9.9.9:1234", "")
	if rr.Code != 403 || rr.Body.String() != `{"ok":false,"error":"source_denied"}` {
		t.Errorf("denied health: %d %s", rr.Code, rr.Body.String())
	}
	rr = doReq(s, "GET", "/v1/summary?days=1", "10.9.9.9:1234", "Bearer secret-token")
	if rr.Code != 403 || rr.Body.String() != `{"ok":false,"error":"source_denied"}` {
		t.Errorf("denied summary: %d %s", rr.Code, rr.Body.String())
	}
	// Exact string match: prefix/suffix not allowed.
	if rr := doReq(s, "GET", "/health", "10.62.91.250:1", ""); rr.Code != 403 {
		t.Errorf("prefix match should be denied: %d", rr.Code)
	}
	// Allowed host with auth works.
	if rr := doReq(s, "GET", "/v1/summary?days=1", "10.62.91.25:1", "Bearer secret-token"); rr.Code != 200 {
		t.Errorf("allowed summary: %d %s", rr.Code, rr.Body.String())
	}
}

func TestAPISummaryHostsRoutesBodies(t *testing.T) {
	s := newLoadedServer(t, "127.0.0.1")
	auth := "Bearer secret-token"

	rr := doReq(s, "GET", "/v1/summary", "127.0.0.1:1", auth)
	want := `{"ok":true,"days":7,"summary":{"requests":12,"unique_visitors":2,"bytes":350,"hosts":2,"public_requests":2,"internal_requests":10}}`
	if rr.Code != 200 || rr.Body.String() != want {
		t.Errorf("summary default:\n got %d %s\nwant %s", rr.Code, rr.Body.String(), want)
	}

	daysCases := []struct {
		target string
		want   string
	}{
		{"/v1/summary?days=0", `{"ok":true,"days":1,"summary":{"requests":12,"unique_visitors":2,"bytes":350,"hosts":2,"public_requests":2,"internal_requests":10}}`},
		{"/v1/summary?days=-5", `{"ok":true,"days":1,"summary":{"requests":12,"unique_visitors":2,"bytes":350,"hosts":2,"public_requests":2,"internal_requests":10}}`},
		{"/v1/summary?days=", `{"ok":true,"days":7,"summary":{"requests":12,"unique_visitors":2,"bytes":350,"hosts":2,"public_requests":2,"internal_requests":10}}`},
		{"/v1/summary?days=2&days=9", `{"ok":true,"days":2,"summary":{"requests":12,"unique_visitors":2,"bytes":350,"hosts":2,"public_requests":2,"internal_requests":10}}`},
		{"/v1/summary?days=100", `{"ok":true,"days":90,"summary":{"requests":23,"unique_visitors":3,"bytes":360,"hosts":3,"public_requests":2,"internal_requests":21}}`},
		{"/v1/summary?days=%37", `{"ok":true,"days":7,"summary":{"requests":12,"unique_visitors":2,"bytes":350,"hosts":2,"public_requests":2,"internal_requests":10}}`},
	}
	for _, tc := range daysCases {
		rr := doReq(s, "GET", tc.target, "127.0.0.1:1", auth)
		if rr.Code != 200 || rr.Body.String() != tc.want {
			t.Errorf("%s:\n got %d %s\nwant %s", tc.target, rr.Code, rr.Body.String(), tc.want)
		}
	}

	rr = doReq(s, "GET", "/v1/summary?days=abc", "127.0.0.1:1", auth)
	if rr.Code != 400 || rr.Body.String() != `{"ok":false,"error":"invalid_days"}` {
		t.Errorf("invalid days: %d %s", rr.Code, rr.Body.String())
	}

	wantHosts := `{"ok":true,"days":7,"hosts":[` +
		`{"host":"b.example","requests":7,"unique_visitors":1,"bytes":200,"errors":0,"public_requests":0,"internal_requests":7,"public_errors":0,"internal_errors":0,"public_unique_visitors":0,"internal_unique_visitors":1,"last_seen":"2026-12-21T03:00:00Z"},` +
		`{"host":"a.example","requests":5,"unique_visitors":2,"bytes":150,"errors":2,"public_requests":2,"internal_requests":3,"public_errors":2,"internal_errors":0,"public_unique_visitors":1,"internal_unique_visitors":1,"last_seen":"2026-12-21T02:00:00Z"}` +
		`]}`
	rr = doReq(s, "GET", "/v1/hosts?days=7", "127.0.0.1:1", auth)
	if rr.Code != 200 || rr.Body.String() != wantHosts {
		t.Errorf("hosts:\n got %s\nwant %s", rr.Body.String(), wantHosts)
	}

	routeB := `{"host":"b.example","route":"/cloudiff/portal","requests":7,"unique_visitors":1,"bytes":200,"public_requests":0,"internal_requests":7,"public_errors":0,"internal_errors":0,"public_unique_visitors":0,"last_seen":"2026-12-21T03:00:00Z"}`
	routeA := `{"host":"a.example","route":"/api","requests":5,"unique_visitors":2,"bytes":150,"public_requests":2,"internal_requests":3,"public_errors":2,"internal_errors":0,"public_unique_visitors":1,"last_seen":"2026-12-21T02:00:00Z"}`
	wantRoutes := `{"ok":true,"days":7,"routes":[` + routeB + `,` + routeA + `]}`
	rr = doReq(s, "GET", "/v1/routes?days=7", "127.0.0.1:1", auth)
	if rr.Code != 200 || rr.Body.String() != wantRoutes {
		t.Errorf("routes:\n got %s\nwant %s", rr.Body.String(), wantRoutes)
	}
	rr = doReq(s, "GET", "/v1/routes?days=7&host=a.example", "127.0.0.1:1", auth)
	if want := `{"ok":true,"days":7,"routes":[` + routeA + `]}`; rr.Body.String() != want {
		t.Errorf("routes host filter:\n got %s\nwant %s", rr.Body.String(), want)
	}
	rr = doReq(s, "GET", "/v1/routes?days=7&host=&host=a.example", "127.0.0.1:1", auth)
	if want := `{"ok":true,"days":7,"routes":[` + routeA + `]}`; rr.Body.String() != want {
		t.Errorf("routes blank then value:\n got %s\nwant %s", rr.Body.String(), want)
	}
	rr = doReq(s, "GET", "/v1/routes?days=1&host=missing", "127.0.0.1:1", auth)
	if rr.Body.String() != `{"ok":true,"days":1,"routes":[]}` {
		t.Errorf("routes missing host: %s", rr.Body.String())
	}
}

func TestAPIMethodNotAllowedAndDBUnavailable(t *testing.T) {
	s := newLoadedServer(t, "127.0.0.1")
	rr := doReq(s, "POST", "/health", "127.0.0.1:1", "")
	if rr.Code != 501 {
		t.Fatalf("POST code=%d", rr.Code)
	}
	if ct := rr.Header().Get("Content-Type"); ct != "text/html;charset=utf-8" {
		t.Errorf("501 content-type=%q", ct)
	}
	if len(rr.Body.Bytes()) != 357 {
		t.Errorf("501 body len=%d want 357: %q", len(rr.Body.Bytes()), rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), "<p>Message: Unsupported method ('POST').</p>") {
		t.Errorf("501 body=%q", rr.Body.String())
	}
	rr = doReq(s, "HEAD", "/health", "127.0.0.1:1", "")
	if rr.Code != 501 || rr.Body.Len() != 0 {
		t.Errorf("HEAD code=%d len=%d", rr.Code, rr.Body.Len())
	}

	// Missing database: health and query endpoints return 503 JSON instead of
	// dropping the connection (documented deviation).
	cfg := config.API{DB: filepath.Join(t.TempDir(), "missing.db"), Token: "t", Allowed: []string{"127.0.0.1"}}
	// Need allowed map populated; construct via loader with env.
	t.Setenv("CLOUDIF_ACCESS_TOKEN", "t")
	t.Setenv("CLOUDIF_ACCESS_DB", cfg.DB)
	t.Setenv("CLOUDIF_ACCESS_ALLOWED", "127.0.0.1")
	loaded, err := config.LoadAPI()
	if err != nil {
		t.Fatal(err)
	}
	s2 := New(loaded)
	rr = doReq(s2, "GET", "/health", "127.0.0.1:1", "")
	if rr.Code != 503 || rr.Body.String() != `{"ok":false,"error":"db_unavailable"}` {
		t.Errorf("missing db health: %d %s", rr.Code, rr.Body.String())
	}
	rr = doReq(s2, "GET", "/v1/summary?days=1", "127.0.0.1:1", "Bearer t")
	if rr.Code != 503 || rr.Body.String() != `{"ok":false,"error":"db_unavailable"}` {
		t.Errorf("missing db summary: %d %s", rr.Code, rr.Body.String())
	}
}

func newLoadedServer(t *testing.T, allowed string) *Server {
	t.Helper()
	// Create DB and seed it using the same fixture as newTestServer, then
	// load the API config through config.LoadAPI so the allowlist map is built.
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "access.db")
	db, err := store.OpenRW(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.InitSchema(ctx, db); err != nil {
		t.Fatal(err)
	}
	today := time.Now().UTC().Format("2006-01-02")
	mid := time.Now().UTC().AddDate(0, 0, -40).Format("2006-01-02")
	old := time.Now().UTC().AddDate(0, 0, -100).Format("2006-01-02")
	rows := []struct {
		day, host, route, sc, src, cc, vis string
		req, bytes                         int64
		last                               string
	}{
		{today, "a.example", "/api", "2xx", "internal", "api", "v1", 3, 100, "2026-12-21T01:00:00Z"},
		{today, "a.example", "/api", "4xx", "public", "bot", "v2", 2, 50, "2026-12-21T02:00:00Z"},
		{today, "b.example", "/cloudiff/portal", "2xx", "internal", "browser", "v1", 7, 200, "2026-12-21T03:00:00Z"},
		{mid, "c.example", "/x", "2xx", "internal", "browser", "v9", 11, 10, "2026-11-11T00:00:00Z"},
		{old, "old.example", "/old", "5xx", "public", "browser", "v8", 13, 1, "2026-09-01T00:00:00Z"},
	}
	for _, r := range rows {
		if _, err := db.ExecContext(ctx, `insert into access_daily values(?,?,?,?,?,?,?,?,?,?)`,
			r.day, r.host, r.route, r.sc, r.src, r.cc, r.vis, r.req, r.bytes, r.last); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.ExecContext(ctx, `insert into collector_meta values('retention_days','90'),('last_run','2026-12-21T02:15:00Z'),('last_parsed','761'),('last_skipped','0')`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	t.Setenv("CLOUDIF_ACCESS_TOKEN", "secret-token")
	t.Setenv("CLOUDIF_ACCESS_DB", dbPath)
	t.Setenv("CLOUDIF_ACCESS_HOST", "10.62.91.25")
	t.Setenv("CLOUDIF_ACCESS_PORT", "18210")
	t.Setenv("CLOUDIF_ACCESS_ALLOWED", allowed)
	cfg, err := config.LoadAPI()
	if err != nil {
		t.Fatal(err)
	}
	return New(cfg)
}
