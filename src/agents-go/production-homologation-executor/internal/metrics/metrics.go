// Package metrics exposes a small, dependency-free Prometheus registry with
// the series named in the CloudIFF REA contract (cloudif_jobs_total,
// cloudif_job_duration_seconds, cloudif_docker_ops_total, cloudif_build_info).
package metrics

import (
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type httpKey struct {
	Route string
	Code  int
}

type jobKey struct {
	Job    string
	Result string
}

type dockerKey struct {
	Op string
	OK bool
}

type duration struct {
	Sum   float64
	Count uint64
}

// Registry is safe for concurrent use.
type Registry struct {
	version string

	mu          sync.Mutex
	httpReqs    map[httpKey]uint64
	jobs        map[jobKey]uint64
	jobDuration map[jobKey]duration
	dockerOps   map[dockerKey]uint64
	releases    int
	started     time.Time
}

// New returns an empty registry. version is exposed as a label of
// cloudif_build_info.
func New(version string) *Registry {
	return &Registry{
		version:     version,
		httpReqs:    make(map[httpKey]uint64),
		jobs:        make(map[jobKey]uint64),
		jobDuration: make(map[jobKey]duration),
		dockerOps:   make(map[dockerKey]uint64),
		started:     time.Now(),
	}
}

// ObserveHTTP records one served request.
func (r *Registry) ObserveHTTP(route string, code int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.httpReqs[httpKey{Route: route, Code: code}]++
}

// ObserveJob records one deploy/rollback attempt and its duration.
func (r *Registry) ObserveJob(job, result string, d time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	key := jobKey{Job: job, Result: result}
	r.jobs[key]++
	stat := r.jobDuration[jobKey{Job: job}]
	stat.Sum += d.Seconds()
	stat.Count++
	r.jobDuration[jobKey{Job: job}] = stat
}

// ObserveDockerOp records one docker CLI invocation.
func (r *Registry) ObserveDockerOp(op string, ok bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.dockerOps[dockerKey{Op: op, OK: ok}]++
}

// SetReleases records the current number of releases in the state document.
func (r *Registry) SetReleases(n int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.releases = n
}

// WritePrometheus renders the registry in text exposition format 0.0.4,
// sorted so scrapes are stable.
func (r *Registry) WritePrometheus(w io.Writer) error {
	r.mu.Lock()
	httpReqs := make(map[httpKey]uint64, len(r.httpReqs))
	for k, v := range r.httpReqs {
		httpReqs[k] = v
	}
	jobs := make(map[jobKey]uint64, len(r.jobs))
	for k, v := range r.jobs {
		jobs[k] = v
	}
	durations := make(map[jobKey]duration, len(r.jobDuration))
	for k, v := range r.jobDuration {
		durations[k] = v
	}
	ops := make(map[dockerKey]uint64, len(r.dockerOps))
	for k, v := range r.dockerOps {
		ops[k] = v
	}
	releases := r.releases
	uptime := time.Since(r.started).Seconds()
	r.mu.Unlock()

	var b strings.Builder
	b.WriteString("# HELP cloudif_build_info Static build information for the executor.\n")
	b.WriteString("# TYPE cloudif_build_info gauge\n")
	fmt.Fprintf(&b, "cloudif_build_info{service=%q,version=%q} 1\n", "production-homologation-executor", r.version)
	b.WriteString("# HELP cloudif_uptime_seconds Process uptime.\n")
	b.WriteString("# TYPE cloudif_uptime_seconds gauge\n")
	fmt.Fprintf(&b, "cloudif_uptime_seconds %s\n", formatFloat(uptime))

	b.WriteString("# HELP cloudif_http_requests_total HTTP requests served, by route and status code.\n")
	b.WriteString("# TYPE cloudif_http_requests_total counter\n")
	httpKeys := make([]httpKey, 0, len(httpReqs))
	for k := range httpReqs {
		httpKeys = append(httpKeys, k)
	}
	sort.Slice(httpKeys, func(i, j int) bool {
		if httpKeys[i].Route != httpKeys[j].Route {
			return httpKeys[i].Route < httpKeys[j].Route
		}
		return httpKeys[i].Code < httpKeys[j].Code
	})
	for _, k := range httpKeys {
		fmt.Fprintf(&b, "cloudif_http_requests_total{route=%q,code=%q} %d\n", k.Route, strconv.Itoa(k.Code), httpReqs[k])
	}

	b.WriteString("# HELP cloudif_jobs_total Deploy/rollback attempts by result.\n")
	b.WriteString("# TYPE cloudif_jobs_total counter\n")
	jobKeys := make([]jobKey, 0, len(jobs))
	for k := range jobs {
		jobKeys = append(jobKeys, k)
	}
	sort.Slice(jobKeys, func(i, j int) bool {
		if jobKeys[i].Job != jobKeys[j].Job {
			return jobKeys[i].Job < jobKeys[j].Job
		}
		return jobKeys[i].Result < jobKeys[j].Result
	})
	for _, k := range jobKeys {
		fmt.Fprintf(&b, "cloudif_jobs_total{role=%q,job=%q,result=%q} %d\n", "homologation", k.Job, k.Result, jobs[k])
	}

	b.WriteString("# HELP cloudif_job_duration_seconds Wall-clock duration of deploy/rollback attempts.\n")
	b.WriteString("# TYPE cloudif_job_duration_seconds summary\n")
	durKeys := make([]jobKey, 0, len(durations))
	for k := range durations {
		durKeys = append(durKeys, k)
	}
	sort.Slice(durKeys, func(i, j int) bool { return durKeys[i].Job < durKeys[j].Job })
	for _, k := range durKeys {
		fmt.Fprintf(&b, "cloudif_job_duration_seconds_sum{role=%q,job=%q} %s\n", "homologation", k.Job, formatFloat(durations[k].Sum))
		fmt.Fprintf(&b, "cloudif_job_duration_seconds_count{role=%q,job=%q} %d\n", "homologation", k.Job, durations[k].Count)
	}

	b.WriteString("# HELP cloudif_docker_ops_total Docker CLI operations by outcome.\n")
	b.WriteString("# TYPE cloudif_docker_ops_total counter\n")
	opKeys := make([]dockerKey, 0, len(ops))
	for k := range ops {
		opKeys = append(opKeys, k)
	}
	sort.Slice(opKeys, func(i, j int) bool {
		if opKeys[i].Op != opKeys[j].Op {
			return opKeys[i].Op < opKeys[j].Op
		}
		return !opKeys[i].OK && opKeys[j].OK
	})
	for _, k := range opKeys {
		result := "ok"
		if !k.OK {
			result = "error"
		}
		fmt.Fprintf(&b, "cloudif_docker_ops_total{op=%q,result=%q} %d\n", k.Op, result, ops[k])
	}

	b.WriteString("# HELP cloudif_state_releases Number of releases in the persisted state.\n")
	b.WriteString("# TYPE cloudif_state_releases gauge\n")
	fmt.Fprintf(&b, "cloudif_state_releases %d\n", releases)

	_, err := io.WriteString(w, b.String())
	return err
}

// Handler returns the /metrics HTTP handler.
func (r *Registry) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		if err := r.WritePrometheus(w); err != nil {
			http.Error(w, "metrics unavailable", http.StatusInternalServerError)
		}
	})
}

func formatFloat(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }
