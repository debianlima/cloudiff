package obs

import (
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// HistogramBuckets are tuned for agent request latency and external calls.
var HistogramBuckets = []float64{
	0.001, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5,
	1, 2.5, 5, 10, 30, 60, 120, 300, 600, 1200,
}

type metricType string

const (
	typeCounter   metricType = "counter"
	typeGauge     metricType = "gauge"
	typeHistogram metricType = "histogram"
)

type metricDef struct {
	name string
	help string
	typ  metricType
}

type histogram struct {
	counts []uint64
	sum    float64
	count  uint64
}

// Metrics is a small Prometheus-compatible registry. It is intentionally
// dependency-free and safe for concurrent use.
type Metrics struct {
	mu       sync.Mutex
	defs     map[string]metricDef
	order    []string
	counters map[string]float64
	gauges   map[string]float64
	hists    map[string]*histogram
	start    time.Time
}

// NewMetrics creates the registry with the agent's metric definitions.
func NewMetrics() *Metrics {
	m := &Metrics{
		defs:     map[string]metricDef{},
		counters: map[string]float64{},
		gauges:   map[string]float64{},
		hists:    map[string]*histogram{},
		start:    time.Now(),
	}
	m.define("cloudif_komodo_agent_build_info", "Build and contract identity.", typeGauge)
	m.define("cloudif_komodo_agent_start_time_seconds", "Unix start time of the agent process.", typeGauge)
	m.define("cloudif_komodo_agent_config_warnings", "Number of non-fatal configuration warnings.", typeGauge)
	m.define("cloudif_komodo_agent_http_requests_total", "HTTP requests handled, by route, method and status.", typeCounter)
	m.define("cloudif_komodo_agent_http_request_duration_seconds", "HTTP request duration.", typeHistogram)
	m.define("cloudif_komodo_agent_http_inflight_requests", "HTTP requests currently being served.", typeGauge)
	m.define("cloudif_komodo_agent_not_implemented_total", "Requests that hit a route without a Go implementation.", typeCounter)
	m.define("cloudif_komodo_agent_auth_failures_total", "Rejected authentication attempts.", typeCounter)
	m.define("cloudif_komodo_agent_komodo_calls_total", "Komodo core calls by kind, operation and result.", typeCounter)
	m.define("cloudif_komodo_agent_komodo_call_duration_seconds", "Komodo core call duration.", typeHistogram)
	m.define("cloudif_komodo_agent_forgejo_requests_total", "Forgejo API requests by operation and result.", typeCounter)
	m.define("cloudif_komodo_agent_executor_proxy_total", "Executor proxy requests by downstream route and status.", typeCounter)
	m.define("cloudif_komodo_agent_state_operations_total", "State store operations by operation and result.", typeCounter)
	m.define("cloudif_komodo_agent_ready", "Readiness of each component (1 ready, 0 not ready).", typeGauge)
	m.SetGauge("cloudif_komodo_agent_start_time_seconds", nil, float64(m.start.Unix()))
	return m
}

func (m *Metrics) define(name, help string, typ metricType) {
	if _, exists := m.defs[name]; exists {
		return
	}
	m.defs[name] = metricDef{name: name, help: help, typ: typ}
	m.order = append(m.order, name)
}

// SetBuildInfo publishes the build identity gauge.
func (m *Metrics) SetBuildInfo(version, contract, goVersion string) {
	m.SetGauge("cloudif_komodo_agent_build_info", map[string]string{
		"version":    version,
		"contract":   contract,
		"go_version": goVersion,
	}, 1)
}

// Inc increments a counter by one.
func (m *Metrics) Inc(name string, labels map[string]string) { m.Add(name, labels, 1) }

// Add adds delta to a counter, or adjusts a gauge when the metric is defined as
// a gauge (for example the in-flight request count).
func (m *Metrics) Add(name string, labels map[string]string, delta float64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := seriesKey(name, labels)
	if def, ok := m.defs[name]; ok && def.typ == typeGauge {
		m.gauges[key] += delta
		return
	}
	m.counters[key] += delta
}

// SetGauge sets a gauge value.
func (m *Metrics) SetGauge(name string, labels map[string]string, value float64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.gauges[seriesKey(name, labels)] = value
}

// Observe records a histogram observation in seconds.
func (m *Metrics) Observe(name string, labels map[string]string, seconds float64) {
	key := seriesKey(name, labels)
	m.mu.Lock()
	defer m.mu.Unlock()
	h := m.hists[key]
	if h == nil {
		h = &histogram{counts: make([]uint64, len(HistogramBuckets))}
		m.hists[key] = h
	}
	h.sum += seconds
	h.count++
	for i, b := range HistogramBuckets {
		if seconds <= b {
			h.counts[i]++
		}
	}
}

// Handler serves the registry in Prometheus text exposition format.
func (m *Metrics) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write([]byte(m.Render()))
	})
}

// Render produces the text exposition.
func (m *Metrics) Render() string {
	m.mu.Lock()
	defer m.mu.Unlock()

	var b strings.Builder
	type grouped struct {
		def      metricDef
		counters []string
		gauges   []string
		hists    []string
	}
	groups := map[string]*grouped{}
	for _, name := range m.order {
		groups[name] = &grouped{def: m.defs[name]}
	}
	for key := range m.counters {
		name, _ := splitSeries(key)
		if g := groups[name]; g != nil {
			g.counters = append(g.counters, key)
		}
	}
	for key := range m.gauges {
		name, _ := splitSeries(key)
		if g := groups[name]; g != nil {
			g.gauges = append(g.gauges, key)
		}
	}
	for key := range m.hists {
		name, _ := splitSeries(key)
		if g := groups[name]; g != nil {
			g.hists = append(g.hists, key)
		}
	}
	for _, name := range m.order {
		g := groups[name]
		sort.Strings(g.counters)
		sort.Strings(g.gauges)
		sort.Strings(g.hists)
		fmt.Fprintf(&b, "# HELP %s %s\n# TYPE %s %s\n", name, g.def.help, name, g.def.typ)
		switch g.def.typ {
		case typeCounter:
			for _, key := range g.counters {
				fmt.Fprintf(&b, "%s %s\n", key, formatFloat(m.counters[key]))
			}
		case typeGauge:
			for _, key := range g.gauges {
				fmt.Fprintf(&b, "%s %s\n", key, formatFloat(m.gauges[key]))
			}
		case typeHistogram:
			for _, key := range g.hists {
				h := m.hists[key]
				name, labels := splitSeries(key)
				for i, bucket := range HistogramBuckets {
					fmt.Fprintf(&b, "%s_bucket%s %d\n", name, mergeLabels(labels, "le", formatFloat(bucket)), h.counts[i])
				}
				fmt.Fprintf(&b, "%s_bucket%s %d\n", name, mergeLabels(labels, "le", "+Inf"), h.count)
				fmt.Fprintf(&b, "%s_sum%s %s\n", name, labels, formatFloat(h.sum))
				fmt.Fprintf(&b, "%s_count%s %d\n", name, labels, h.count)
			}
		}
	}
	return b.String()
}

func seriesKey(name string, labels map[string]string) string {
	if len(labels) == 0 {
		return name
	}
	keys := make([]string, 0, len(labels))
	for k := range labels {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteString(name)
	b.WriteByte('{')
	for i, k := range keys {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(k)
		b.WriteString(`="`)
		b.WriteString(escapeLabel(labels[k]))
		b.WriteByte('"')
	}
	b.WriteByte('}')
	return b.String()
}

func splitSeries(key string) (string, string) {
	if i := strings.IndexByte(key, '{'); i >= 0 {
		return key[:i], key[i:]
	}
	return key, ""
}

func mergeLabels(existing, name, value string) string {
	if existing == "" {
		return "{" + name + `="` + escapeLabel(value) + `"}`
	}
	return strings.TrimSuffix(existing, "}") + "," + name + `="` + escapeLabel(value) + `"}`
}

func escapeLabel(v string) string {
	v = strings.ReplaceAll(v, `\`, `\\`)
	v = strings.ReplaceAll(v, "\n", `\n`)
	v = strings.ReplaceAll(v, `"`, `\"`)
	return v
}

func formatFloat(v float64) string {
	return strconv.FormatFloat(v, 'f', -1, 64)
}
