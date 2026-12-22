// Package store owns the SQLite access.db schema and the three read queries
// shared by the API and the push one-shot. DSN settings mirror the Python
// connections: read-only mode with busy_timeout=10s for the API, immutable
// read-only with busy_timeout=20s for push, read-write with busy_timeout=30s
// and journal_mode=DELETE for the collector.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"strings"

	_ "modernc.org/sqlite" // pure-Go SQLite driver (CGO_ENABLED=0 friendly)
)

// Schema statements are byte-compatible with cloudif-access-collector.py so a
// database created by either implementation has the same sqlite_master text.
var schemaStatements = []string{
	`create table if not exists offsets(path text primary key,inode integer not null,offset integer not null,updated_at text not null)`,
	`create table if not exists access_daily(day text not null,host text not null,route text not null,status_class text not null,source text not null,client_class text not null,visitor_hash text not null,requests integer not null default 0,bytes integer not null default 0,last_seen text not null,primary key(day,host,route,status_class,source,client_class,visitor_hash))`,
	`create index if not exists idx_access_day_host on access_daily(day,host)`,
	`create table if not exists collector_meta(key text primary key,value text not null)`,
}

func fileDSN(path, query string) string {
	p := filepath.ToSlash(path)
	if !strings.HasPrefix(p, "/") {
		// Windows drive paths (C:/...) keep the SQLite file:///C:/ form.
		p = "/" + p
	}
	u := url.URL{Scheme: "file", Path: p}
	if query != "" {
		u.RawQuery = query
	}
	return u.String()
}

// OpenAPIRO opens the database the way GET queries do: mode=ro and a 10s busy
// timeout. A new *sql.DB is cheap and callers close it per request, matching
// the Python open/close per query.
func OpenAPIRO(path string) (*sql.DB, error) {
	dsn := fileDSN(path, "mode=ro&_pragma=busy_timeout(10000)")
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	return db, nil
}

// OpenPushRO opens the database with mode=ro&immutable=1 and busy_timeout=20s,
// matching cloudif-access-push.py.
func OpenPushRO(path string) (*sql.DB, error) {
	dsn := fileDSN(path, "mode=ro&immutable=1&_pragma=busy_timeout(20000)")
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	return db, nil
}

// OpenRW opens the database read-write with a 30s busy timeout and
// journal_mode=DELETE, matching conn()/init() in the collector.
func OpenRW(ctx context.Context, path string) (*sql.DB, error) {
	dsn := fileDSN(path, "_pragma=busy_timeout(30000)")
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	if _, err := db.ExecContext(ctx, "pragma busy_timeout=30000"); err != nil {
		db.Close()
		return nil, err
	}
	var mode string
	if err := db.QueryRowContext(ctx, "pragma journal_mode=delete").Scan(&mode); err != nil {
		db.Close()
		return nil, err
	}
	if !strings.EqualFold(mode, "delete") {
		db.Close()
		return nil, fmt.Errorf("journal_mode inesperado: %q", mode)
	}
	return db, nil
}

// InitSchema creates the collector tables and index if absent.
func InitSchema(ctx context.Context, db *sql.DB) error {
	for _, stmt := range schemaStatements {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			return err
		}
	}
	return nil
}

// Meta returns collector_meta as a map.
func Meta(ctx context.Context, db *sql.DB) (map[string]string, error) {
	rows, err := db.QueryContext(ctx, `select key,value from collector_meta`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}
		out[k] = v
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// Summary aggregates access_daily over the last days days.
type Summary struct {
	Requests         int64
	UniqueVisitors   int64
	Bytes            int64
	Hosts            int64
	PublicRequests   sql.NullInt64
	InternalRequests sql.NullInt64
}

// QuerySummary mirrors the /v1/summary and push summary SQL verbatim.
func QuerySummary(ctx context.Context, db *sql.DB, days int) (Summary, error) {
	var s Summary
	err := db.QueryRowContext(ctx,
		"select coalesce(sum(requests),0) requests,count(distinct visitor_hash) unique_visitors,coalesce(sum(bytes),0) bytes,count(distinct host) hosts,sum(case when source='public' then requests else 0 end) public_requests,sum(case when source='internal' then requests else 0 end) internal_requests from access_daily where day>=date('now',?)",
		daysArg(days),
	).Scan(&s.Requests, &s.UniqueVisitors, &s.Bytes, &s.Hosts, &s.PublicRequests, &s.InternalRequests)
	return s, err
}

// HostRow is one row of the per-host aggregate.
type HostRow struct {
	Host                   sql.NullString
	Requests               sql.NullInt64
	UniqueVisitors         sql.NullInt64
	Bytes                  sql.NullInt64
	Errors                 sql.NullInt64
	PublicRequests         sql.NullInt64
	InternalRequests       sql.NullInt64
	PublicErrors           sql.NullInt64
	InternalErrors         sql.NullInt64
	PublicUniqueVisitors   sql.NullInt64
	InternalUniqueVisitors sql.NullInt64
	LastSeen               sql.NullString
}

const hostQuery = "select host,sum(requests) requests,count(distinct visitor_hash) unique_visitors,sum(bytes) bytes,sum(case when status_class like '4%' or status_class like '5%' then requests else 0 end) errors,sum(case when source='public' then requests else 0 end) public_requests,sum(case when source='internal' then requests else 0 end) internal_requests,sum(case when source='public' and (status_class like '4%' or status_class like '5%') then requests else 0 end) public_errors,sum(case when source='internal' and (status_class like '4%' or status_class like '5%') then requests else 0 end) internal_errors,count(distinct case when source='public' then visitor_hash end) public_unique_visitors,count(distinct case when source='internal' then visitor_hash end) internal_unique_visitors,max(last_seen) last_seen from access_daily where day>=date('now',?) group by host order by requests desc"

// QueryHosts mirrors the /v1/hosts and push hosts SQL verbatim.
func QueryHosts(ctx context.Context, db *sql.DB, days int) ([]HostRow, error) {
	rows, err := db.QueryContext(ctx, hostQuery, daysArg(days))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanHosts(rows)
}

func scanHosts(rows *sql.Rows) ([]HostRow, error) {
	out := make([]HostRow, 0, 64)
	for rows.Next() {
		var r HostRow
		if err := rows.Scan(&r.Host, &r.Requests, &r.UniqueVisitors, &r.Bytes, &r.Errors,
			&r.PublicRequests, &r.InternalRequests, &r.PublicErrors, &r.InternalErrors,
			&r.PublicUniqueVisitors, &r.InternalUniqueVisitors, &r.LastSeen); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// RouteRow is one row of the per-route aggregate.
type RouteRow struct {
	Host                 sql.NullString
	Route                sql.NullString
	Requests             sql.NullInt64
	UniqueVisitors       sql.NullInt64
	Bytes                sql.NullInt64
	PublicRequests       sql.NullInt64
	InternalRequests     sql.NullInt64
	PublicErrors         sql.NullInt64
	InternalErrors       sql.NullInt64
	PublicUniqueVisitors sql.NullInt64
	LastSeen             sql.NullString
}

const routeQueryPrefix = "select host,route,sum(requests) requests,count(distinct visitor_hash) unique_visitors,sum(bytes) bytes,sum(case when source='public' then requests else 0 end) public_requests,sum(case when source='internal' then requests else 0 end) internal_requests,sum(case when source='public' and (status_class like '4%' or status_class like '5%') then requests else 0 end) public_errors,sum(case when source='internal' and (status_class like '4%' or status_class like '5%') then requests else 0 end) internal_errors,count(distinct case when source='public' then visitor_hash end) public_unique_visitors,max(last_seen) last_seen from access_daily where day>=date('now',?)"

// QueryRoutes mirrors /v1/routes: optional exact host filter, limit 200.
func QueryRoutes(ctx context.Context, db *sql.DB, days int, host string) ([]RouteRow, error) {
	rows, err := db.QueryContext(ctx,
		routeQueryPrefix+" and (?='' or host=?) group by host,route order by requests desc limit 200",
		daysArg(days), host, host)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanRoutes(rows)
}

// QueryPushRoutes mirrors cloudif-access-push.py routes query: no host filter,
// limit 500.
func QueryPushRoutes(ctx context.Context, db *sql.DB, days int) ([]RouteRow, error) {
	rows, err := db.QueryContext(ctx,
		routeQueryPrefix+" group by host,route order by requests desc limit 500",
		daysArg(days))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanRoutes(rows)
}

func scanRoutes(rows *sql.Rows) ([]RouteRow, error) {
	out := make([]RouteRow, 0, 128)
	for rows.Next() {
		var r RouteRow
		if err := rows.Scan(&r.Host, &r.Route, &r.Requests, &r.UniqueVisitors, &r.Bytes,
			&r.PublicRequests, &r.InternalRequests, &r.PublicErrors, &r.InternalErrors,
			&r.PublicUniqueVisitors, &r.LastSeen); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func daysArg(days int) string {
	return fmt.Sprintf("-%d days", days-1)
}

// ErrNotFound is returned by helpers when an expected row is missing.
var ErrNotFound = errors.New("not found")
