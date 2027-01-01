package metrics

import (
	"strings"
	"testing"
	"time"
)

func TestPrometheusOutput(t *testing.T) {
	reg := New("1.2.3")
	reg.ObserveHTTP("/v1/deploy", 200)
	reg.ObserveHTTP("/v1/deploy", 200)
	reg.ObserveHTTP("/v1/status", 401)
	reg.ObserveJob("deploy", "succeeded", 1500*time.Millisecond)
	reg.ObserveJob("deploy", "failed", 500*time.Millisecond)
	reg.ObserveDockerOp("create", true)
	reg.ObserveDockerOp("create", false)
	reg.SetReleases(3)

	var b strings.Builder
	if err := reg.WritePrometheus(&b); err != nil {
		t.Fatal(err)
	}
	out := b.String()

	for _, want := range []string{
		`cloudif_build_info{service="production-homologation-executor",version="1.2.3"} 1`,
		`cloudif_http_requests_total{route="/v1/deploy",code="200"} 2`,
		`cloudif_http_requests_total{route="/v1/status",code="401"} 1`,
		`cloudif_jobs_total{role="homologation",job="deploy",result="failed"} 1`,
		`cloudif_jobs_total{role="homologation",job="deploy",result="succeeded"} 1`,
		`cloudif_job_duration_seconds_sum{role="homologation",job="deploy"} 2`,
		`cloudif_job_duration_seconds_count{role="homologation",job="deploy"} 2`,
		`cloudif_docker_ops_total{op="create",result="error"} 1`,
		`cloudif_docker_ops_total{op="create",result="ok"} 1`,
		`cloudif_state_releases 3`,
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q\n%s", want, out)
		}
	}
	if !strings.Contains(out, "# TYPE cloudif_jobs_total counter") {
		t.Fatal("missing TYPE line")
	}
}

func TestPrometheusOutputIsSorted(t *testing.T) {
	reg := New("test")
	reg.ObserveHTTP("/v1/status", 200)
	reg.ObserveHTTP("/health", 200)
	reg.ObserveHTTP("/metrics", 200)

	var b strings.Builder
	if err := reg.WritePrometheus(&b); err != nil {
		t.Fatal(err)
	}
	out := b.String()
	health := strings.Index(out, `route="/health"`)
	metrics := strings.Index(out, `route="/metrics"`)
	status := strings.Index(out, `route="/v1/status"`)
	if !(health < metrics && metrics < status) {
		t.Fatalf("routes not sorted: %d %d %d", health, metrics, status)
	}
}

func TestConcurrentObservations(t *testing.T) {
	reg := New("test")
	done := make(chan struct{})
	for i := 0; i < 4; i++ {
		go func() {
			defer func() { done <- struct{}{} }()
			for j := 0; j < 100; j++ {
				reg.ObserveHTTP("/health", 200)
				reg.ObserveJob("deploy", "succeeded", time.Millisecond)
			}
		}()
	}
	for i := 0; i < 4; i++ {
		<-done
	}
	var b strings.Builder
	if err := reg.WritePrometheus(&b); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(b.String(), `cloudif_http_requests_total{route="/health",code="200"} 400`) {
		t.Fatalf("unexpected counter:\n%s", b.String())
	}
}
