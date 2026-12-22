package artifact

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestScannerImagesRequirePinnedDigest(t *testing.T) {
	options := testOptions(t)
	path := filepath.Join(t.TempDir(), "images.env")
	if err := os.WriteFile(path, []byte("SYFT_IMAGE=anchore/syft:latest\nTRIVY_IMAGE=aquasec/trivy:latest\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	options.ScanEnvFile = path
	engine, err := NewEngine(options, Dependencies{})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if _, _, err := engine.scannerImages(); err == nil || !strings.Contains(err.Error(), "scanner_images_not_pinned") {
		t.Fatalf("unpinned scanner env accepted: %v", err)
	}
}

func TestScanImageRunsHardenedScannerContainers(t *testing.T) {
	options := testOptions(t)
	options.ScanEnvFile = ""
	runner := &fakeRunner{fn: func(argv []string) (Result, error) {
		joined := strings.Join(argv, " ")
		if strings.Contains(joined, "cyclonedx-json") {
			return Result{ExitCode: 0, Stdout: []byte(cleanSBOM)}, nil
		}
		return Result{ExitCode: 0, Stdout: []byte(cleanScan)}, nil
	}}
	engine, err := NewEngine(options, Dependencies{Runner: runner})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if _, err := engine.scanImage(context.Background(), "example/app:tag", t.TempDir(), "application"); err != nil {
		t.Fatalf("scanImage: %v", err)
	}
	calls := runner.recorded()
	if len(calls) != 2 {
		t.Fatalf("scanner calls: %d", len(calls))
	}
	for _, call := range calls {
		joined := strings.Join(call, " ")
		for _, marker := range []string{
			"--network none", "--cap-drop ALL", "--security-opt no-new-privileges",
			"--pids-limit", "--tmpfs /tmp:", "/var/run/docker.sock:/var/run/docker.sock:ro",
		} {
			if !strings.Contains(joined, marker) {
				t.Fatalf("scanner argv missing %q: %s", marker, joined)
			}
		}
	}
}
