package sealed

import (
	"fmt"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// durationBuckets are the Prometheus histogram bounds, in seconds.
var durationBuckets = []float64{0.0005, 0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5}

type requestKey struct {
	route string
	code  string
}

// Metrics is a dependency-free Prometheus registry for a single-process
// sealed target. Cardinality is bounded: route and status code are labels,
// never the raw request path.
type Metrics struct {
	mu         sync.Mutex
	requests   map[requestKey]uint64
	stateReads map[StateSource]uint64
	buckets    []uint64
	sum        float64
	count      uint64
	start      time.Time
}

func newMetrics() *Metrics {
	return &Metrics{
		requests:   make(map[requestKey]uint64),
		stateReads: make(map[StateSource]uint64),
		buckets:    make([]uint64, len(durationBuckets)+1),
		start:      time.Now(),
	}
}

func (m *Metrics) observe(route string, status int, d time.Duration) {
	secs := d.Seconds()
	idx := len(durationBuckets) // +Inf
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

func (m *Metrics) recordStateRead(source StateSource) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.stateReads[source]++
}

// render returns the Prometheus text exposition. Keys are sorted so scrapes
// are byte-stable.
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
	sources := make([]string, 0, len(m.stateReads))
	for k := range m.stateReads {
		sources = append(sources, string(k))
	}
	sort.Strings(sources)
	reads := make([]uint64, len(sources))
	for i, k := range sources {
		reads[i] = m.stateReads[StateSource(k)]
	}
	buckets := append([]uint64(nil), m.buckets...)
	sum, count := m.sum, m.count
	uptime := time.Since(m.start).Seconds()
	m.mu.Unlock()

	var b strings.Builder
	b.Grow(2048)

	b.WriteString("# HELP cloudiff_sealed_target_request_duration_seconds Request latency in seconds.\n")
	b.WriteString("# TYPE cloudiff_sealed_target_request_duration_seconds histogram\n")
	var cumulative uint64
	for i, le := range durationBuckets {
		cumulative += buckets[i]
		fmt.Fprintf(&b, "cloudiff_sealed_target_request_duration_seconds_bucket{le=%q} %d\n",
			strconv.FormatFloat(le, 'g', -1, 64), cumulative)
	}
	cumulative += buckets[len(durationBuckets)]
	fmt.Fprintf(&b, "cloudiff_sealed_target_request_duration_seconds_bucket{le=\"+Inf\"} %d\n", cumulative)
	fmt.Fprintf(&b, "cloudiff_sealed_target_request_duration_seconds_sum %s\n", strconv.FormatFloat(sum, 'g', -1, 64))
	fmt.Fprintf(&b, "cloudiff_sealed_target_request_duration_seconds_count %d\n", count)

	b.WriteString("# HELP cloudiff_sealed_target_requests_total HTTP requests by route and status code.\n")
	b.WriteString("# TYPE cloudiff_sealed_target_requests_total counter\n")
	for i, k := range keys {
		fmt.Fprintf(&b, "cloudiff_sealed_target_requests_total{route=%q,code=%q} %d\n", k.route, k.code, requests[i])
	}

	b.WriteString("# HELP cloudiff_sealed_target_state_reads_total State document reads by source.\n")
	b.WriteString("# TYPE cloudiff_sealed_target_state_reads_total counter\n")
	for i, k := range sources {
		fmt.Fprintf(&b, "cloudiff_sealed_target_state_reads_total{source=%q} %d\n", k, reads[i])
	}

	b.WriteString("# HELP cloudiff_sealed_target_info Build information.\n")
	b.WriteString("# TYPE cloudiff_sealed_target_info gauge\n")
	fmt.Fprintf(&b, "cloudiff_sealed_target_info{version=%q,go_version=%q} 1\n", Version, runtime.Version())

	b.WriteString("# HELP cloudiff_sealed_target_uptime_seconds Process uptime in seconds.\n")
	b.WriteString("# TYPE cloudiff_sealed_target_uptime_seconds gauge\n")
	fmt.Fprintf(&b, "cloudiff_sealed_target_uptime_seconds %s\n", strconv.FormatFloat(uptime, 'f', 3, 64))

	return []byte(b.String())
}
