package shadow

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"
	"time"
)

// GateOptions are the acceptance thresholds for a shadow ledger.
type GateOptions struct {
	MinDuration             time.Duration
	MaxGap                  time.Duration
	MaxAge                  time.Duration
	MinSamples              int
	ExpectedVersion         string
	RequireDockerAPIVersion string
	Now                     time.Time
}

// GateReport is the machine-readable cutover evidence.
type GateReport struct {
	OK               bool     `json:"ok"`
	Ledger           string   `json:"ledger"`
	Samples          int      `json:"samples"`
	Failures         int      `json:"failures"`
	SpanSeconds      float64  `json:"span_seconds"`
	MaxGapSeconds    float64  `json:"max_gap_seconds"`
	AgeSeconds       float64  `json:"age_seconds"`
	RunID            string   `json:"run_id"`
	CandidateVersion string   `json:"candidate_version"`
	DockerAPIVersion string   `json:"docker_api_version"`
	Reasons          []string `json:"reasons,omitempty"`
}

// Verify checks a shadow ledger against the cutover gate. It returns a report
// and never treats a malformed ledger as a pass.
func Verify(path string, opts GateOptions) (GateReport, error) {
	report := GateReport{Ledger: path, OK: true}
	fail := func(format string, args ...any) {
		report.OK = false
		report.Reasons = append(report.Reasons, fmt.Sprintf(format, args...))
	}
	if opts.Now.IsZero() {
		opts.Now = time.Now().UTC()
	}
	if opts.MinDuration <= 0 {
		return report, fmt.Errorf("shadow: min-duration must be positive")
	}
	if opts.MaxGap <= 0 {
		return report, fmt.Errorf("shadow: max-gap must be positive")
	}
	if opts.MaxAge <= 0 {
		opts.MaxAge = opts.MaxGap
	}

	samples, err := ReadLedger(path)
	if err != nil {
		return report, err
	}
	if len(samples) == 0 {
		fail("ledger has no samples")
		return report, nil
	}
	report.Samples = len(samples)
	report.RunID = samples[0].RunID
	report.CandidateVersion = samples[len(samples)-1].CandidateVersion
	report.DockerAPIVersion = samples[len(samples)-1].DockerAPIVersion

	for i, sample := range samples {
		if sample.Seq != i+1 {
			fail("sample %d has seq %d", i+1, sample.Seq)
		}
		if sample.RunID != report.RunID {
			fail("sample %d has run_id %q, want %q", i+1, sample.RunID, report.RunID)
		}
		if !sample.Pass {
			report.Failures++
		}
		if opts.ExpectedVersion != "" && sample.CandidateVersion != opts.ExpectedVersion {
			fail("sample %d candidate version %q, want %q", i+1, sample.CandidateVersion, opts.ExpectedVersion)
		}
		if opts.RequireDockerAPIVersion != "" {
			if sample.DockerAPIVersion == "" {
				fail("sample %d has no Docker API version", i+1)
			} else if !versionAtLeast(sample.DockerAPIVersion, opts.RequireDockerAPIVersion) {
				fail("sample %d Docker API %s < %s", i+1, sample.DockerAPIVersion, opts.RequireDockerAPIVersion)
			}
		}
	}
	if report.Failures > 0 {
		fail("%d failing samples", report.Failures)
	}

	report.SpanSeconds = samples[len(samples)-1].At.Sub(samples[0].At).Seconds()
	if report.SpanSeconds < opts.MinDuration.Seconds() {
		fail("span %.0fs < required %.0fs", report.SpanSeconds, opts.MinDuration.Seconds())
	}
	for i := 1; i < len(samples); i++ {
		gap := samples[i].At.Sub(samples[i-1].At).Seconds()
		if gap > report.MaxGapSeconds {
			report.MaxGapSeconds = gap
		}
		if gap > opts.MaxGap.Seconds() {
			fail("gap %.0fs between samples %d and %d exceeds %.0fs", gap, i, i+1, opts.MaxGap.Seconds())
		}
	}
	if len(samples) == 1 {
		report.MaxGapSeconds = 0
	}

	report.AgeSeconds = opts.Now.Sub(samples[len(samples)-1].At).Seconds()
	if report.AgeSeconds > opts.MaxAge.Seconds() {
		fail("last sample is %.0fs old, maximum %.0fs", report.AgeSeconds, opts.MaxAge.Seconds())
	}
	if report.AgeSeconds < -opts.MaxGap.Seconds() {
		fail("last sample is %.0fs in the future", -report.AgeSeconds)
	}

	required := opts.MinSamples
	if required <= 0 {
		required = int(math.Ceil(opts.MinDuration.Seconds()/opts.MaxGap.Seconds())) - 1
		if required < 1 {
			required = 1
		}
	}
	if report.Samples < required {
		fail("only %d samples, need at least %d", report.Samples, required)
	}

	if len(report.Reasons) == 0 {
		report.Reasons = nil
	}
	return report, nil
}

// WriteGateReport writes the report as one JSON object plus a newline.
func WriteGateReport(path string, report GateReport) error {
	encoded, err := json.Marshal(report)
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(encoded, '\n'), 0o600)
}

func versionAtLeast(have, want string) bool {
	parse := func(value string) []int {
		parts := strings.Split(strings.TrimSpace(value), ".")
		out := make([]int, len(parts))
		for i, part := range parts {
			n, err := strconv.Atoi(part)
			if err != nil {
				return nil
			}
			out[i] = n
		}
		return out
	}
	a, b := parse(have), parse(want)
	if a == nil || b == nil {
		return false
	}
	for len(a) < len(b) {
		a = append(a, 0)
	}
	for len(b) < len(a) {
		b = append(b, 0)
	}
	for i := range a {
		if a[i] > b[i] {
			return true
		}
		if a[i] < b[i] {
			return false
		}
	}
	return true
}
