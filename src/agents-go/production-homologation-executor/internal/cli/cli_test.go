package cli

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"cloudiff.dev/agents/production-homologation-executor/internal/config"
)

type fakeLegacyRunner struct {
	releases []byte
	state    []byte
	err      error
}

func (f fakeLegacyRunner) QueryJSON(ctx context.Context, dbPath, query string) ([]byte, error) {
	if f.err != nil {
		return nil, f.err
	}
	if strings.Contains(query, "FROM releases") {
		return f.releases, nil
	}
	return f.state, nil
}

func legacyFixture() fakeLegacyRunner {
	return fakeLegacyRunner{
		releases: []byte(`[{"id":1,"execution_id":"exe_aaaaaaaaaaaaaaaaaaaaaaaa","project_slug":"atalhos-cloudif-iff1860746","image_id":"sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","container_name":"cloudif-prod-h-aaaaaaaaaaaa","status":"active","created_at":100,"activated_at":100,"removed_at":0,"previous_release_id":null,"health_sha256":"aa","result_json":"{\"ok\":true}"}]`),
		state:    []byte(`[{"key":"current_release_id","value":1}]`),
	}
}

func TestVersionCommand(t *testing.T) {
	var out bytes.Buffer
	if err := Run(context.Background(), []string{"version"}, Options{Stdout: &out, Stderr: &bytes.Buffer{}}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !strings.Contains(out.String(), "production-homologation-executor "+Version) {
		t.Fatalf("output = %q", out.String())
	}
}

func TestHelpCommand(t *testing.T) {
	var out bytes.Buffer
	if err := Run(context.Background(), []string{"--help"}, Options{Stdout: &out, Stderr: &bytes.Buffer{}}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !strings.Contains(out.String(), "import-state") || !strings.Contains(out.String(), "CLOUDIF_PRODUCTION_HOMOLOGATION_TOKEN") {
		t.Fatalf("help = %q", out.String())
	}
}

func TestUnknownCommand(t *testing.T) {
	err := Run(context.Background(), []string{"explode"}, Options{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}})
	if err == nil || !strings.Contains(err.Error(), "unknown command") {
		t.Fatalf("err = %v", err)
	}
}

func TestImportStateWritesDestination(t *testing.T) {
	dir := t.TempDir()
	dest := filepath.Join(dir, "state.json")
	var out bytes.Buffer
	err := Run(context.Background(), []string{"import-state", "--to", dest}, Options{
		Stdout:       &out,
		Stderr:       &bytes.Buffer{},
		LegacyRunner: legacyFixture(),
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	raw, err := os.ReadFile(dest)
	if err != nil {
		t.Fatalf("destination: %v", err)
	}
	if !strings.Contains(string(raw), `"execution_id": "exe_aaaaaaaaaaaaaaaaaaaaaaaa"`) {
		t.Fatalf("state file = %s", raw)
	}
	if !strings.Contains(out.String(), "imported 1 releases") {
		t.Fatalf("stdout = %q", out.String())
	}
}

func TestImportStateRefusesExistingWithoutForce(t *testing.T) {
	dir := t.TempDir()
	dest := filepath.Join(dir, "state.json")
	if err := os.WriteFile(dest, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := Run(context.Background(), []string{"import-state", "--to", dest}, Options{
		Stdout:       &bytes.Buffer{},
		Stderr:       &bytes.Buffer{},
		LegacyRunner: legacyFixture(),
	})
	if err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("err = %v", err)
	}
}

func TestImportStateForceOverwrites(t *testing.T) {
	dir := t.TempDir()
	dest := filepath.Join(dir, "state.json")
	if err := os.WriteFile(dest, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := Run(context.Background(), []string{"import-state", "--to", dest, "--force"}, Options{
		Stdout:       &bytes.Buffer{},
		Stderr:       &bytes.Buffer{},
		LegacyRunner: legacyFixture(),
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	raw, err := os.ReadFile(dest)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"current_release_id": 1`) {
		t.Fatalf("state file = %s", raw)
	}
}

func TestImportStatePropagatesFailure(t *testing.T) {
	err := Run(context.Background(), []string{"import-state", "--to", filepath.Join(t.TempDir(), "state.json")}, Options{
		Stdout:       &bytes.Buffer{},
		Stderr:       &bytes.Buffer{},
		LegacyRunner: fakeLegacyRunner{err: errors.New("sqlite3 missing")},
	})
	if err == nil || !strings.Contains(err.Error(), "sqlite3 missing") {
		t.Fatalf("err = %v", err)
	}
}

// TestWarnShutdownBudget pins the G4 guard: the process must say out loud
// when a stop can land inside a deploy (ShutdownTimeout < DeployTimeout).
func TestWarnShutdownBudget(t *testing.T) {
	var buf bytes.Buffer
	logger := newLogger(&buf, "info")
	warnShutdownBudget(config.Config{ShutdownTimeout: 20 * time.Second, DeployTimeout: 3 * time.Minute}, logger)
	if !strings.Contains(buf.String(), "shutdown budget below deploy budget") {
		t.Fatalf("no warning for 20s/3m: %q", buf.String())
	}
	buf.Reset()
	warnShutdownBudget(config.Config{ShutdownTimeout: 3 * time.Minute, DeployTimeout: 3 * time.Minute}, logger)
	if buf.Len() != 0 {
		t.Fatalf("unexpected warning for 3m/3m: %q", buf.String())
	}
}
