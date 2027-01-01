package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"
)

func TestOpenRWInitAndQueries(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "access.db")
	db, err := OpenRW(ctx, path)
	if err != nil {
		t.Fatalf("OpenRW: %v", err)
	}
	defer db.Close()
	var mode string
	if err := db.QueryRowContext(ctx, "pragma journal_mode").Scan(&mode); err != nil || mode != "delete" {
		t.Fatalf("journal_mode=%q err=%v", mode, err)
	}
	if err := InitSchema(ctx, db); err != nil {
		t.Fatalf("InitSchema: %v", err)
	}
	meta, err := Meta(ctx, db)
	if err != nil || len(meta) != 0 {
		t.Fatalf("Meta empty: %v %v", meta, err)
	}

	// Empty database: Python's sum(case...) is NULL while coalesce/count are 0.
	s, err := QuerySummary(ctx, db, 7)
	if err != nil {
		t.Fatalf("QuerySummary empty: %v", err)
	}
	if s.Requests != 0 || s.UniqueVisitors != 0 || s.Bytes != 0 || s.Hosts != 0 {
		t.Errorf("empty summary non-zero: %+v", s)
	}
	if s.PublicRequests.Valid || s.InternalRequests.Valid {
		t.Errorf("empty summary sums should be NULL: %+v", s)
	}
	hosts, err := QueryHosts(ctx, db, 7)
	if err != nil || len(hosts) != 0 {
		t.Errorf("empty hosts: %v %v", hosts, err)
	}
	routes, err := QueryRoutes(ctx, db, 7, "")
	if err != nil || len(routes) != 0 {
		t.Errorf("empty routes: %v %v", routes, err)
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
		if _, err := db.ExecContext(ctx,
			`insert into access_daily values(?,?,?,?,?,?,?,?,?,?)`,
			r.day, r.host, r.route, r.sc, r.src, r.cc, r.vis, r.req, r.bytes, r.last); err != nil {
			t.Fatalf("insert: %v", err)
		}
	}

	s, err = QuerySummary(ctx, db, 7)
	if err != nil {
		t.Fatal(err)
	}
	if s.Requests != 12 || s.UniqueVisitors != 2 || s.Bytes != 350 || s.Hosts != 2 ||
		!s.PublicRequests.Valid || s.PublicRequests.Int64 != 2 ||
		!s.InternalRequests.Valid || s.InternalRequests.Int64 != 10 {
		t.Errorf("summary 7d: %+v", s)
	}
	s, err = QuerySummary(ctx, db, 90)
	if err != nil {
		t.Fatal(err)
	}
	if s.Requests != 23 || s.UniqueVisitors != 3 || s.Bytes != 360 || s.Hosts != 3 ||
		s.PublicRequests.Int64 != 2 || s.InternalRequests.Int64 != 21 {
		t.Errorf("summary 90d: %+v", s)
	}
	s, err = QuerySummary(ctx, db, 1)
	if err != nil {
		t.Fatal(err)
	}
	if s.Requests != 12 || s.Hosts != 2 {
		t.Errorf("summary 1d: %+v", s)
	}

	hosts, err = QueryHosts(ctx, db, 7)
	if err != nil {
		t.Fatal(err)
	}
	if len(hosts) != 2 {
		t.Fatalf("hosts len=%d", len(hosts))
	}
	// order by requests desc: b (7) then a (5).
	if hosts[0].Host.String != "b.example" || hosts[0].Requests.Int64 != 7 ||
		hosts[0].PublicRequests.Int64 != 0 || hosts[0].InternalRequests.Int64 != 7 ||
		hosts[0].InternalUniqueVisitors.Int64 != 1 || hosts[0].PublicUniqueVisitors.Int64 != 0 ||
		hosts[0].LastSeen.String != "2026-12-21T03:00:00Z" {
		t.Errorf("host0: %+v", hosts[0])
	}
	if hosts[1].Host.String != "a.example" || hosts[1].Requests.Int64 != 5 ||
		hosts[1].UniqueVisitors.Int64 != 2 || hosts[1].Bytes.Int64 != 150 ||
		hosts[1].Errors.Int64 != 2 || hosts[1].PublicErrors.Int64 != 2 ||
		hosts[1].InternalErrors.Int64 != 0 || hosts[1].PublicUniqueVisitors.Int64 != 1 ||
		hosts[1].InternalUniqueVisitors.Int64 != 1 ||
		hosts[1].LastSeen.String != "2026-12-21T02:00:00Z" {
		t.Errorf("host1: %+v", hosts[1])
	}

	routes, err = QueryRoutes(ctx, db, 7, "a.example")
	if err != nil {
		t.Fatal(err)
	}
	if len(routes) != 1 {
		t.Fatalf("routes host filter len=%d", len(routes))
	}
	r := routes[0]
	if r.Host.String != "a.example" || r.Route.String != "/api" || r.Requests.Int64 != 5 ||
		r.UniqueVisitors.Int64 != 2 || r.Bytes.Int64 != 150 || r.PublicRequests.Int64 != 2 ||
		r.InternalRequests.Int64 != 3 || r.PublicErrors.Int64 != 2 || r.InternalErrors.Int64 != 0 ||
		r.PublicUniqueVisitors.Int64 != 1 || r.LastSeen.String != "2026-12-21T02:00:00Z" {
		t.Errorf("route: %+v", r)
	}
	routes, err = QueryRoutes(ctx, db, 7, "")
	if err != nil || len(routes) != 2 {
		t.Fatalf("routes all: %v %v", routes, err)
	}
	if routes[0].Host.String != "b.example" || routes[0].Requests.Int64 != 7 {
		t.Errorf("routes order: %+v", routes)
	}
	routes, err = QueryRoutes(ctx, db, 7, "missing")
	if err != nil || len(routes) != 0 {
		t.Errorf("routes missing host: %v %v", routes, err)
	}
	routes, err = QueryPushRoutes(ctx, db, 90)
	if err != nil || len(routes) != 3 {
		t.Errorf("push routes 90d: len=%d err=%v", len(routes), err)
	}
}

func TestOpenRODoesNotWriteAndMissingFails(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "access.db")
	db, err := OpenRW(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if err := InitSchema(ctx, db); err != nil {
		t.Fatal(err)
	}
	db.Close()

	ro, err := OpenAPIRO(path)
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	if _, err := ro.ExecContext(ctx, "insert into collector_meta values('x','y')"); err == nil {
		t.Error("read-only connection accepted a write")
	}

	missing, err := OpenAPIRO(filepath.Join(t.TempDir(), "missing.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer missing.Close()
	var k, v string
	if err := missing.QueryRowContext(ctx, "select key,value from collector_meta").Scan(&k, &v); err == nil {
		t.Error("missing database query should fail")
	}
	// Zero rows is not an error for Meta.
	_ = sql.ErrNoRows
}
