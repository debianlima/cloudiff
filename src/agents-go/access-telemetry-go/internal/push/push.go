// Package push is the Go port of cloudif-access-push.py: read a 7-day (clamped
// 1..90) window from the local access.db and POST the summary/hosts/routes
// payload to the hub ingest endpoint. The Python script is not wired to any
// unit or timer on the edge; the Go subcommand keeps the same contract for
// when push is activated.
package push

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	"cloudiff.local/agents/access-telemetry-go/internal/config"
	"cloudiff.local/agents/access-telemetry-go/internal/jsonx"
	"cloudiff.local/agents/access-telemetry-go/internal/store"
)

const maxResponseBytes = 1 << 20

// Result mirrors the Python print at the end of a successful push.
type Result struct {
	Requests int64
	Hosts    int
	Routes   int
	At       string
}

// PythonJSON matches json.dumps({'ok': True, ...}) default separators.
func (r Result) PythonJSON() string {
	return fmt.Sprintf(`{"ok": true, "requests": %d, "hosts": %d, "routes": %d, "at": "%s"}`,
		r.Requests, r.Hosts, r.Routes, r.At)
}

// Run reads the local DB and pushes the window. client may be nil, in which
// case a 20s-timeout client is used like urllib.request.urlopen(timeout=20).
func Run(ctx context.Context, cfg config.Push, client *http.Client, now func() time.Time) (Result, error) {
	if client == nil {
		client = &http.Client{Timeout: 20 * time.Second}
	}
	if now == nil {
		now = time.Now
	}
	db, err := store.OpenPushRO(cfg.DB)
	if err != nil {
		return Result{}, err
	}
	defer db.Close()
	payload, summary, hostCount, routeCount, err := buildPayload(ctx, db, cfg)
	if err != nil {
		return Result{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.URL, bytes.NewReader(payload))
	if err != nil {
		return Result{}, err
	}
	req.Header.Set("Authorization", "Bearer "+cfg.Token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "cloudif-access-push/1.0")
	resp, err := client.Do(req)
	if err != nil {
		return Result{}, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return Result{}, err
	}
	if resp.StatusCode != http.StatusAccepted {
		return Result{}, fmt.Errorf("ingest status %d: %s", resp.StatusCode, truncate(string(body), 300))
	}
	var decoded map[string]any
	if err := json.Unmarshal(body, &decoded); err != nil {
		return Result{}, fmt.Errorf("ingest resposta invalida: %w", err)
	}
	if !truthy(decoded["ok"]) {
		return Result{}, fmt.Errorf("ingest recusou: %s", truncate(string(body), 300))
	}
	return Result{
		Requests: summary.Requests,
		Hosts:    hostCount,
		Routes:   routeCount,
		At:       config.NowUTC(now()),
	}, nil
}

func buildPayload(ctx context.Context, db *sql.DB, cfg config.Push) ([]byte, store.Summary, int, int, error) {
	summary, err := store.QuerySummary(ctx, db, cfg.Days)
	if err != nil {
		return nil, store.Summary{}, 0, 0, fmt.Errorf("summary: %w", err)
	}
	hosts, err := store.QueryHosts(ctx, db, cfg.Days)
	if err != nil {
		return nil, store.Summary{}, 0, 0, fmt.Errorf("hosts: %w", err)
	}
	routes, err := store.QueryPushRoutes(ctx, db, cfg.Days)
	if err != nil {
		return nil, store.Summary{}, 0, 0, fmt.Errorf("routes: %w", err)
	}

	j := jsonx.New()
	j.Byte('{')
	j.Key("source_host")
	j.String(cfg.SourceHost)
	j.Byte(',')
	j.Key("window_days")
	j.Int64(int64(cfg.Days))
	j.Byte(',')
	j.Key("summary")
	writeSummary(j, summary)
	j.Byte(',')
	j.Key("hosts")
	j.Byte('[')
	for i, row := range hosts {
		if i > 0 {
			j.Byte(',')
		}
		writeHost(j, row)
	}
	j.Byte(']')
	j.Byte(',')
	j.Key("routes")
	j.Byte('[')
	for i, row := range routes {
		if i > 0 {
			j.Byte(',')
		}
		writeRoute(j, row)
	}
	j.Byte(']')
	j.Byte('}')
	return j.Bytes(), summary, len(hosts), len(routes), nil
}

func writeSummary(j *jsonx.Writer, s store.Summary) {
	j.Byte('{')
	j.Key("requests")
	j.Int64(s.Requests)
	j.Byte(',')
	j.Key("unique_visitors")
	j.Int64(s.UniqueVisitors)
	j.Byte(',')
	j.Key("bytes")
	j.Int64(s.Bytes)
	j.Byte(',')
	j.Key("hosts")
	j.Int64(s.Hosts)
	j.Byte(',')
	j.Key("public_requests")
	writeNullInt(j, s.PublicRequests)
	j.Byte(',')
	j.Key("internal_requests")
	writeNullInt(j, s.InternalRequests)
	j.Byte('}')
}

func writeHost(j *jsonx.Writer, row store.HostRow) {
	j.Byte('{')
	j.Key("host")
	writeNullString(j, row.Host)
	j.Byte(',')
	j.Key("requests")
	writeNullInt(j, row.Requests)
	j.Byte(',')
	j.Key("unique_visitors")
	writeNullInt(j, row.UniqueVisitors)
	j.Byte(',')
	j.Key("bytes")
	writeNullInt(j, row.Bytes)
	j.Byte(',')
	j.Key("errors")
	writeNullInt(j, row.Errors)
	j.Byte(',')
	j.Key("public_requests")
	writeNullInt(j, row.PublicRequests)
	j.Byte(',')
	j.Key("internal_requests")
	writeNullInt(j, row.InternalRequests)
	j.Byte(',')
	j.Key("public_errors")
	writeNullInt(j, row.PublicErrors)
	j.Byte(',')
	j.Key("internal_errors")
	writeNullInt(j, row.InternalErrors)
	j.Byte(',')
	j.Key("public_unique_visitors")
	writeNullInt(j, row.PublicUniqueVisitors)
	j.Byte(',')
	j.Key("internal_unique_visitors")
	writeNullInt(j, row.InternalUniqueVisitors)
	j.Byte(',')
	j.Key("last_seen")
	writeNullString(j, row.LastSeen)
	j.Byte('}')
}

func writeRoute(j *jsonx.Writer, row store.RouteRow) {
	j.Byte('{')
	j.Key("host")
	writeNullString(j, row.Host)
	j.Byte(',')
	j.Key("route")
	writeNullString(j, row.Route)
	j.Byte(',')
	j.Key("requests")
	writeNullInt(j, row.Requests)
	j.Byte(',')
	j.Key("unique_visitors")
	writeNullInt(j, row.UniqueVisitors)
	j.Byte(',')
	j.Key("bytes")
	writeNullInt(j, row.Bytes)
	j.Byte(',')
	j.Key("public_requests")
	writeNullInt(j, row.PublicRequests)
	j.Byte(',')
	j.Key("internal_requests")
	writeNullInt(j, row.InternalRequests)
	j.Byte(',')
	j.Key("public_errors")
	writeNullInt(j, row.PublicErrors)
	j.Byte(',')
	j.Key("internal_errors")
	writeNullInt(j, row.InternalErrors)
	j.Byte(',')
	j.Key("public_unique_visitors")
	writeNullInt(j, row.PublicUniqueVisitors)
	j.Byte(',')
	j.Key("last_seen")
	writeNullString(j, row.LastSeen)
	j.Byte('}')
}

func writeNullInt(j *jsonx.Writer, v sql.NullInt64) {
	if v.Valid {
		j.Int64(v.Int64)
	} else {
		j.Null()
	}
}

func writeNullString(j *jsonx.Writer, v sql.NullString) {
	if v.Valid {
		j.String(v.String)
	} else {
		j.Null()
	}
}

func truthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case float64:
		return x != 0
	case string:
		return x != ""
	case []any:
		return len(x) > 0
	case map[string]any:
		return len(x) > 0
	default:
		return true
	}
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
