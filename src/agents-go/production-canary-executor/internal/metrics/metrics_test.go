package metrics

import (
	"strings"
	"testing"
	"time"
)

func lines(text string) map[string]string {
	out := map[string]string{}
	for _, line := range strings.Split(text, "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.SplitN(line, " ", 2)
		out[parts[0]] = parts[1]
	}
	return out
}

func TestRenderCountersAndHistogram(t *testing.T) {
	r := New("0.1.0")
	r.IncRequest("deploy", "200")
	r.IncRequest("deploy", "200")
	r.IncRequest("status", "401")
	r.ObserveDuration("deploy", 10*time.Millisecond)
	r.ObserveDuration("deploy", 3*time.Second)
	r.IncInflight("deploy")
	r.IncIdempotentReplay()
	r.IncDeploy("active")
	r.IncRollback("error")

	got := lines(string(r.Render()))
	want := map[string]string{
		`cloudiff_executor_requests_total{op="deploy",code="200"}`:                  "2",
		`cloudiff_executor_requests_total{op="status",code="401"}`:                  "1",
		`cloudiff_executor_request_duration_seconds_count{op="deploy"}`:             "2",
		`cloudiff_executor_request_duration_seconds_bucket{op="deploy",le="0.005"}`: "0",
		`cloudiff_executor_request_duration_seconds_bucket{op="deploy",le="0.01"}`:  "1",
		`cloudiff_executor_request_duration_seconds_bucket{op="deploy",le="0.025"}`: "1",
		`cloudiff_executor_request_duration_seconds_bucket{op="deploy",le="5"}`:     "2",
		`cloudiff_executor_request_duration_seconds_bucket{op="deploy",le="+Inf"}`:  "2",
		`cloudiff_executor_inflight{op="deploy"}`:                                   "1",
		"cloudiff_executor_idempotent_replays_total":                                "1",
		`cloudiff_executor_deploys_total{outcome="active"}`:                         "1",
		`cloudiff_executor_rollbacks_total{outcome="error"}`:                        "1",
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q", k, got[k], v)
		}
	}
	if got[`cloudiff_executor_info{service="production-canary-executor",version="0.1.0"}`] != "1" {
		t.Errorf("info missing: %v", got)
	}
	if _, ok := got["go_goroutines"]; !ok {
		t.Error("go_goroutines missing")
	}
}

func stable(text string) string {
	// Runtime memory counters move between calls; everything else must not.
	var b strings.Builder
	for _, line := range strings.Split(text, "\n") {
		if strings.Contains(line, "go_memstats_alloc_bytes") {
			continue
		}
		b.WriteString(line)
		b.WriteString("\n")
	}
	return b.String()
}

func TestRenderIsDeterministicAndSorted(t *testing.T) {
	r := New("dev")
	r.IncRequest("status", "200")
	r.IncRequest("deploy", "502")
	r.IncRequest("deploy", "200")
	first := stable(string(r.Render()))
	second := stable(string(r.Render()))
	if first != second {
		t.Fatal("Render is not stable")
	}
	if strings.Index(first, `op="deploy",code="200"`) > strings.Index(first, `op="deploy",code="502"`) {
		t.Fatal("codes are not sorted")
	}
	if strings.Index(first, `op="deploy",code=`) > strings.Index(first, `op="status",code=`) {
		t.Fatal("ops are not sorted")
	}
}

func TestInflightNeverGoesNegative(t *testing.T) {
	r := New("dev")
	r.IncInflight("deploy")
	r.DecInflight("deploy")
	r.DecInflight("deploy")
	if v := lines(string(r.Render()))[`cloudiff_executor_inflight{op="deploy"}`]; v != "0" {
		t.Fatalf("inflight = %q", v)
	}
}
