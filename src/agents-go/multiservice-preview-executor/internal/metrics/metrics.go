// Package metrics renders the Prometheus text surface of the executor.
// It is intentionally dependency-free and bounded: labels are operation and
// HTTP status only, never preview IDs, project slugs or tokens.
package metrics

import (
	"fmt"
	"io"
	"runtime"
	"sort"
	"strconv"
	"sync"
	"time"
)

var buckets = []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 120}

type requestKey struct {
	op   string
	code int
}

type histogram struct {
	counts []uint64
	sum    float64
	count  uint64
}

// Registry holds counters, gauges and histograms for one process.
type Registry struct {
	mu                sync.Mutex
	requests          map[requestKey]uint64
	durations         map[string]*histogram
	inflight          map[string]int
	idempotent        uint64
	capacityRejected  uint64
	unsupportedFields map[string]uint64
	unsupportedRoutes map[string]uint64
	previewCounts     func() map[string]int
	version           string
}

// New creates a registry. previewCounts is scraped for the previews gauge.
func New(version string, previewCounts func() map[string]int) *Registry {
	return &Registry{
		requests:          map[requestKey]uint64{},
		durations:         map[string]*histogram{},
		inflight:          map[string]int{},
		unsupportedFields: map[string]uint64{},
		unsupportedRoutes: map[string]uint64{},
		previewCounts:     previewCounts,
		version:           version,
	}
}

// InflightInc increments the in-flight gauge for op.
func (r *Registry) InflightInc(op string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.inflight[op]++
}

// InflightDec decrements the in-flight gauge for op.
func (r *Registry) InflightDec(op string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.inflight[op] > 0 {
		r.inflight[op]--
	}
}

// Observe records one completed request.
func (r *Registry) Observe(op string, code int, took time.Duration) {
	seconds := took.Seconds()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.requests[requestKey{op: op, code: code}]++
	hist, ok := r.durations[op]
	if !ok {
		hist = &histogram{counts: make([]uint64, len(buckets))}
		r.durations[op] = hist
	}
	hist.sum += seconds
	hist.count++
	for i, upper := range buckets {
		if seconds <= upper {
			hist.counts[i]++
		}
	}
}

// IdempotentReplay counts a create answered from stored state.
func (r *Registry) IdempotentReplay() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.idempotent++
}

// CapacityRejected counts creates refused by the concurrency semaphore.
func (r *Registry) CapacityRejected() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.capacityRejected++
}

// UnsupportedField counts one create payload that carried a contract extension
// this build does not implement (see preview.UnsupportedExtensions). The label
// is the field name, never a value, a preview id or a slug.
func (r *Registry) UnsupportedField(field string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.unsupportedFields[field]++
}

// UnsupportedRoute counts one request to a route that only the host release
// (u47) implements (see preview.UnsupportedRoute). The label is a constant
// route name from the documented list, never the raw request path.
func (r *Registry) UnsupportedRoute(route string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.unsupportedRoutes[route]++
}

// Render writes the Prometheus text exposition.
func (r *Registry) Render(w io.Writer) {
	r.mu.Lock()
	requests := make(map[requestKey]uint64, len(r.requests))
	for key, value := range r.requests {
		requests[key] = value
	}
	durations := make(map[string]histogram, len(r.durations))
	for op, hist := range r.durations {
		durations[op] = histogram{counts: append([]uint64(nil), hist.counts...), sum: hist.sum, count: hist.count}
	}
	inflight := make(map[string]int, len(r.inflight))
	for op, value := range r.inflight {
		inflight[op] = value
	}
	idempotent, rejected := r.idempotent, r.capacityRejected
	unsupported := make(map[string]uint64, len(r.unsupportedFields))
	for field, count := range r.unsupportedFields {
		unsupported[field] = count
	}
	unsupportedRoutes := make(map[string]uint64, len(r.unsupportedRoutes))
	for route, count := range r.unsupportedRoutes {
		unsupportedRoutes[route] = count
	}
	countsFn := r.previewCounts
	version := r.version
	r.mu.Unlock()

	keys := make([]requestKey, 0, len(requests))
	for key := range requests {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].op != keys[j].op {
			return keys[i].op < keys[j].op
		}
		return keys[i].code < keys[j].code
	})
	fmt.Fprintln(w, "# HELP cloudiff_executor_requests_total Completed HTTP requests by operation and status.")
	fmt.Fprintln(w, "# TYPE cloudiff_executor_requests_total counter")
	for _, key := range keys {
		fmt.Fprintf(w, "cloudiff_executor_requests_total{code=%q,op=%q} %d\n", strconv.Itoa(key.code), key.op, requests[key])
	}

	ops := make([]string, 0, len(durations))
	for op := range durations {
		ops = append(ops, op)
	}
	sort.Strings(ops)
	fmt.Fprintln(w, "# HELP cloudiff_executor_request_duration_seconds Request latency by operation.")
	fmt.Fprintln(w, "# TYPE cloudiff_executor_request_duration_seconds histogram")
	for _, op := range ops {
		hist := durations[op]
		for i, upper := range buckets {
			fmt.Fprintf(w, "cloudiff_executor_request_duration_seconds_bucket{le=%q,op=%q} %d\n", formatFloat(upper), op, hist.counts[i])
		}
		fmt.Fprintf(w, "cloudiff_executor_request_duration_seconds_bucket{le=\"+Inf\",op=%q} %d\n", op, hist.count)
		fmt.Fprintf(w, "cloudiff_executor_request_duration_seconds_sum{op=%q} %s\n", op, formatFloat(hist.sum))
		fmt.Fprintf(w, "cloudiff_executor_request_duration_seconds_count{op=%q} %d\n", op, hist.count)
	}

	gaugeOps := make([]string, 0, len(inflight))
	for op := range inflight {
		gaugeOps = append(gaugeOps, op)
	}
	sort.Strings(gaugeOps)
	fmt.Fprintln(w, "# HELP cloudiff_executor_inflight In-flight requests by operation.")
	fmt.Fprintln(w, "# TYPE cloudiff_executor_inflight gauge")
	for _, op := range gaugeOps {
		fmt.Fprintf(w, "cloudiff_executor_inflight{op=%q} %d\n", op, inflight[op])
	}

	fmt.Fprintln(w, "# HELP cloudiff_executor_idempotent_replays_total Create requests answered from stored state.")
	fmt.Fprintln(w, "# TYPE cloudiff_executor_idempotent_replays_total counter")
	fmt.Fprintf(w, "cloudiff_executor_idempotent_replays_total %d\n", idempotent)

	fmt.Fprintln(w, "# HELP cloudiff_executor_capacity_rejected_total Create requests refused by the concurrency semaphore.")
	fmt.Fprintln(w, "# TYPE cloudiff_executor_capacity_rejected_total counter")
	fmt.Fprintf(w, "cloudiff_executor_capacity_rejected_total %d\n", rejected)

	fmt.Fprintln(w, "# HELP cloudiff_executor_unsupported_payload_fields_total Create payloads carrying contract extensions this build does not implement.")
	fmt.Fprintln(w, "# TYPE cloudiff_executor_unsupported_payload_fields_total counter")
	fields := make([]string, 0, len(unsupported))
	for field := range unsupported {
		fields = append(fields, field)
	}
	sort.Strings(fields)
	for _, field := range fields {
		fmt.Fprintf(w, "cloudiff_executor_unsupported_payload_fields_total{field=%q} %d\n", field, unsupported[field])
	}

	fmt.Fprintln(w, "# HELP cloudiff_executor_unsupported_route_requests_total Requests to routes implemented only by the host release (u47).")
	fmt.Fprintln(w, "# TYPE cloudiff_executor_unsupported_route_requests_total counter")
	routes := make([]string, 0, len(unsupportedRoutes))
	for route := range unsupportedRoutes {
		routes = append(routes, route)
	}
	sort.Strings(routes)
	for _, route := range routes {
		fmt.Fprintf(w, "cloudiff_executor_unsupported_route_requests_total{route=%q} %d\n", route, unsupportedRoutes[route])
	}

	if countsFn != nil {
		fmt.Fprintln(w, "# HELP cloudiff_executor_previews Preview records by status.")
		fmt.Fprintln(w, "# TYPE cloudiff_executor_previews gauge")
		counts := countsFn()
		statuses := make([]string, 0, len(counts))
		for status := range counts {
			statuses = append(statuses, status)
		}
		sort.Strings(statuses)
		for _, status := range statuses {
			fmt.Fprintf(w, "cloudiff_executor_previews{status=%q} %d\n", status, counts[status])
		}
	}

	fmt.Fprintln(w, "# HELP cloudiff_build_info Executor build metadata.")
	fmt.Fprintln(w, "# TYPE cloudiff_build_info gauge")
	fmt.Fprintf(w, "cloudiff_build_info{go_version=%q,version=%q} 1\n", runtime.Version(), version)
}

func formatFloat(value float64) string {
	return strconv.FormatFloat(value, 'g', -1, 64)
}
