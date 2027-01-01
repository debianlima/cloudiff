package preview

import (
	"strconv"
	"strings"
	"testing"
	"time"
)

// metricLines returns every exposition line that starts with prefix, in the
// order they were written. Used to assert ordering and absence, not just
// presence: a missing line must fail loudly.
func metricLines(body []byte, prefix string) []string {
	var out []string
	for _, raw := range strings.Split(string(body), "\n") {
		if strings.HasPrefix(raw, prefix) {
			out = append(out, raw)
		}
	}
	return out
}

func bucketLine(le string) string {
	return `cloudiff_preview_executor_request_duration_seconds_bucket{le="` + le + `"} `
}

func bucketValue(t *testing.T, body []byte, le string) uint64 {
	t.Helper()
	lines := metricLines(body, bucketLine(le))
	if len(lines) != 1 {
		t.Fatalf("bucket le=%q matched %d lines (%v), want exactly 1", le, len(lines), lines)
	}
	n, err := strconv.ParseUint(strings.TrimPrefix(lines[0], bucketLine(le)), 10, 64)
	if err != nil {
		t.Fatalf("bucket le=%q value %q: %v", le, lines[0], err)
	}
	return n
}

func scalarValue(t *testing.T, body []byte, name string) string {
	t.Helper()
	lines := metricLines(body, name+" ")
	if len(lines) != 1 {
		t.Fatalf("%s matched %d lines (%v), want exactly 1", name, len(lines), lines)
	}
	return strings.TrimPrefix(lines[0], name+" ")
}

func TestMetricsRender(t *testing.T) {
	m := newMetrics()
	m.observeRequest("GET /health", 200, 500*time.Microsecond)
	m.observeRequest("POST /v1/previews", 201, 2*time.Second)
	m.observeRequest("POST /v1/previews", 503, 10*time.Millisecond)
	m.recordDocker("container_create", "ok")
	m.recordDocker("container_create", "error")
	m.recordDocker("container_remove", "ok")
	m.incJob("created")
	m.incJob("idempotent")
	m.incInflight()
	m.incIdempotentReplay()
	m.setPreviewCounts(2, 1)

	out := string(m.render())
	for _, want := range []string{
		`cloudiff_preview_executor_info{version="0.1.0"`,
		"cloudiff_preview_executor_inflight 1",
		`cloudiff_preview_executor_previews{status="active"} 2`,
		`cloudiff_preview_executor_previews{status="removed"} 1`,
		"cloudiff_preview_executor_idempotent_replays_total 1",
		`cloudiff_preview_executor_requests_total{route="GET /health",code="200"} 1`,
		`cloudiff_preview_executor_requests_total{route="POST /v1/previews",code="201"} 1`,
		`cloudiff_preview_executor_requests_total{route="POST /v1/previews",code="503"} 1`,
		`cloudiff_jobs_total{role="preview",result="created"} 1`,
		`cloudiff_jobs_total{role="preview",result="idempotent"} 1`,
		`cloudiff_preview_executor_docker_ops_total{op="container_create",result="error"} 1`,
		`cloudiff_preview_executor_docker_ops_total{op="container_create",result="ok"} 1`,
		"cloudiff_preview_executor_request_duration_seconds_count 3",
		`cloudiff_preview_executor_request_duration_seconds_bucket{le="+Inf"} 3`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("metrics missing %q\n%s", want, out)
		}
	}

	body := m.render()
	if got := scalarValue(t, body, "cloudiff_preview_executor_request_duration_seconds_count"); got != "3" {
		t.Errorf("histogram count = %s, want 3", got)
	}
	if got := bucketValue(t, body, "+Inf"); got != 3 {
		t.Errorf("histogram +Inf = %d, want 3", got)
	}
	sum, err := strconv.ParseFloat(scalarValue(t, body, "cloudiff_preview_executor_request_duration_seconds_sum"), 64)
	if err != nil {
		t.Fatalf("parse histogram sum: %v", err)
	}
	// 0.0005 + 2 + 0.01
	if diff := sum - 2.0105; diff > 1e-9 || diff < -1e-9 {
		t.Errorf("histogram sum = %v, want 2.0105", sum)
	}
	if got := scalarValue(t, body, "cloudiff_preview_executor_idempotent_replays_total"); got != "1" {
		t.Errorf("idempotent replays = %s, want 1", got)
	}
}

func TestMetricsBucketClassification(t *testing.T) {
	m := newMetrics()
	m.observeRequest("GET /healthz", 200, 2*time.Millisecond)
	body := m.render()

	// 0.002s is <= 0.0025 and > 0.001: the first bucket is 0, every bucket
	// from 0.0025 to +Inf accumulates the observation.
	if got := bucketValue(t, body, "0.001"); got != 0 {
		t.Errorf("bucket le=0.001 = %d, want 0", got)
	}
	for _, le := range durationBuckets[1:] {
		label := strconv.FormatFloat(le, 'g', -1, 64)
		if got := bucketValue(t, body, label); got != 1 {
			t.Errorf("bucket le=%s = %d, want 1", label, got)
		}
	}
	if got := bucketValue(t, body, "+Inf"); got != 1 {
		t.Errorf("bucket le=+Inf = %d, want 1", got)
	}
}

func TestMetricsHistogramOverflowLandsInInfBucket(t *testing.T) {
	m := newMetrics()
	m.observeRequest("POST /v1/previews", 500, 500*time.Second)
	body := m.render()

	for _, le := range durationBuckets {
		label := strconv.FormatFloat(le, 'g', -1, 64)
		if got := bucketValue(t, body, label); got != 0 {
			t.Errorf("bucket le=%s = %d, want 0 (observation exceeds every bucket)", label, got)
		}
	}
	if got := bucketValue(t, body, "+Inf"); got != 1 {
		t.Errorf("bucket le=+Inf = %d, want 1", got)
	}
	if got := scalarValue(t, body, "cloudiff_preview_executor_request_duration_seconds_count"); got != "1" {
		t.Errorf("histogram count = %s, want 1", got)
	}
}

// Scrapes must be byte-stable: the exposition sorts routes, docker ops and job
// results so a diff between two scrapes only shows real counters.
func TestMetricsRenderIsSortedAndStable(t *testing.T) {
	m := newMetrics()
	m.observeRequest("POST /v1/previews", 503, time.Millisecond)
	m.observeRequest("GET /health", 200, time.Millisecond)
	m.observeRequest("POST /v1/previews", 201, time.Millisecond)
	m.recordDocker("network_inspect", "ok")
	m.recordDocker("container_create", "ok")
	m.recordDocker("container_create", "error")
	m.incJob("removed")
	m.incJob("created")

	first, second := m.render(), m.render()

	want := map[string][]string{
		"cloudiff_preview_executor_requests_total{": {
			`cloudiff_preview_executor_requests_total{route="GET /health",code="200"} 1`,
			`cloudiff_preview_executor_requests_total{route="POST /v1/previews",code="201"} 1`,
			`cloudiff_preview_executor_requests_total{route="POST /v1/previews",code="503"} 1`,
		},
		"cloudiff_jobs_total{": {
			`cloudiff_jobs_total{role="preview",result="created"} 1`,
			`cloudiff_jobs_total{role="preview",result="removed"} 1`,
		},
		"cloudiff_preview_executor_docker_ops_total{": {
			`cloudiff_preview_executor_docker_ops_total{op="container_create",result="error"} 1`,
			`cloudiff_preview_executor_docker_ops_total{op="container_create",result="ok"} 1`,
			`cloudiff_preview_executor_docker_ops_total{op="network_inspect",result="ok"} 1`,
		},
	}
	for prefix, wantLines := range want {
		got := metricLines(first, prefix)
		if strings.Join(got, "\n") != strings.Join(wantLines, "\n") {
			t.Errorf("%s order/value:\n got: %v\nwant: %v", prefix, got, wantLines)
		}
		if strings.Join(metricLines(second, prefix), "\n") != strings.Join(got, "\n") {
			t.Errorf("%s changed between renders", prefix)
		}
	}

	// Families are emitted in a fixed order too.
	order := []string{
		"cloudiff_preview_executor_info{",
		"cloudiff_preview_executor_uptime_seconds ",
		"cloudiff_preview_executor_inflight ",
		"cloudiff_preview_executor_previews{",
		"cloudiff_preview_executor_idempotent_replays_total ",
		"cloudiff_preview_executor_requests_total{",
		"cloudiff_jobs_total{",
		"cloudiff_preview_executor_docker_ops_total{",
		"cloudiff_preview_executor_request_duration_seconds_bucket{",
		"cloudiff_preview_executor_request_duration_seconds_sum ",
		"cloudiff_preview_executor_request_duration_seconds_count ",
	}
	exposition := string(first)
	last := -1
	for _, prefix := range order {
		idx := strings.Index(exposition, prefix)
		if idx < 0 {
			t.Fatalf("missing family %q", prefix)
		}
		if idx <= last {
			t.Errorf("family %q out of order (index %d after %d)", prefix, idx, last)
		}
		last = idx
	}
}

func TestMetricsConcurrentObservations(t *testing.T) {
	m := newMetrics()
	const workers, perWorker = 8, 50
	done := make(chan struct{})
	for i := 0; i < workers; i++ {
		go func() {
			defer func() { done <- struct{}{} }()
			for j := 0; j < perWorker; j++ {
				m.observeRequest("GET /health", 200, time.Millisecond)
				m.incInflight()
				m.decInflight()
				m.recordDocker("container_create", "ok")
				m.incJob("created")
			}
		}()
	}
	for i := 0; i < workers; i++ {
		<-done
	}
	body := m.render()
	if got := scalarValue(t, body, "cloudiff_preview_executor_request_duration_seconds_count"); got != strconv.Itoa(workers*perWorker) {
		t.Errorf("count = %s, want %d", got, workers*perWorker)
	}
	if got := scalarValue(t, body, "cloudiff_preview_executor_inflight"); got != "0" {
		t.Errorf("inflight = %s, want 0", got)
	}
	if got := bucketValue(t, body, "+Inf"); got != uint64(workers*perWorker) {
		t.Errorf("+Inf = %d, want %d", got, workers*perWorker)
	}
}
