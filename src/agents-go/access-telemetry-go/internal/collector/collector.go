// Package collector is the Go port of cloudif-access-collector.py: incremental
// NPM access-log ingestion into SQLite (offsets, access_daily, collector_meta)
// with 90-day retention and an integrity_check at the end.
package collector

import (
	"bufio"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"cloudiff.local/agents/access-telemetry-go/internal/accesslog"
	"cloudiff.local/agents/access-telemetry-go/internal/config"
	"cloudiff.local/agents/access-telemetry-go/internal/store"
)

// Options carries injectable clock/inode hooks for deterministic tests.
type Options struct {
	Now   func() time.Time
	Inode func(path string, fi os.FileInfo) int64
}

// Result is the one-line JSON summary printed to stdout.
type Result struct {
	OK      bool
	Files   int
	Parsed  int64
	Skipped int64
}

// PythonJSON reproduces json.dumps(result) with Python's default separators
// (", ", ": ") and key order ok, files, parsed, skipped.
func (r Result) PythonJSON() string {
	return fmt.Sprintf(`{"ok": %t, "files": %d, "parsed": %d, "skipped": %d}`,
		r.OK, r.Files, r.Parsed, r.Skipped)
}

const (
	upsertDailySQL  = `insert into access_daily values(?,?,?,?,?,?,?,?,?,?) on conflict(day,host,route,status_class,source,client_class,visitor_hash) do update set requests=requests+1,bytes=bytes+excluded.bytes,last_seen=excluded.last_seen`
	selectOffsetSQL = `select inode,offset from offsets where path=?`
	upsertOffsetSQL = `insert into offsets values(?,?,?,?) on conflict(path) do update set inode=excluded.inode,offset=excluded.offset,updated_at=excluded.updated_at`
	upsertMetaSQL   = `insert into collector_meta values(?,?) on conflict(key) do update set value=excluded.value`
	pruneSQL        = `delete from access_daily where day < date('now','-90 days')`
)

// Run executes one collection pass and returns the counters. Any error leaves
// the transaction rolled back and returns a zero Result.
func Run(ctx context.Context, cfg config.Collector, opts Options) (Result, error) {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Inode == nil {
		opts.Inode = inodeOf
	}
	if err := os.MkdirAll(filepath.Dir(cfg.DB), 0o755); err != nil {
		return Result{}, fmt.Errorf("mkdir db dir: %w", err)
	}
	db, err := store.OpenRW(ctx, cfg.DB)
	if err != nil {
		return Result{}, fmt.Errorf("open db: %w", err)
	}
	defer db.Close()
	if err := store.InitSchema(ctx, db); err != nil {
		return Result{}, fmt.Errorf("init schema: %w", err)
	}
	pattern := filepath.Join(cfg.LogDir, "*access.log")
	paths, err := filepath.Glob(pattern)
	if err != nil {
		return Result{}, fmt.Errorf("glob logs: %w", err)
	}
	sort.Strings(paths)

	salt := []byte(cfg.Salt)
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return Result{}, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	dailyStmt, err := tx.PrepareContext(ctx, upsertDailySQL)
	if err != nil {
		return Result{}, fmt.Errorf("prepare upsert: %w", err)
	}
	defer dailyStmt.Close()
	offsetStmt, err := tx.PrepareContext(ctx, upsertOffsetSQL)
	if err != nil {
		return Result{}, fmt.Errorf("prepare offsets: %w", err)
	}
	defer offsetStmt.Close()
	metaStmt, err := tx.PrepareContext(ctx, upsertMetaSQL)
	if err != nil {
		return Result{}, fmt.Errorf("prepare meta: %w", err)
	}
	defer metaStmt.Close()

	var res Result
	res.OK = true
	for _, path := range paths {
		fi, err := os.Stat(path)
		if err != nil {
			return Result{}, fmt.Errorf("stat %s: %w", path, err)
		}
		if !fi.Mode().IsRegular() {
			continue
		}
		parsed, skipped, err := processFile(ctx, tx, dailyStmt, offsetStmt, path, fi, salt, opts)
		if err != nil {
			return Result{}, err
		}
		res.Files++
		res.Parsed += parsed
		res.Skipped += skipped
	}
	if _, err := tx.ExecContext(ctx, pruneSQL); err != nil {
		return Result{}, fmt.Errorf("prune: %w", err)
	}
	now := opts.Now()
	meta := []struct{ k, v string }{
		{"retention_days", "90"},
		{"last_run", config.NowUTC(now)},
		{"last_parsed", fmt.Sprintf("%d", res.Parsed)},
		{"last_skipped", fmt.Sprintf("%d", res.Skipped)},
	}
	for _, m := range meta {
		if _, err := metaStmt.ExecContext(ctx, m.k, m.v); err != nil {
			return Result{}, fmt.Errorf("meta %s: %w", m.k, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return Result{}, fmt.Errorf("commit: %w", err)
	}
	var integrity string
	if err := db.QueryRowContext(ctx, "pragma integrity_check").Scan(&integrity); err != nil {
		return Result{}, fmt.Errorf("integrity_check: %w", err)
	}
	if integrity != "ok" {
		return Result{}, fmt.Errorf("integrity_check falhou: %s", integrity)
	}
	return res, nil
}

func processFile(ctx context.Context, tx *sql.Tx, dailyStmt, offsetStmt *sql.Stmt, path string, fi os.FileInfo, salt []byte, opts Options) (parsed, skipped int64, err error) {
	inode := opts.Inode(path, fi)
	size := fi.Size()

	var start int64
	var rowInode, rowOffset int64
	err = tx.QueryRowContext(ctx, selectOffsetSQL, path).Scan(&rowInode, &rowOffset)
	switch {
	case err == nil:
		if rowInode == inode && rowOffset <= size {
			start = rowOffset
		}
	case errors.Is(err, sql.ErrNoRows):
		start = 0
	default:
		return 0, 0, fmt.Errorf("select offset %s: %w", path, err)
	}

	f, err := os.Open(path)
	if err != nil {
		return 0, 0, fmt.Errorf("open %s: %w", path, err)
	}
	defer f.Close()
	if start > 0 {
		if _, err := f.Seek(start, io.SeekStart); err != nil {
			return 0, 0, fmt.Errorf("seek %s: %w", path, err)
		}
	}
	fallbackNow := opts.Now()
	br := bufio.NewReaderSize(f, 256*1024)
	var consumed int64
	for {
		raw, readErr := br.ReadBytes('\n')
		if len(raw) > 0 {
			consumed += int64(len(raw))
			line := strings.ToValidUTF8(accesslog.TrimLine(raw), string(rune(0xFFFD)))
			rec, ok := accesslog.Parse(line, salt, fallbackNow)
			if !ok {
				skipped++
			} else {
				if _, err := dailyStmt.ExecContext(ctx,
					rec.Day, rec.Host, rec.Route, rec.StatusClass, rec.Source,
					rec.ClientClass, rec.Visitor, int64(1), rec.Bytes, rec.LastSeen,
				); err != nil {
					return 0, 0, fmt.Errorf("upsert daily %s: %w", path, err)
				}
				parsed++
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				break
			}
			return 0, 0, fmt.Errorf("read %s: %w", path, readErr)
		}
	}
	newOffset := start + consumed
	updatedAt := config.NowUTC(opts.Now())
	if _, err := offsetStmt.ExecContext(ctx, path, inode, newOffset, updatedAt); err != nil {
		return 0, 0, fmt.Errorf("upsert offset %s: %w", path, err)
	}
	return parsed, skipped, nil
}
