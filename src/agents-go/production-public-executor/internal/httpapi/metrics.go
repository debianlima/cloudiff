package httpapi

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Metrics is a dependency-free Prometheus exposition. Cardinality is bounded:
// route, method and status are fixed sets, and error results are classes.
type Metrics struct {
	mu        sync.Mutex
	requests  map[requestKey]uint64
	deploy    map[string]uint64
	rollback  map[string]uint64
	durations map[string]*durationStat
	ready     bool
	version   string
	goVersion string
}

type requestKey struct {
	Method string
	Route  string
	Status int
}

type durationStat struct {
	Count uint64
	Sum   float64
}

// NewMetrics builds an empty registry.
func NewMetrics(version, goVersion string) *Metrics {
	return &Metrics{
		requests:  map[requestKey]uint64{},
		deploy:    map[string]uint64{},
		rollback:  map[string]uint64{},
		durations: map[string]*durationStat{},
		version:   version,
		goVersion: goVersion,
	}
}

// ObserveRequest records one HTTP response.
func (m *Metrics) ObserveRequest(method, route string, status int) {
	m.mu.Lock()
	m.requests[requestKey{Method: method, Route: route, Status: status}]++
	m.mu.Unlock()
}

// ObserveDeploy records a deploy outcome (active, idempotent,
// validation_error, error).
func (m *Metrics) ObserveDeploy(result string, d time.Duration) {
	m.mu.Lock()
	m.deploy[result]++
	m.observeDurationLocked("deploy", d)
	m.mu.Unlock()
}

// ObserveRollback records a rollback outcome.
func (m *Metrics) ObserveRollback(result string, d time.Duration) {
	m.mu.Lock()
	m.rollback[result]++
	m.observeDurationLocked("rollback", d)
	m.mu.Unlock()
}

func (m *Metrics) observeDurationLocked(op string, d time.Duration) {
	stat := m.durations[op]
	if stat == nil {
		stat = &durationStat{}
		m.durations[op] = stat
	}
	stat.Count++
	stat.Sum += d.Seconds()
}

// SetReady updates the readiness gauge.
func (m *Metrics) SetReady(ready bool) {
	m.mu.Lock()
	m.ready = ready
	m.mu.Unlock()
}

// Render returns the Prometheus text exposition.
func (m *Metrics) Render() string {
	m.mu.Lock()
	defer m.mu.Unlock()

	var b strings.Builder
	b.WriteString("# HELP cloudiff_production_public_requests_total HTTP requests by route, method and status.\n")
	b.WriteString("# TYPE cloudiff_production_public_requests_total counter\n")
	keys := make([]requestKey, 0, len(m.requests))
	for k := range m.requests {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].Route != keys[j].Route {
			return keys[i].Route < keys[j].Route
		}
		if keys[i].Method != keys[j].Method {
			return keys[i].Method < keys[j].Method
		}
		return keys[i].Status < keys[j].Status
	})
	for _, k := range keys {
		fmt.Fprintf(&b, "cloudiff_production_public_requests_total{method=%q,route=%q,status=%q} %d\n",
			k.Method, k.Route, strconv.Itoa(k.Status), m.requests[k])
	}

	writeCounterMap(&b, "cloudiff_production_public_deploy_total", "Deploy attempts by result.", m.deploy)
	writeCounterMap(&b, "cloudiff_production_public_rollback_total", "Rollback attempts by result.", m.rollback)

	b.WriteString("# HELP cloudiff_production_public_operation_duration_seconds Operation duration.\n")
	b.WriteString("# TYPE cloudiff_production_public_operation_duration_seconds summary\n")
	for _, op := range sortedStatKeys(m.durations) {
		stat := m.durations[op]
		fmt.Fprintf(&b, "cloudiff_production_public_operation_duration_seconds_sum{operation=%q} %s\n", op, formatFloat(stat.Sum))
		fmt.Fprintf(&b, "cloudiff_production_public_operation_duration_seconds_count{operation=%q} %d\n", op, stat.Count)
	}

	b.WriteString("# HELP cloudiff_production_public_ready Whether the executor is ready to serve traffic.\n")
	b.WriteString("# TYPE cloudiff_production_public_ready gauge\n")
	if m.ready {
		b.WriteString("cloudiff_production_public_ready 1\n")
	} else {
		b.WriteString("cloudiff_production_public_ready 0\n")
	}

	b.WriteString("# HELP cloudiff_production_public_build_info Build metadata.\n")
	b.WriteString("# TYPE cloudiff_production_public_build_info gauge\n")
	fmt.Fprintf(&b, "cloudiff_production_public_build_info{version=%q,go_version=%q} 1\n", m.version, m.goVersion)
	return b.String()
}

func writeCounterMap(b *strings.Builder, name, help string, values map[string]uint64) {
	fmt.Fprintf(b, "# HELP %s %s\n", name, help)
	fmt.Fprintf(b, "# TYPE %s counter\n", name)
	keys := make([]string, 0, len(values))
	for k := range values {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Fprintf(b, "%s{result=%q} %d\n", name, k, values[k])
	}
}

func sortedStatKeys(m map[string]*durationStat) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func formatFloat(v float64) string {
	return strconv.FormatFloat(v, 'f', 6, 64)
}
