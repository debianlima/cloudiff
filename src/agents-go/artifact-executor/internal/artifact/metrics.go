package artifact

import (
	"fmt"
	"sort"
	"strings"
	"sync"
)

// Metrics holds the Prometheus counters exposed on /metrics.
type Metrics struct {
	mu          sync.Mutex
	requests    map[string]int64
	builds      map[string]int64
	buildSum    float64
	buildCount  int64
	buildActive int64
}

func NewMetrics() *Metrics {
	return &Metrics{requests: map[string]int64{}, builds: map[string]int64{}}
}

// ObserveRequest records one HTTP request.
func (m *Metrics) ObserveRequest(method, route string, status int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.requests[fmt.Sprintf("%s\x00%s\x00%d", method, route, status)]++
}

// ObserveBuild records a build outcome and its duration.
func (m *Metrics) ObserveBuild(status string, seconds float64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.builds[status]++
	m.buildSum += seconds
	m.buildCount++
}

// BuildStarted and BuildFinished track the in-flight gauge.
func (m *Metrics) BuildStarted() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.buildActive++
}

func (m *Metrics) BuildFinished() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.buildActive > 0 {
		m.buildActive--
	}
}

// Render writes the Prometheus text exposition.
func (m *Metrics) Render(builder *strings.Builder) {
	m.mu.Lock()
	defer m.mu.Unlock()
	builder.WriteString("# HELP cloudiff_artifact_executor_requests_total HTTP requests handled.\n")
	builder.WriteString("# TYPE cloudiff_artifact_executor_requests_total counter\n")
	keys := make([]string, 0, len(m.requests))
	for key := range m.requests {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		parts := strings.Split(key, "\x00")
		fmt.Fprintf(builder, "cloudiff_artifact_executor_requests_total{method=%q,route=%q,code=%q} %d\n", parts[0], parts[1], parts[2], m.requests[key])
	}
	builder.WriteString("# HELP cloudiff_artifact_executor_builds_total Artifact builds by outcome.\n")
	builder.WriteString("# TYPE cloudiff_artifact_executor_builds_total counter\n")
	statuses := make([]string, 0, len(m.builds))
	for status := range m.builds {
		statuses = append(statuses, status)
	}
	sort.Strings(statuses)
	for _, status := range statuses {
		fmt.Fprintf(builder, "cloudiff_artifact_executor_builds_total{result=%q} %d\n", status, m.builds[status])
	}
	builder.WriteString("# HELP cloudiff_artifact_executor_build_seconds_sum Total build seconds.\n")
	builder.WriteString("# TYPE cloudiff_artifact_executor_build_seconds_sum counter\n")
	fmt.Fprintf(builder, "cloudiff_artifact_executor_build_seconds_sum %g\n", m.buildSum)
	builder.WriteString("# HELP cloudiff_artifact_executor_build_seconds_count Completed builds.\n")
	builder.WriteString("# TYPE cloudiff_artifact_executor_build_seconds_count counter\n")
	fmt.Fprintf(builder, "cloudiff_artifact_executor_build_seconds_count %d\n", m.buildCount)
	builder.WriteString("# HELP cloudiff_artifact_executor_builds_inflight Builds currently running.\n")
	builder.WriteString("# TYPE cloudiff_artifact_executor_builds_inflight gauge\n")
	fmt.Fprintf(builder, "cloudiff_artifact_executor_builds_inflight %d\n", m.buildActive)
}
