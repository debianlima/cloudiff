// Package metrics is a small, dependency-free Prometheus exposition.
//
// The Python executor exposes no metrics. The Go contract adds the minimal set
// described in forja-code.md §10.3 rule 7. Only fixed label sets are supported
// (op, code, outcome): no user input becomes a label value, which keeps the
// cardinality bounded by construction.
package metrics

import (
	"fmt"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// DefaultBuckets are the latency buckets, in seconds.
var DefaultBuckets = []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60}

type histogram struct {
	counts []uint64
	sum    float64
	total  uint64
}

func newHistogram() *histogram {
	return &histogram{counts: make([]uint64, len(DefaultBuckets))}
}

func (h *histogram) observe(seconds float64) {
	h.total++
	h.sum += seconds
	for i, b := range DefaultBuckets {
		if seconds <= b {
			// Non-cumulative: Render sums the buckets for the exposition.
			h.counts[i]++
			return
		}
	}
}

// Registry collects executor metrics.
type Registry struct {
	mu sync.Mutex

	requests   map[string]map[string]uint64 // op -> code -> count
	durations  map[string]*histogram        // op -> histogram
	inflight   map[string]int64             // op -> gauge
	idempotent uint64

	deploys   map[string]uint64 // outcome -> count
	rollbacks map[string]uint64 // outcome -> count

	version   string
	startTime time.Time
}

// New returns an empty registry.
func New(version string) *Registry {
	return &Registry{
		requests:  make(map[string]map[string]uint64),
		durations: make(map[string]*histogram),
		inflight:  make(map[string]int64),
		deploys:   make(map[string]uint64),
		rollbacks: make(map[string]uint64),
		version:   version,
		startTime: time.Now(),
	}
}

// IncRequest counts one handled request.
func (r *Registry) IncRequest(op, code string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	codes := r.requests[op]
	if codes == nil {
		codes = make(map[string]uint64)
		r.requests[op] = codes
	}
	codes[code]++
}

// ObserveDuration records a request latency.
func (r *Registry) ObserveDuration(op string, d time.Duration) {
	seconds := d.Seconds()
	r.mu.Lock()
	defer r.mu.Unlock()
	h := r.durations[op]
	if h == nil {
		h = newHistogram()
		r.durations[op] = h
	}
	h.observe(seconds)
}

// IncInflight increments the in-flight gauge for op.
func (r *Registry) IncInflight(op string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.inflight[op]++
}

// DecInflight decrements the in-flight gauge for op.
func (r *Registry) DecInflight(op string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.inflight[op] > 0 {
		r.inflight[op]--
	}
}

// IncIdempotentReplay counts a deploy answered from the ledger.
func (r *Registry) IncIdempotentReplay() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.idempotent++
}

// IncDeploy counts a deploy outcome.
func (r *Registry) IncDeploy(outcome string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.deploys[outcome]++
}

// IncRollback counts a rollback outcome.
func (r *Registry) IncRollback(outcome string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.rollbacks[outcome]++
}

// Render produces the Prometheus text exposition (format version 0.0.4).
func (r *Registry) Render() []byte {
	r.mu.Lock()
	requests := make(map[string]map[string]uint64, len(r.requests))
	for op, codes := range r.requests {
		cp := make(map[string]uint64, len(codes))
		for code, n := range codes {
			cp[code] = n
		}
		requests[op] = cp
	}
	durations := make(map[string]histogram, len(r.durations))
	for op, h := range r.durations {
		cp := histogram{counts: append([]uint64(nil), h.counts...), sum: h.sum, total: h.total}
		durations[op] = cp
	}
	inflight := make(map[string]int64, len(r.inflight))
	for op, v := range r.inflight {
		inflight[op] = v
	}
	deploys := copyCounts(r.deploys)
	rollbacks := copyCounts(r.rollbacks)
	idempotent := r.idempotent
	version := r.version
	start := r.startTime
	r.mu.Unlock()

	var b strings.Builder
	ops := sortedKeys(requests)
	b.WriteString("# HELP cloudiff_executor_requests_total HTTP requests handled, by operation and status code.\n")
	b.WriteString("# TYPE cloudiff_executor_requests_total counter\n")
	for _, op := range ops {
		for _, code := range sortedKeys(requests[op]) {
			fmt.Fprintf(&b, "cloudiff_executor_requests_total{op=%q,code=%q} %d\n", op, code, requests[op][code])
		}
	}

	b.WriteString("# HELP cloudiff_executor_request_duration_seconds Request latency, by operation.\n")
	b.WriteString("# TYPE cloudiff_executor_request_duration_seconds histogram\n")
	for _, op := range sortedKeys(durations) {
		h := durations[op]
		var cumulative uint64
		for i, bound := range DefaultBuckets {
			cumulative += h.counts[i]
			fmt.Fprintf(&b, "cloudiff_executor_request_duration_seconds_bucket{op=%q,le=%q} %d\n",
				op, formatFloat(bound), cumulative)
		}
		fmt.Fprintf(&b, "cloudiff_executor_request_duration_seconds_bucket{op=%q,le=\"+Inf\"} %d\n", op, h.total)
		fmt.Fprintf(&b, "cloudiff_executor_request_duration_seconds_sum{op=%q} %s\n", op, formatFloat(h.sum))
		fmt.Fprintf(&b, "cloudiff_executor_request_duration_seconds_count{op=%q} %d\n", op, h.total)
	}

	b.WriteString("# HELP cloudiff_executor_inflight Requests currently being handled.\n")
	b.WriteString("# TYPE cloudiff_executor_inflight gauge\n")
	for _, op := range sortedKeys(inflight) {
		fmt.Fprintf(&b, "cloudiff_executor_inflight{op=%q} %d\n", op, inflight[op])
	}

	b.WriteString("# HELP cloudiff_executor_idempotent_replays_total Deploys answered from the release ledger.\n")
	b.WriteString("# TYPE cloudiff_executor_idempotent_replays_total counter\n")
	fmt.Fprintf(&b, "cloudiff_executor_idempotent_replays_total %d\n", idempotent)

	b.WriteString("# HELP cloudiff_executor_deploys_total Canary deploys by outcome.\n")
	b.WriteString("# TYPE cloudiff_executor_deploys_total counter\n")
	for _, outcome := range sortedKeys(deploys) {
		fmt.Fprintf(&b, "cloudiff_executor_deploys_total{outcome=%q} %d\n", outcome, deploys[outcome])
	}

	b.WriteString("# HELP cloudiff_executor_rollbacks_total Canary rollbacks by outcome.\n")
	b.WriteString("# TYPE cloudiff_executor_rollbacks_total counter\n")
	for _, outcome := range sortedKeys(rollbacks) {
		fmt.Fprintf(&b, "cloudiff_executor_rollbacks_total{outcome=%q} %d\n", outcome, rollbacks[outcome])
	}

	b.WriteString("# HELP cloudiff_executor_info Build information.\n")
	b.WriteString("# TYPE cloudiff_executor_info gauge\n")
	fmt.Fprintf(&b, "cloudiff_executor_info{service=\"production-canary-executor\",version=%q} 1\n", version)

	b.WriteString("# HELP go_goroutines Number of goroutines that currently exist.\n")
	b.WriteString("# TYPE go_goroutines gauge\n")
	fmt.Fprintf(&b, "go_goroutines %d\n", runtime.NumGoroutine())

	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	b.WriteString("# HELP go_memstats_alloc_bytes Number of bytes allocated and still in use.\n")
	b.WriteString("# TYPE go_memstats_alloc_bytes gauge\n")
	fmt.Fprintf(&b, "go_memstats_alloc_bytes %d\n", mem.Alloc)

	b.WriteString("# HELP process_start_time_seconds Start time of the process since unix epoch in seconds.\n")
	b.WriteString("# TYPE process_start_time_seconds gauge\n")
	fmt.Fprintf(&b, "process_start_time_seconds %s\n", formatFloat(float64(start.UnixNano())/1e9))

	return []byte(b.String())
}

func copyCounts(in map[string]uint64) map[string]uint64 {
	out := make(map[string]uint64, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func formatFloat(v float64) string {
	return strconv.FormatFloat(v, 'g', -1, 64)
}
