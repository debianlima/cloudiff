// Package obs provides the observability primitives required by ADR-0001:
// structured JSON logs and a Prometheus text endpoint. It intentionally has no
// third-party dependencies so the binary stays static and small.
package obs

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Metrics is a minimal Prometheus registry for the agent.
type Metrics struct {
	version string
	started time.Time

	mu       sync.Mutex
	requests map[seriesKey]*series
	inflight atomic.Int64
	replays  atomic.Int64
}

type seriesKey struct {
	Route string
	Code  int
}

type series struct {
	Count   int64
	Seconds float64
}

// NewMetrics returns an empty registry.
func NewMetrics(version string) *Metrics {
	return &Metrics{version: version, started: time.Now(), requests: map[seriesKey]*series{}}
}

// Observe records one completed request.
func (m *Metrics) Observe(route string, code int, took time.Duration) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	key := seriesKey{Route: route, Code: code}
	item, ok := m.requests[key]
	if !ok {
		item = &series{}
		m.requests[key] = item
	}
	item.Count++
	item.Seconds += took.Seconds()
}

// IncInflight and DecInflight track concurrent requests.
func (m *Metrics) IncInflight() {
	if m != nil {
		m.inflight.Add(1)
	}
}

// DecInflight decrements the concurrency gauge.
func (m *Metrics) DecInflight() {
	if m != nil {
		m.inflight.Add(-1)
	}
}

// IncIdempotentReplay counts responses served with idempotent=true.
func (m *Metrics) IncIdempotentReplay() {
	if m != nil {
		m.replays.Add(1)
	}
}

// Render produces the Prometheus text exposition.
func (m *Metrics) Render() string {
	var b strings.Builder
	b.WriteString("# HELP cloudiff_forja_agent_up Always 1 while the process is alive.\n")
	b.WriteString("# TYPE cloudiff_forja_agent_up gauge\n")
	b.WriteString("cloudiff_forja_agent_up 1\n")
	b.WriteString("# HELP cloudiff_forja_agent_build_info Build information.\n")
	b.WriteString("# TYPE cloudiff_forja_agent_build_info gauge\n")
	fmt.Fprintf(&b, "cloudiff_forja_agent_build_info{version=%q} 1\n", m.version)
	b.WriteString("# HELP cloudiff_forja_agent_uptime_seconds Seconds since process start.\n")
	b.WriteString("# TYPE cloudiff_forja_agent_uptime_seconds counter\n")
	fmt.Fprintf(&b, "cloudiff_forja_agent_uptime_seconds %.0f\n", time.Since(m.started).Seconds())
	b.WriteString("# HELP cloudiff_forja_agent_inflight_requests Requests currently being served.\n")
	b.WriteString("# TYPE cloudiff_forja_agent_inflight_requests gauge\n")
	fmt.Fprintf(&b, "cloudiff_forja_agent_inflight_requests %d\n", m.inflight.Load())
	b.WriteString("# HELP cloudiff_forja_agent_idempotent_replays_total Responses served with idempotent=true.\n")
	b.WriteString("# TYPE cloudiff_forja_agent_idempotent_replays_total counter\n")
	fmt.Fprintf(&b, "cloudiff_forja_agent_idempotent_replays_total %d\n", m.replays.Load())

	m.mu.Lock()
	keys := make([]seriesKey, 0, len(m.requests))
	for key := range m.requests {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].Route != keys[j].Route {
			return keys[i].Route < keys[j].Route
		}
		return keys[i].Code < keys[j].Code
	})
	type row struct {
		key  seriesKey
		data series
	}
	rows := make([]row, 0, len(keys))
	for _, key := range keys {
		rows = append(rows, row{key: key, data: *m.requests[key]})
	}
	m.mu.Unlock()

	b.WriteString("# HELP cloudiff_forja_agent_requests_total HTTP requests by route and status.\n")
	b.WriteString("# TYPE cloudiff_forja_agent_requests_total counter\n")
	for _, item := range rows {
		fmt.Fprintf(&b, "cloudiff_forja_agent_requests_total{route=%q,code=%q} %d\n",
			item.key.Route, strconv.Itoa(item.key.Code), item.data.Count)
	}
	b.WriteString("# HELP cloudiff_forja_agent_request_duration_seconds_sum Total time spent serving a route.\n")
	b.WriteString("# TYPE cloudiff_forja_agent_request_duration_seconds_sum counter\n")
	for _, item := range rows {
		fmt.Fprintf(&b, "cloudiff_forja_agent_request_duration_seconds_sum{route=%q,code=%q} %g\n",
			item.key.Route, strconv.Itoa(item.key.Code), item.data.Seconds)
	}
	b.WriteString("# HELP cloudiff_forja_agent_request_duration_seconds_count Requests served per route.\n")
	b.WriteString("# TYPE cloudiff_forja_agent_request_duration_seconds_count counter\n")
	for _, item := range rows {
		fmt.Fprintf(&b, "cloudiff_forja_agent_request_duration_seconds_count{route=%q,code=%q} %d\n",
			item.key.Route, strconv.Itoa(item.key.Code), item.data.Count)
	}
	return b.String()
}

// NewLogger returns a JSON logger writing to stdout.
func NewLogger(level string) *slog.Logger {
	var lvl slog.Level
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "debug":
		lvl = slog.LevelDebug
	case "warn":
		lvl = slog.LevelWarn
	case "error":
		lvl = slog.LevelError
	default:
		lvl = slog.LevelInfo
	}
	return slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: lvl}))
}

type traceKey struct{}

// WithTrace stores a trace id in the context.
func WithTrace(ctx context.Context, traceID string) context.Context {
	return context.WithValue(ctx, traceKey{}, traceID)
}

// TraceFrom returns the trace id, if any.
func TraceFrom(ctx context.Context) string {
	if value, ok := ctx.Value(traceKey{}).(string); ok {
		return value
	}
	return ""
}
