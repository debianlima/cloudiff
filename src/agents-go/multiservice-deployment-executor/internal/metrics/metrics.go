// Package metrics keeps a tiny dependency-free Prometheus registry.
//
// The contract asks for /metrics with request counters, latency histograms,
// inflight gauge and idempotent replay counter. Keeping the exposition in
// process avoids pulling a client library into a single static binary.
package metrics

import (
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

var buckets = []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60}

type histogram struct {
	counts []uint64
	sum    float64
	total  uint64
}

// Registry is safe for concurrent use.
type Registry struct {
	mu         sync.Mutex
	requests   map[string]uint64
	durations  map[string]*histogram
	inflight   int64
	replays    uint64
	startedAt  time.Time
	processOps map[string]uint64
}

// New creates an empty registry.
func New() *Registry {
	return &Registry{
		requests:   map[string]uint64{},
		durations:  map[string]*histogram{},
		startedAt:  time.Now(),
		processOps: map[string]uint64{},
	}
}

// Observe records one HTTP request.
func (r *Registry) Observe(op string, code int, elapsed time.Duration) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	key := op + "\x00" + fmt.Sprintf("%d", code)
	r.requests[key]++
	hist, ok := r.durations[op]
	if !ok {
		hist = &histogram{counts: make([]uint64, len(buckets)+1)}
		r.durations[op] = hist
	}
	seconds := elapsed.Seconds()
	for index, bound := range buckets {
		if seconds <= bound {
			hist.counts[index]++
		}
	}
	hist.counts[len(buckets)]++
	hist.sum += seconds
	hist.total++
}

// IncInflight marks a request as started.
func (r *Registry) IncInflight() {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.inflight++
	r.mu.Unlock()
}

// DecInflight marks a request as finished.
func (r *Registry) DecInflight() {
	if r == nil {
		return
	}
	r.mu.Lock()
	if r.inflight > 0 {
		r.inflight--
	}
	r.mu.Unlock()
}

// IncIdempotent counts a replay answered from persisted state.
func (r *Registry) IncIdempotent() {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.replays++
	r.mu.Unlock()
}

// IncProcess counts executor-level operations (e.g. deploy, snapshot).
func (r *Registry) IncProcess(operation string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.processOps[operation]++
	r.mu.Unlock()
}

// Render produces the Prometheus text exposition (v0.0.4 format).
func (r *Registry) Render() string {
	if r == nil {
		return ""
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	var out strings.Builder
	out.WriteString("# HELP cloudiff_executor_requests_total HTTP requests served by operation and status.\n")
	out.WriteString("# TYPE cloudiff_executor_requests_total counter\n")
	requestKeys := make([]string, 0, len(r.requests))
	for key := range r.requests {
		requestKeys = append(requestKeys, key)
	}
	sort.Strings(requestKeys)
	for _, key := range requestKeys {
		parts := strings.SplitN(key, "\x00", 2)
		fmt.Fprintf(&out, "cloudiff_executor_requests_total{op=%q,code=%q} %d\n", parts[0], parts[1], r.requests[key])
	}
	out.WriteString("# HELP cloudiff_executor_request_duration_seconds Request latency.\n")
	out.WriteString("# TYPE cloudiff_executor_request_duration_seconds histogram\n")
	ops := make([]string, 0, len(r.durations))
	for op := range r.durations {
		ops = append(ops, op)
	}
	sort.Strings(ops)
	for _, op := range ops {
		hist := r.durations[op]
		for index, bound := range buckets {
			fmt.Fprintf(&out, "cloudiff_executor_request_duration_seconds_bucket{op=%q,le=%q} %d\n", op, formatBound(bound), hist.counts[index])
		}
		fmt.Fprintf(&out, "cloudiff_executor_request_duration_seconds_bucket{op=%q,le=\"+Inf\"} %d\n", op, hist.counts[len(buckets)])
		fmt.Fprintf(&out, "cloudiff_executor_request_duration_seconds_sum{op=%q} %g\n", op, hist.sum)
		fmt.Fprintf(&out, "cloudiff_executor_request_duration_seconds_count{op=%q} %d\n", op, hist.total)
	}
	out.WriteString("# HELP cloudiff_executor_inflight In-flight HTTP requests.\n")
	out.WriteString("# TYPE cloudiff_executor_inflight gauge\n")
	fmt.Fprintf(&out, "cloudiff_executor_inflight %d\n", r.inflight)
	out.WriteString("# HELP cloudiff_executor_idempotent_replays_total Replays answered from persisted state.\n")
	out.WriteString("# TYPE cloudiff_executor_idempotent_replays_total counter\n")
	fmt.Fprintf(&out, "cloudiff_executor_idempotent_replays_total %d\n", r.replays)
	out.WriteString("# HELP cloudiff_executor_process_operations_total Executor operations started.\n")
	out.WriteString("# TYPE cloudiff_executor_process_operations_total counter\n")
	processKeys := make([]string, 0, len(r.processOps))
	for key := range r.processOps {
		processKeys = append(processKeys, key)
	}
	sort.Strings(processKeys)
	for _, key := range processKeys {
		fmt.Fprintf(&out, "cloudiff_executor_process_operations_total{op=%q} %d\n", key, r.processOps[key])
	}
	out.WriteString("# HELP cloudiff_executor_uptime_seconds Process uptime.\n")
	out.WriteString("# TYPE cloudiff_executor_uptime_seconds gauge\n")
	fmt.Fprintf(&out, "cloudiff_executor_uptime_seconds %g\n", time.Since(r.startedAt).Seconds())
	return out.String()
}

func formatBound(value float64) string {
	return strings.TrimSuffix(strings.TrimSuffix(fmt.Sprintf("%g", value), ".0"), ".")
}
