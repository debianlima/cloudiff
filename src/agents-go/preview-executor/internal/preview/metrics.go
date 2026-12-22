package preview

import (
	"fmt"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// durationBuckets span the expected range: health checks in microseconds to
// docker create+start up to ~90 seconds.
var durationBuckets = []float64{0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 90, 120}

type requestKey struct {
	route string
	code  string
}

type dockerKey struct {
	op     string
	result string
}

// Metrics is a dependency-free Prometheus registry. Cardinality is bounded:
// routes are ServeMux patterns, never raw paths.
type Metrics struct {
	mu       sync.Mutex
	requests map[requestKey]uint64
	docker   map[dockerKey]uint64
	jobs     map[string]uint64
	buckets  []uint64
	sum      float64
	count    uint64

	inflight          int64
	idempotentReplays uint64
	previewsActive    int64
	previewsRemoved   int64
	start             time.Time
}

func newMetrics() *Metrics {
	return &Metrics{
		requests: map[requestKey]uint64{},
		docker:   map[dockerKey]uint64{},
		jobs:     map[string]uint64{},
		buckets:  make([]uint64, len(durationBuckets)+1),
		start:    time.Now(),
	}
}

func (m *Metrics) observeRequest(route string, status int, d time.Duration) {
	secs := d.Seconds()
	idx := len(durationBuckets)
	for i, le := range durationBuckets {
		if secs <= le {
			idx = i
			break
		}
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	m.requests[requestKey{route: route, code: strconv.Itoa(status)}]++
	m.buckets[idx]++
	m.sum += secs
	m.count++
}

func (m *Metrics) incInflight() {
	m.mu.Lock()
	m.inflight++
	m.mu.Unlock()
}

func (m *Metrics) decInflight() {
	m.mu.Lock()
	m.inflight--
	m.mu.Unlock()
}

func (m *Metrics) recordDocker(op, result string) {
	m.mu.Lock()
	m.docker[dockerKey{op: op, result: result}]++
	m.mu.Unlock()
}

func (m *Metrics) incJob(result string) {
	m.mu.Lock()
	m.jobs[result]++
	m.mu.Unlock()
}

func (m *Metrics) incIdempotentReplay() {
	m.mu.Lock()
	m.idempotentReplays++
	m.mu.Unlock()
}

func (m *Metrics) setPreviewCounts(active, removed int64) {
	m.mu.Lock()
	m.previewsActive, m.previewsRemoved = active, removed
	m.mu.Unlock()
}

// render returns Prometheus text exposition. Keys are sorted so scrapes are
// byte-stable.
func (m *Metrics) render() []byte {
	m.mu.Lock()
	keys := make([]requestKey, 0, len(m.requests))
	for k := range m.requests {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].route != keys[j].route {
			return keys[i].route < keys[j].route
		}
		return keys[i].code < keys[j].code
	})
	requests := make([]uint64, len(keys))
	for i, k := range keys {
		requests[i] = m.requests[k]
	}

	dockerKeys := make([]dockerKey, 0, len(m.docker))
	for k := range m.docker {
		dockerKeys = append(dockerKeys, k)
	}
	sort.Slice(dockerKeys, func(i, j int) bool {
		if dockerKeys[i].op != dockerKeys[j].op {
			return dockerKeys[i].op < dockerKeys[j].op
		}
		return dockerKeys[i].result < dockerKeys[j].result
	})
	dockerCounts := make([]uint64, len(dockerKeys))
	for i, k := range dockerKeys {
		dockerCounts[i] = m.docker[k]
	}

	jobKeys := make([]string, 0, len(m.jobs))
	for k := range m.jobs {
		jobKeys = append(jobKeys, k)
	}
	sort.Strings(jobKeys)
	jobCounts := make([]uint64, len(jobKeys))
	for i, k := range jobKeys {
		jobCounts[i] = m.jobs[k]
	}

	buckets := append([]uint64(nil), m.buckets...)
	sum, count := m.sum, m.count
	inflight := m.inflight
	replays := m.idempotentReplays
	active, removed := m.previewsActive, m.previewsRemoved
	uptime := time.Since(m.start).Seconds()
	m.mu.Unlock()

	var b strings.Builder
	b.Grow(4096)

	b.WriteString("# HELP cloudiff_preview_executor_info Build information.\n")
	b.WriteString("# TYPE cloudiff_preview_executor_info gauge\n")
	fmt.Fprintf(&b, "cloudiff_preview_executor_info{version=%q,go_version=%q} 1\n", Version, runtime.Version())

	b.WriteString("# HELP cloudiff_preview_executor_uptime_seconds Process uptime in seconds.\n")
	b.WriteString("# TYPE cloudiff_preview_executor_uptime_seconds gauge\n")
	fmt.Fprintf(&b, "cloudiff_preview_executor_uptime_seconds %s\n", strconv.FormatFloat(uptime, 'f', 3, 64))

	b.WriteString("# HELP cloudiff_preview_executor_inflight In-flight HTTP requests.\n")
	b.WriteString("# TYPE cloudiff_preview_executor_inflight gauge\n")
	fmt.Fprintf(&b, "cloudiff_preview_executor_inflight %d\n", inflight)

	b.WriteString("# HELP cloudiff_preview_executor_previews Preview records by status.\n")
	b.WriteString("# TYPE cloudiff_preview_executor_previews gauge\n")
	fmt.Fprintf(&b, "cloudiff_preview_executor_previews{status=%q} %d\n", StatusActive, active)
	fmt.Fprintf(&b, "cloudiff_preview_executor_previews{status=%q} %d\n", StatusRemoved, removed)

	b.WriteString("# HELP cloudiff_preview_executor_idempotent_replays_total Create replays answered idempotently.\n")
	b.WriteString("# TYPE cloudiff_preview_executor_idempotent_replays_total counter\n")
	fmt.Fprintf(&b, "cloudiff_preview_executor_idempotent_replays_total %d\n", replays)

	b.WriteString("# HELP cloudiff_preview_executor_requests_total HTTP requests by route and status code.\n")
	b.WriteString("# TYPE cloudiff_preview_executor_requests_total counter\n")
	for i, k := range keys {
		fmt.Fprintf(&b, "cloudiff_preview_executor_requests_total{route=%q,code=%q} %d\n", k.route, k.code, requests[i])
	}

	b.WriteString("# HELP cloudiff_jobs_total Preview jobs by result.\n")
	b.WriteString("# TYPE cloudiff_jobs_total counter\n")
	for i, result := range jobKeys {
		fmt.Fprintf(&b, "cloudiff_jobs_total{role=\"preview\",result=%q} %d\n", result, jobCounts[i])
	}

	b.WriteString("# HELP cloudiff_preview_executor_docker_ops_total Docker operations by result.\n")
	b.WriteString("# TYPE cloudiff_preview_executor_docker_ops_total counter\n")
	for i, k := range dockerKeys {
		fmt.Fprintf(&b, "cloudiff_preview_executor_docker_ops_total{op=%q,result=%q} %d\n", k.op, k.result, dockerCounts[i])
	}

	b.WriteString("# HELP cloudiff_preview_executor_request_duration_seconds HTTP request latency in seconds.\n")
	b.WriteString("# TYPE cloudiff_preview_executor_request_duration_seconds histogram\n")
	var cumulative uint64
	for i, le := range durationBuckets {
		cumulative += buckets[i]
		fmt.Fprintf(&b, "cloudiff_preview_executor_request_duration_seconds_bucket{le=%q} %d\n",
			strconv.FormatFloat(le, 'g', -1, 64), cumulative)
	}
	cumulative += buckets[len(durationBuckets)]
	fmt.Fprintf(&b, "cloudiff_preview_executor_request_duration_seconds_bucket{le=\"+Inf\"} %d\n", cumulative)
	fmt.Fprintf(&b, "cloudiff_preview_executor_request_duration_seconds_sum %s\n", strconv.FormatFloat(sum, 'g', -1, 64))
	fmt.Fprintf(&b, "cloudiff_preview_executor_request_duration_seconds_count %d\n", count)

	return []byte(b.String())
}
