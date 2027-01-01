package shadow

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func appendSamples(t *testing.T, path string, start time.Time, count int, step time.Duration, mutate func(i int, sample *Sample)) {
	t.Helper()
	ledger, err := OpenLedger(path)
	if err != nil {
		t.Fatalf("open ledger: %v", err)
	}
	for i := 0; i < count; i++ {
		sample := Sample{
			At:               start.Add(time.Duration(i) * step),
			RunID:            "run-test",
			Pass:             true,
			CandidateVersion: "0.1.0",
			DockerAPIVersion: "1.52",
			Checks:           []Check{{Name: "probe", Pass: true}},
		}
		if mutate != nil {
			mutate(i, &sample)
		}
		if err := ledger.Append(sample); err != nil {
			t.Fatalf("append %d: %v", i, err)
		}
	}
}

func TestLedgerHashChainAndTamperDetection(t *testing.T) {
	path := filepath.Join(t.TempDir(), "shadow.jsonl")
	start := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	appendSamples(t, path, start, 3, time.Minute, nil)

	samples, err := ReadLedger(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if len(samples) != 3 {
		t.Fatalf("samples = %d", len(samples))
	}
	if samples[1].PrevHash != samples[0].Hash || samples[2].PrevHash != samples[1].Hash {
		t.Fatal("hash chain not linked")
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
	lines[1] = strings.Replace(lines[1], `"pass":true`, `"pass":false`, 1)
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadLedger(path); err == nil || !strings.Contains(err.Error(), "invalid hash") {
		t.Fatalf("tampered ledger error = %v", err)
	}
}

func TestOpenLedgerTruncatesTornTail(t *testing.T) {
	path := filepath.Join(t.TempDir(), "shadow.jsonl")
	start := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	appendSamples(t, path, start, 2, time.Minute, nil)

	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString(`{"seq":3,"at":"2026-12-14T00:02:00Z"`); err != nil {
		t.Fatal(err)
	}
	file.Close()

	ledger, err := OpenLedger(path)
	if err != nil {
		t.Fatalf("open after torn write: %v", err)
	}
	if ledger.seq != 2 {
		t.Errorf("seq = %d, want 2", ledger.seq)
	}
	samples, err := ReadLedger(path)
	if err != nil || len(samples) != 2 {
		t.Fatalf("samples=%d err=%v", len(samples), err)
	}
}

func TestGateAcceptsTwentyFourHours(t *testing.T) {
	path := filepath.Join(t.TempDir(), "shadow.jsonl")
	start := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	const step = 5 * time.Minute
	const count = 24*12 + 1 // 289 samples = 0..24h inclusive
	appendSamples(t, path, start, count, step, nil)

	report, err := Verify(path, GateOptions{
		MinDuration:             24 * time.Hour,
		MaxGap:                  step,
		MinSamples:              0,
		ExpectedVersion:         "0.1.0",
		RequireDockerAPIVersion: "1.43",
		Now:                     start.Add(24 * time.Hour),
	})
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if !report.OK {
		t.Fatalf("report not OK: %v", report.Reasons)
	}
	if report.Samples != count {
		t.Errorf("samples = %d", report.Samples)
	}
	if report.SpanSeconds != (24 * time.Hour).Seconds() {
		t.Errorf("span = %.0f", report.SpanSeconds)
	}
	if report.MaxGapSeconds != step.Seconds() {
		t.Errorf("max gap = %.0f", report.MaxGapSeconds)
	}
}

func TestGateRejects(t *testing.T) {
	start := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	const step = 5 * time.Minute
	const count = 24*12 + 1

	cases := []struct {
		name   string
		mutate func(i int, sample *Sample)
		now    time.Time
		want   string
	}{
		{
			name: "failing sample",
			mutate: func(i int, sample *Sample) {
				if i == 100 {
					sample.Pass = false
				}
			},
			now:  start.Add(24 * time.Hour),
			want: "failing samples",
		},
		{
			name: "gap",
			mutate: func(i int, sample *Sample) {
				if i >= 100 {
					sample.At = sample.At.Add(10 * time.Minute)
				}
			},
			now:  start.Add(24*time.Hour + 10*time.Minute),
			want: "exceeds",
		},
		{
			name: "short span",
			mutate: func(i int, sample *Sample) {
				if i >= 200 {
					sample.At = start.Add(23 * time.Hour)
				}
			},
			now:  start.Add(23 * time.Hour),
			want: "span",
		},
		{
			name:   "stale",
			mutate: nil,
			now:    start.Add(25 * time.Hour),
			want:   "old",
		},
		{
			name: "version mismatch",
			mutate: func(i int, sample *Sample) {
				if i == 5 {
					sample.CandidateVersion = "0.0.9"
				}
			},
			now:  start.Add(24 * time.Hour),
			want: "candidate version",
		},
		{
			name:   "old docker api",
			mutate: func(i int, sample *Sample) { sample.DockerAPIVersion = "1.40" },
			now:    start.Add(24 * time.Hour),
			want:   "Docker API",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "shadow.jsonl")
			appendSamples(t, path, start, count, step, tc.mutate)
			report, err := Verify(path, GateOptions{
				MinDuration:             24 * time.Hour,
				MaxGap:                  step,
				ExpectedVersion:         "0.1.0",
				RequireDockerAPIVersion: "1.43",
				Now:                     tc.now,
			})
			if err != nil {
				t.Fatalf("verify: %v", err)
			}
			if report.OK {
				t.Fatal("gate passed but should have failed")
			}
			found := false
			for _, reason := range report.Reasons {
				if strings.Contains(reason, tc.want) {
					found = true
				}
			}
			if !found {
				t.Errorf("reasons %v do not mention %q", report.Reasons, tc.want)
			}
		})
	}
}

func TestGateRejectsEmptyLedger(t *testing.T) {
	path := filepath.Join(t.TempDir(), "empty.jsonl")
	report, err := Verify(path, GateOptions{
		MinDuration: 24 * time.Hour,
		MaxGap:      5 * time.Minute,
		Now:         time.Now(),
	})
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if report.OK {
		t.Fatal("empty ledger must not pass")
	}
}

func TestVersionAtLeast(t *testing.T) {
	cases := []struct {
		have, want string
		ok         bool
	}{
		{"1.52", "1.43", true},
		{"1.43", "1.43", true},
		{"1.42", "1.43", false},
		{"1.43.0", "1.43", true},
		{"2", "1.99", true},
		{"", "1.43", false},
		{"abc", "1.43", false},
	}
	for _, tc := range cases {
		if got := versionAtLeast(tc.have, tc.want); got != tc.ok {
			t.Errorf("versionAtLeast(%q,%q)=%v want %v", tc.have, tc.want, got, tc.ok)
		}
	}
}
