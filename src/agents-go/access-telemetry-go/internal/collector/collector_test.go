package collector

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"cloudiff.local/agents/access-telemetry-go/internal/accesslog"
	"cloudiff.local/agents/access-telemetry-go/internal/config"
	"cloudiff.local/agents/access-telemetry-go/internal/store"
)

func sampleLine(tsUTC time.Time, upstream, status, method, host, uri, ip, length, ua string) string {
	ts := tsUTC.UTC().Format("02/Jan/2006:15:04:05 -0000")
	return fmt.Sprintf(`[%s] - %s %s - %s https %s "%s" [Client %s] [Length %s] [Gzip -] [Sent-to 10.62.92.7] "%s" "-"`,
		ts, upstream, status, method, host, uri, ip, length, ua)
}

func TestCollectorEndToEnd(t *testing.T) {
	dir := t.TempDir()
	logDir := filepath.Join(dir, "logs")
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(dir, "state", "access.db")
	now := time.Date(2026, 12, 21, 2, 15, 0, 0, time.UTC)
	day := now.Format("2006-01-02")
	t1 := now.Add(-10 * time.Minute)
	t2 := now.Add(-9 * time.Minute)
	t3 := now.Add(-8 * time.Minute)
	t4 := now.Add(-7 * time.Minute)
	t5 := now.Add(-6 * time.Minute)

	fileA := strings.Join([]string{
		sampleLine(t1, "-", "200", "GET", "A.example", "/api/x?a=1", "10.0.0.5", "10", "curl/8.0"),
		sampleLine(t2, "-", "200", "GET", "a.example", "/api/y", "10.0.0.5", "10", "curl/8.0"),
		sampleLine(t3, "500", "500", "POST", "a.example", "/api/z", "10.0.0.5", "30", "curl/8.0"),
		sampleLine(t4, "404", "404", "GET", "b.example", "/cloudiff/x/y/z", "8.8.8.8", "20", "Googlebot/2.1"),
		"garbage line",
	}, "\n") + "\n"
	// No trailing newline: final line must still be parsed, like Python's
	// text iteration.
	fileB := strings.Join([]string{
		sampleLine(t5, "302", "302", "GET", "c.example", "/storage/bucket/key", "8.8.8.8", "0", "Mozilla/5.0 (iPhone; Mobile)"),
		sampleLine(t5, "-", "-", "GET", "d.example", "/", "not-an-ip", "-", "curl/8.0"),
	}, "\n")
	pathA := filepath.Join(logDir, "a_access.log")
	pathB := filepath.Join(logDir, "b_access.log")
	if err := os.WriteFile(pathA, []byte(fileA), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pathB, []byte(fileB), 0o644); err != nil {
		t.Fatal(err)
	}
	// Non-matching file name is ignored by the glob.
	if err := os.WriteFile(filepath.Join(logDir, "ignored.log"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := config.Collector{DB: dbPath, LogDir: logDir, Salt: "salt"}
	opts := Options{Now: func() time.Time { return now }}
	ctx := context.Background()
	res, err := Run(ctx, cfg, opts)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !res.OK || res.Files != 2 || res.Parsed != 6 || res.Skipped != 1 {
		t.Fatalf("res=%+v", res)
	}
	if got, want := res.PythonJSON(), `{"ok": true, "files": 2, "parsed": 6, "skipped": 1}`; got != want {
		t.Errorf("PythonJSON=%q want %q", got, want)
	}

	db, err := store.OpenRW(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var rows, offsets int
	if err := db.QueryRowContext(ctx, "select count(*) from access_daily").Scan(&rows); err != nil || rows != 5 {
		t.Errorf("access_daily rows=%d err=%v", rows, err)
	}
	if err := db.QueryRowContext(ctx, "select count(*) from offsets").Scan(&offsets); err != nil || offsets != 2 {
		t.Errorf("offsets=%d err=%v", offsets, err)
	}
	salt := []byte("salt")
	visitor := accesslog.VisitorHash(salt, day, "10.0.0.5")
	var req int64
	var bytes int64
	var lastSeen string
	if err := db.QueryRowContext(ctx,
		`select requests,bytes,last_seen from access_daily where day=? and host='a.example' and route='/api' and status_class='2xx' and source='internal' and client_class='api' and visitor_hash=?`,
		day, visitor).Scan(&req, &bytes, &lastSeen); err != nil {
		t.Fatalf("row A 2xx: %v", err)
	}
	if req != 2 || bytes != 20 || lastSeen != t2.UTC().Format("2006-01-02T15:04:05Z") {
		t.Errorf("row A 2xx req=%d bytes=%d last=%s", req, bytes, lastSeen)
	}
	var req5xx int64
	if err := db.QueryRowContext(ctx,
		`select requests from access_daily where host='a.example' and route='/api' and status_class='5xx'`).Scan(&req5xx); err != nil || req5xx != 1 {
		t.Errorf("row A 5xx: %d %v", req5xx, err)
	}
	var src, cc, sc string
	if err := db.QueryRowContext(ctx,
		`select source,client_class,status_class from access_daily where host='b.example' and route='/cloudiff/x/y'`).Scan(&src, &cc, &sc); err != nil {
		t.Errorf("row B: %v", err)
	} else if src != "public" || cc != "bot" || sc != "4xx" {
		t.Errorf("row B src=%s cc=%s sc=%s", src, cc, sc)
	}
	if err := db.QueryRowContext(ctx,
		`select source,client_class,status_class from access_daily where host='c.example' and route='/storage'`).Scan(&src, &cc, &sc); err != nil {
		t.Errorf("row C: %v", err)
	} else if src != "public" || cc != "mobile" || sc != "3xx" {
		t.Errorf("row C src=%s cc=%s sc=%s", src, cc, sc)
	}
	if err := db.QueryRowContext(ctx,
		`select source,client_class,status_class,route from access_daily where host='d.example'`).Scan(&src, &cc, &sc, new(string)); err != nil {
		t.Errorf("row D: %v", err)
	} else if src != "unknown" || cc != "api" || sc != "unknown" {
		t.Errorf("row D src=%s cc=%s sc=%s", src, cc, sc)
	}
	meta, err := store.Meta(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	wantMeta := map[string]string{
		"retention_days": "90",
		"last_run":       "2026-12-21T02:15:00Z",
		"last_parsed":    "6",
		"last_skipped":   "1",
	}
	for k, want := range wantMeta {
		if meta[k] != want {
			t.Errorf("meta[%s]=%q want %q", k, meta[k], want)
		}
	}
	var offA, offB int64
	if err := db.QueryRowContext(ctx, "select offset from offsets where path=?", pathA).Scan(&offA); err != nil {
		t.Errorf("offset A: %v", err)
	}
	if err := db.QueryRowContext(ctx, "select offset from offsets where path=?", pathB).Scan(&offB); err != nil {
		t.Errorf("offset B: %v", err)
	}
	stA, _ := os.Stat(pathA)
	stB, _ := os.Stat(pathB)
	if offA != stA.Size() || offB != stB.Size() {
		t.Errorf("offsets A=%d/%d B=%d/%d", offA, stA.Size(), offB, stB.Size())
	}
	var updated string
	if err := db.QueryRowContext(ctx, "select updated_at from offsets where path=?", pathA).Scan(&updated); err != nil || updated != "2026-12-21T02:15:00Z" {
		t.Errorf("updated_at=%q err=%v", updated, err)
	}

	// Second run: no new lines.
	res, err = Run(ctx, cfg, opts)
	if err != nil {
		t.Fatal(err)
	}
	if res.Files != 2 || res.Parsed != 0 || res.Skipped != 0 {
		t.Errorf("second run res=%+v", res)
	}
	meta, _ = store.Meta(ctx, db)
	if meta["last_parsed"] != "0" || meta["last_skipped"] != "0" {
		t.Errorf("second run meta=%v", meta)
	}

	// Append one line to file A; only that line is parsed.
	extra := sampleLine(t5, "-", "200", "GET", "a.example", "/api/x", "10.0.0.5", "10", "curl/8.0") + "\n"
	f, err := os.OpenFile(pathA, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(extra); err != nil {
		t.Fatal(err)
	}
	f.Close()
	res, err = Run(ctx, cfg, opts)
	if err != nil {
		t.Fatal(err)
	}
	if res.Parsed != 1 || res.Skipped != 0 {
		t.Errorf("append run res=%+v", res)
	}
	if err := db.QueryRowContext(ctx,
		`select requests,bytes from access_daily where host='a.example' and route='/api' and status_class='2xx'`).Scan(&req, &bytes); err != nil {
		t.Fatalf("after append: %v", err)
	}
	if req != 3 || bytes != 30 {
		t.Errorf("after append req=%d bytes=%d", req, bytes)
	}

	// Truncate/rewrite file A to one line: same inode, offset > size ->
	// restart from zero (Python condition row[1] <= st.st_size).
	newLine := sampleLine(t5, "-", "200", "GET", "new.example", "/new", "10.0.0.6", "5", "curl/8.0") + "\n"
	if err := os.WriteFile(pathA, []byte(newLine), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err = Run(ctx, cfg, opts)
	if err != nil {
		t.Fatal(err)
	}
	if res.Parsed != 1 {
		t.Errorf("truncate run res=%+v", res)
	}
	var newReqs int64
	if err := db.QueryRowContext(ctx, "select requests from access_daily where host='new.example'").Scan(&newReqs); err != nil || newReqs != 1 {
		t.Errorf("new row: %d %v", newReqs, err)
	}

	// Retention: a 2000-01-01 row is pruned on every run.
	if _, err := db.ExecContext(ctx,
		`insert into access_daily values('2000-01-01','old','/','2xx','public','browser','x',1,1,'2000-01-01T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	if _, err := Run(ctx, cfg, opts); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(ctx, "select count(*) from access_daily where day='2000-01-01'").Scan(&rows); err != nil || rows != 0 {
		t.Errorf("retention left day 2000 rows=%d err=%v", rows, err)
	}
}

func TestCollectorInodeRotationRestartsFromZero(t *testing.T) {
	dir := t.TempDir()
	logDir := filepath.Join(dir, "logs")
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(logDir, "x_access.log")
	now := time.Date(2026, 12, 21, 2, 15, 0, 0, time.UTC)
	l1 := sampleLine(now, "-", "200", "GET", "x.example", "/a", "10.0.0.1", "1", "curl/8.0") + "\n"
	l2 := sampleLine(now, "-", "200", "GET", "x.example", "/b", "10.0.0.1", "1", "curl/8.0") + "\n"
	if err := os.WriteFile(path, []byte(l1), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := config.Collector{DB: filepath.Join(dir, "access.db"), LogDir: logDir, Salt: "s"}
	inode := int64(100)
	opts := Options{
		Now: func() time.Time { return now },
		Inode: func(string, os.FileInfo) int64 {
			return inode
		},
	}
	ctx := context.Background()
	res, err := Run(ctx, cfg, opts)
	if err != nil || res.Parsed != 1 {
		t.Fatalf("first run res=%+v err=%v", res, err)
	}
	f, _ := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	f.WriteString(l2)
	f.Close()
	// New inode simulates log rotation while the file still grows.
	inode = 200
	res, err = Run(ctx, cfg, opts)
	if err != nil {
		t.Fatal(err)
	}
	// Rotation restarts at 0, so both lines are reparsed.
	if res.Parsed != 2 {
		t.Errorf("rotation parsed=%d want 2", res.Parsed)
	}
}

func TestCollectorEmptyLogDirAndMissing(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Collector{DB: filepath.Join(dir, "access.db"), LogDir: filepath.Join(dir, "nope"), Salt: "s"}
	res, err := Run(context.Background(), cfg, Options{})
	if err != nil {
		t.Fatalf("missing logdir: %v", err)
	}
	if res.Files != 0 || res.Parsed != 0 || res.Skipped != 0 {
		t.Errorf("res=%+v", res)
	}
}
