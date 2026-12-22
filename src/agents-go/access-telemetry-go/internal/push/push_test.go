package push

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"cloudiff.local/agents/access-telemetry-go/internal/config"
	"cloudiff.local/agents/access-telemetry-go/internal/store"
)

func seedDB(t *testing.T) string {
	t.Helper()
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
	rows := []struct {
		day, host, route, sc, src, cc, vis string
		req, bytes                         int64
		last                               string
	}{
		{today, "a.example", "/api", "2xx", "internal", "api", "v1", 3, 100, "2026-12-21T01:00:00Z"},
		{today, "a.example", "/api", "4xx", "public", "bot", "v2", 2, 50, "2026-12-21T02:00:00Z"},
		{today, "b.example", "/cloudiff/portal", "2xx", "internal", "browser", "v1", 7, 200, "2026-12-21T03:00:00Z"},
	}
	for _, r := range rows {
		if _, err := db.ExecContext(ctx, `insert into access_daily values(?,?,?,?,?,?,?,?,?,?)`,
			r.day, r.host, r.route, r.sc, r.src, r.cc, r.vis, r.req, r.bytes, r.last); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()
	return dbPath
}

func TestPushPayloadAndSuccess(t *testing.T) {
	dbPath := seedDB(t)
	var gotMethod, gotPath, gotAuth, gotCT, gotUA, gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath = r.Method, r.URL.Path
		gotAuth, gotCT, gotUA = r.Header.Get("Authorization"), r.Header.Get("Content-Type"), r.Header.Get("User-Agent")
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()
	now := time.Date(2026, 12, 21, 3, 0, 0, 0, time.UTC)
	cfg := config.Push{DB: dbPath, URL: srv.URL + "/cloudiff/internal/access-ingest", Token: "itok", Days: 7, SourceHost: "mauricio"}
	res, err := Run(context.Background(), cfg, srv.Client(), func() time.Time { return now })
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if gotMethod != "POST" || gotPath != "/cloudiff/internal/access-ingest" {
		t.Errorf("method/path: %s %s", gotMethod, gotPath)
	}
	if gotAuth != "Bearer itok" || gotCT != "application/json" || gotUA != "cloudif-access-push/1.0" {
		t.Errorf("headers: auth=%q ct=%q ua=%q", gotAuth, gotCT, gotUA)
	}
	summary := `{"requests":12,"unique_visitors":2,"bytes":350,"hosts":2,"public_requests":2,"internal_requests":10}`
	hostB := `{"host":"b.example","requests":7,"unique_visitors":1,"bytes":200,"errors":0,"public_requests":0,"internal_requests":7,"public_errors":0,"internal_errors":0,"public_unique_visitors":0,"internal_unique_visitors":1,"last_seen":"2026-12-21T03:00:00Z"}`
	hostA := `{"host":"a.example","requests":5,"unique_visitors":2,"bytes":150,"errors":2,"public_requests":2,"internal_requests":3,"public_errors":2,"internal_errors":0,"public_unique_visitors":1,"internal_unique_visitors":1,"last_seen":"2026-12-21T02:00:00Z"}`
	routeB := `{"host":"b.example","route":"/cloudiff/portal","requests":7,"unique_visitors":1,"bytes":200,"public_requests":0,"internal_requests":7,"public_errors":0,"internal_errors":0,"public_unique_visitors":0,"last_seen":"2026-12-21T03:00:00Z"}`
	routeA := `{"host":"a.example","route":"/api","requests":5,"unique_visitors":2,"bytes":150,"public_requests":2,"internal_requests":3,"public_errors":2,"internal_errors":0,"public_unique_visitors":1,"last_seen":"2026-12-21T02:00:00Z"}`
	wantBody := `{"source_host":"mauricio","window_days":7,"summary":` + summary + `,"hosts":[` + hostB + `,` + hostA + `],"routes":[` + routeB + `,` + routeA + `]}`
	if gotBody != wantBody {
		t.Errorf("payload:\n got %s\nwant %s", gotBody, wantBody)
	}
	if res.Requests != 12 || res.Hosts != 2 || res.Routes != 2 {
		t.Errorf("res=%+v", res)
	}
	if want := `{"ok": true, "requests": 12, "hosts": 2, "routes": 2, "at": "2026-12-21T03:00:00Z"}`; res.PythonJSON() != want {
		t.Errorf("PythonJSON=%s want %s", res.PythonJSON(), want)
	}
}

func TestPushFailures(t *testing.T) {
	goodDB := seedDB(t)
	cases := []struct {
		name   string
		status int
		body   string
	}{
		{"status500", 500, `{"ok":false}`},
		{"notAccepted", 200, `{"ok":true}`},
		{"okFalse", 202, `{"ok":false}`},
		{"okZero", 202, `{"ok":0}`},
		{"okNull", 202, `{"ok":null}`},
		{"invalidJSON", 202, `nope`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			cfg := config.Push{DB: goodDB, URL: srv.URL, Token: "t", Days: 7, SourceHost: "mauricio"}
			if _, err := Run(context.Background(), cfg, srv.Client(), nil); err == nil {
				t.Errorf("expected error for %s", tc.name)
			}
		})
	}
	// Missing DB fails.
	cfg := config.Push{DB: filepath.Join(t.TempDir(), "missing.db"), URL: "http://127.0.0.1:1/x", Token: "t", Days: 7, SourceHost: "mauricio"}
	if _, err := Run(context.Background(), cfg, nil, nil); err == nil {
		t.Error("missing db should fail")
	}
	// Response ok:1 (truthy number) is accepted like Python's body.get('ok').
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"ok":1}`))
	}))
	defer srv.Close()
	cfg.URL = srv.URL
	cfg.DB = goodDB
	if _, err := Run(context.Background(), cfg, srv.Client(), nil); err != nil {
		t.Errorf("ok:1 should pass: %v", err)
	}
	_ = json.Unmarshal
}
