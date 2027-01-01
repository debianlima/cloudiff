// Package shadow runs the 24 h parity soak required before the preview
// executor cutover (MIGRATION.md §6). It drives the same requests against the
// legacy Python service and the Go candidate, compares status, headers, JSON
// shape/values and the Docker security envelope, and appends every cycle to a
// tamper-evident ledger. shadow-gate refuses a cutover unless the ledger
// proves an unbroken, all-green window of at least 24 hours.
package shadow

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"time"

	"cloudiff.local/agents/preview-executor/internal/preview"
)

// Target is one executor endpoint and its bearer token.
type Target struct {
	Name    string
	BaseURL string
	Token   string
}

// Config is the probe payload. The image and digest must exist on the Docker
// host and the image must be rootless, exactly as in a real preview.
type Config struct {
	ProjectSlug           string
	ArtifactImageID       string
	ImmutableSourceDigest string
	SourceCommit          string
	TTLSeconds            int64
	Network               string
}

// DockerFacts is the inspect surface the runner needs. *preview.DockerAPI
// implements it.
type DockerFacts interface {
	ContainerInspect(ctx context.Context, name string) (preview.ContainerFacts, error)
	Version(ctx context.Context) (string, error)
}

// Check is one assertion of a sample.
type Check struct {
	Name   string `json:"name"`
	Pass   bool   `json:"pass"`
	Detail string `json:"detail,omitempty"`
}

// Runner executes parity cycles and appends them to a Ledger.
type Runner struct {
	Legacy    Target
	Candidate Target
	Config    Config
	Interval  time.Duration
	Duration  time.Duration
	Cycles    int
	Ledger    *Ledger
	Client    *http.Client
	Docker    DockerFacts
	Logger    *slog.Logger
	Now       func() time.Time
	RunID     string
}

type response struct {
	Status int
	Header http.Header
	Body   []byte
}

type sideResult struct {
	Target    Target
	PreviewID string
	Commit    string
	Started   time.Time

	Health      response
	Create      response
	Replay      response
	Get         response
	Remove      response
	GetAfter    response
	RemoveAgain response
	Negatives   map[string]response
	Facts       *preview.ContainerFacts
	FactsErr    error
	RequestErr  error
}

// NewRunner validates the wiring and returns a runner. A nil Docker disables
// container inspection (wire parity only).
func NewRunner(legacy, candidate Target, cfg Config, ledger *Ledger, docker DockerFacts, logger *slog.Logger) (*Runner, error) {
	if strings.TrimSpace(legacy.BaseURL) == "" || strings.TrimSpace(candidate.BaseURL) == "" {
		return nil, errors.New("shadow: both -legacy and -candidate URLs are required")
	}
	if !preview.PreviewIDPattern.MatchString("prv_0123456789abcdef0123") {
		return nil, errors.New("shadow: preview id contract unavailable")
	}
	if cfg.ProjectSlug == "" || cfg.ArtifactImageID == "" || cfg.ImmutableSourceDigest == "" {
		return nil, errors.New("shadow: project, image and digest are required")
	}
	if cfg.TTLSeconds == 0 {
		cfg.TTLSeconds = preview.DefaultTTLSeconds
	}
	if logger == nil {
		logger = slog.Default()
	}
	if ledger == nil {
		return nil, errors.New("shadow: ledger is required")
	}
	runID := make([]byte, 8)
	if _, err := rand.Read(runID); err != nil {
		return nil, fmt.Errorf("shadow: run id: %w", err)
	}
	return &Runner{
		Legacy:    legacy,
		Candidate: candidate,
		Config:    cfg,
		Ledger:    ledger,
		Client: &http.Client{
			Timeout: 30 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
			Transport: http.DefaultTransport.(*http.Transport).Clone(),
		},
		Docker: docker,
		Logger: logger,
		Now:    time.Now,
		RunID:  hex.EncodeToString(runID),
	}, nil
}

// Run performs cycles until Duration elapses or Cycles is reached. A probe
// failure is recorded in the ledger and does not stop the soak; a ledger
// write failure does stop it, because the evidence would be incomplete.
func (r *Runner) Run(ctx context.Context) error {
	if r.Interval <= 0 {
		return errors.New("shadow: interval must be positive")
	}
	if r.Cycles <= 0 && r.Duration <= 0 {
		return errors.New("shadow: duration or cycles is required")
	}
	start := r.Now()
	deadline := start.Add(r.Duration)
	seq := 0
	for {
		seq++
		sample := r.probe(ctx, seq)
		if err := r.Ledger.Append(sample); err != nil {
			return err
		}
		r.Logger.Info("shadow sample",
			"seq", sample.Seq,
			"pass", sample.Pass,
			"checks", len(sample.Checks),
			"candidate_version", sample.CandidateVersion,
			"docker_api_version", sample.DockerAPIVersion,
		)
		if r.Cycles > 0 && seq >= r.Cycles {
			return nil
		}
		if r.Duration > 0 && !r.Now().Before(deadline) {
			return nil
		}
		wait := r.Interval
		if r.Duration > 0 {
			if remaining := time.Until(deadline); remaining < wait {
				wait = remaining
			}
		}
		if wait <= 0 {
			return nil
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func (r *Runner) probe(ctx context.Context, seq int) Sample {
	now := r.Now().UTC()
	sample := Sample{Seq: seq, At: now, RunID: r.RunID, Checks: []Check{}}

	legacyID := previewIDFor(r.RunID, seq, "legacy")
	candidateID := previewIDFor(r.RunID, seq, "candidate")
	legacy := r.probeSide(ctx, r.Legacy, legacyID)
	candidate := r.probeSide(ctx, r.Candidate, candidateID)
	candidateHealthz := r.do(ctx, r.Candidate, http.MethodGet, "/healthz", nil, nil)
	sample.CandidateVersion = versionFrom(candidateHealthz)
	sample.Checks = append(sample.Checks,
		Check{Name: "candidate.healthz", Pass: candidateHealthz.Status == 200 && sample.CandidateVersion != "",
			Detail: fmt.Sprintf("status=%d version=%q", candidateHealthz.Status, sample.CandidateVersion)})

	if r.Docker != nil {
		vctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		version, err := r.Docker.Version(vctx)
		cancel()
		if err != nil {
			sample.Checks = append(sample.Checks, Check{Name: "docker.version", Detail: err.Error()})
		} else {
			sample.DockerAPIVersion = version
			sample.Checks = append(sample.Checks, Check{Name: "docker.version", Pass: true, Detail: version})
		}
	} else {
		sample.Checks = append(sample.Checks, Check{Name: "docker.version", Pass: true, Detail: "not configured"})
	}

	sample.Checks = append(sample.Checks, compareHealth(legacy.Health, candidate.Health)...)
	sample.Checks = append(sample.Checks, compareSide(legacy, candidate, "legacy", "candidate")...)
	sample.Checks = append(sample.Checks, compareNegatives(legacy.Negatives, candidate.Negatives)...)

	if r.Docker != nil {
		sample.Checks = append(sample.Checks, r.compareFacts(ctx, legacy, candidate)...)
	} else {
		sample.Checks = append(sample.Checks, Check{Name: "docker.facts", Pass: true, Detail: "not configured"})
	}

	sample.Pass = true
	for _, check := range sample.Checks {
		if !check.Pass {
			sample.Pass = false
			break
		}
	}
	return sample
}

func (r *Runner) probeSide(ctx context.Context, target Target, id string) sideResult {
	result := sideResult{Target: target, PreviewID: id, Commit: r.Config.SourceCommit, Started: r.Now().UTC(), Negatives: map[string]response{}}

	result.Health = r.do(ctx, target, http.MethodGet, "/health", nil, nil)
	result.Create = r.create(ctx, target, id, r.Config.TTLSeconds, r.Config.SourceCommit)
	result.Replay = r.create(ctx, target, id, r.Config.TTLSeconds, r.Config.SourceCommit)
	result.Get = r.do(ctx, target, http.MethodGet, "/v1/previews/"+id, nil, nil)

	// Inspect while the container is running: remove deletes it.
	if r.Docker != nil {
		name := preview.ContainerName(id)
		cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		facts, err := r.Docker.ContainerInspect(cctx, name)
		cancel()
		if err != nil {
			result.FactsErr = err
		} else {
			result.Facts = &facts
		}
	}

	result.Remove = r.remove(ctx, target, id)
	result.GetAfter = r.do(ctx, target, http.MethodGet, "/v1/previews/"+id, nil, nil)
	result.RemoveAgain = r.remove(ctx, target, id)

	// Negative probes never create a container; they pin the error contract.
	for name, req := range r.negativeRequests(id) {
		result.Negatives[name] = r.do(ctx, target, req.method, req.path, req.body, req.headers)
	}

	if result.Health.Status == 0 && result.Create.Status == 0 {
		result.RequestErr = errors.New("shadow: target unreachable")
	}
	return result
}

type negativeRequest struct {
	method  string
	path    string
	body    []byte
	headers map[string]string
}

func (r *Runner) negativeRequests(id string) map[string]negativeRequest {
	base := `{"preview_id":"` + id + `","project_slug":"` + r.Config.ProjectSlug + `",`
	badTTL := []byte(base + `"ttl_seconds":10,"artifact_image_id":"` + r.Config.ArtifactImageID + `","immutable_source_digest":"` + r.Config.ImmutableSourceDigest + `"}`)
	badImage := []byte(base + `"ttl_seconds":3600,"artifact_image_id":"sha256:bad","immutable_source_digest":"` + r.Config.ImmutableSourceDigest + `"}`)
	badCommit := []byte(base + `"ttl_seconds":3600,"artifact_image_id":"` + r.Config.ArtifactImageID + `","immutable_source_digest":"` + r.Config.ImmutableSourceDigest + `"}`)
	unknown := unknownPreviewID(id)
	return map[string]negativeRequest{
		"malformed_id":      {http.MethodGet, "/v1/previews/prv_xyz", nil, nil},
		"unknown_preview":   {http.MethodGet, "/v1/previews/" + unknown, nil, nil},
		"ttl_not_allowed":   {http.MethodPost, "/v1/previews", badTTL, nil},
		"bad_image_id":      {http.MethodPost, "/v1/previews", badImage, nil},
		"bad_commit":        {http.MethodPost, "/v1/previews", badCommit, map[string]string{preview.SourceCommitHeader: "zzz"}},
		"unauthorized":      {http.MethodGet, "/v1/previews/" + id, nil, map[string]string{"Authorization": "Bearer wrong"}},
		"unknown_route":     {http.MethodPost, "/v1/unknown", []byte(`{}`), nil},
		"empty_create_body": {http.MethodPost, "/v1/previews", nil, nil},
		"remove_unknown":    {http.MethodPost, "/v1/previews/" + unknown + "/remove", []byte(`{}`), nil},
	}
}

func (r *Runner) create(ctx context.Context, target Target, id string, ttl int64, commit string) response {
	payload := map[string]any{
		"preview_id":              id,
		"project_slug":            r.Config.ProjectSlug,
		"ttl_seconds":             ttl,
		"artifact_image_id":       r.Config.ArtifactImageID,
		"immutable_source_digest": r.Config.ImmutableSourceDigest,
	}
	body, _ := json.Marshal(payload)
	var headers map[string]string
	if commit != "" {
		headers = map[string]string{preview.SourceCommitHeader: commit}
	}
	return r.do(ctx, target, http.MethodPost, "/v1/previews", body, headers)
}

func (r *Runner) remove(ctx context.Context, target Target, id string) response {
	return r.do(ctx, target, http.MethodPost, "/v1/previews/"+id+"/remove", []byte(`{}`), nil)
}

func (r *Runner) do(ctx context.Context, target Target, method, path string, body []byte, headers map[string]string) response {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(target.BaseURL, "/")+path, reader)
	if err != nil {
		return response{Status: -1}
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if target.Token != "" {
		req.Header.Set("Authorization", "Bearer "+target.Token)
	}
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	resp, err := r.Client.Do(req)
	if err != nil {
		return response{Status: -1, Body: []byte(err.Error())}
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return response{Status: resp.StatusCode, Header: resp.Header, Body: []byte(err.Error())}
	}
	return response{Status: resp.StatusCode, Header: resp.Header, Body: raw}
}

func previewIDFor(runID string, seq int, side string) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s:%d:%s", runID, seq, side)))
	return "prv_" + hex.EncodeToString(sum[:])[:20]
}

func unknownPreviewID(id string) string {
	sum := sha256.Sum256([]byte("unknown:" + id))
	return "prv_" + hex.EncodeToString(sum[:])[:20]
}

func versionFrom(health response) string {
	if health.Status != http.StatusOK {
		return ""
	}
	var payload struct {
		Version string `json:"version"`
	}
	if json.Unmarshal(health.Body, &payload) != nil {
		return ""
	}
	return payload.Version
}

// SortedNames is used by the gate summary and by tests.
func SortedNames(checks []Check) []string {
	out := make([]string, 0, len(checks))
	for _, check := range checks {
		out = append(out, check.Name)
	}
	sort.Strings(out)
	return out
}
