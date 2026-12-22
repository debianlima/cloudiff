package obs

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestMetricsRender(t *testing.T) {
	metrics := NewMetrics("9.9.9")
	metrics.Observe("GET /health", 200, 2*time.Millisecond)
	metrics.Observe("GET /health", 200, 3*time.Millisecond)
	metrics.Observe("GET /status", 403, time.Millisecond)
	metrics.IncInflight()
	metrics.IncIdempotentReplay()
	text := metrics.Render()
	for _, want := range []string{
		"cloudiff_forja_agent_up 1",
		`cloudiff_forja_agent_build_info{version="9.9.9"} 1`,
		`cloudiff_forja_agent_requests_total{route="GET /health",code="200"} 2`,
		`cloudiff_forja_agent_requests_total{route="GET /status",code="403"} 1`,
		`cloudiff_forja_agent_request_duration_seconds_count{route="GET /health",code="200"} 2`,
		"cloudiff_forja_agent_inflight_requests 1",
		"cloudiff_forja_agent_idempotent_replays_total 1",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("metrics missing %q:\n%s", want, text)
		}
	}
	metrics.DecInflight()
	if !strings.Contains(metrics.Render(), "cloudiff_forja_agent_inflight_requests 0") {
		t.Fatal("inflight gauge did not decrement")
	}
}

func TestNilMetricsAreSafe(t *testing.T) {
	var metrics *Metrics
	metrics.IncInflight()
	metrics.DecInflight()
	metrics.IncIdempotentReplay()
	metrics.Observe("GET /health", 200, time.Millisecond)
}

func TestTraceContext(t *testing.T) {
	ctx := WithTrace(context.Background(), "abc123")
	if got := TraceFrom(ctx); got != "abc123" {
		t.Fatalf("trace = %q", got)
	}
	if got := TraceFrom(context.Background()); got != "" {
		t.Fatalf("unexpected trace %q", got)
	}
}
