package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cloudiff/artifact-executor/internal/artifact"
	"github.com/cloudiff/artifact-executor/internal/legacy"
)

const (
	succeededID = "01234567-89ab-cdef-0123-456789abcdef"
	blockedID   = "fedcba98-7654-3210-fedc-ba9876543210"
)

func snapshotRows() []legacy.Row {
	result := `{"ok": true, "artifact_image_id": "sha256:aa"}`
	logText := "$ docker build ...\n"
	return []legacy.Row{
		{
			BuildID: succeededID, ProjectSlug: "validacao-botao-cloudif-iff1860746",
			Status: "succeeded", CreatedAt: 1765000000, UpdatedAt: 1765000100,
			ResultJSON: &result, LogText: &logText,
		},
		{
			BuildID: blockedID, ProjectSlug: "atalhos-cloudif-iff1860746",
			Status: "blocked", CreatedAt: 1765000200, UpdatedAt: 1765000300,
		},
	}
}

func writeSnapshot(t *testing.T, rows any) string {
	t.Helper()
	raw, err := json.Marshal(rows)
	if err != nil {
		t.Fatalf("marshal snapshot: %v", err)
	}
	path := filepath.Join(t.TempDir(), "artifacts.json")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatalf("write snapshot: %v", err)
	}
	return path
}

func runCLI(t *testing.T, args ...string) (string, string, error) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	err := run(args, &stdout, &stderr)
	return stdout.String(), stderr.String(), err
}

func TestImportWritesEvidenceAndVerifies(t *testing.T) {
	stateDir := t.TempDir()
	snapshot := writeSnapshot(t, snapshotRows())

	stdout, stderr, err := runCLI(t, "-rows", snapshot, "-state", stateDir)
	if err != nil {
		t.Fatalf("import: %v\nstderr: %s", err, stderr)
	}
	if !strings.Contains(stdout, "rows=2 records=2 statuses=blocked=1,succeeded=1") {
		t.Fatalf("summary: %s", stdout)
	}
	if !strings.Contains(stdout, "imported=2 kept=0 verified=2 mismatches=0") {
		t.Fatalf("import counters: %s", stdout)
	}

	store := artifact.NewFileStore(stateDir)
	record, found, err := store.Get(context.Background(), succeededID)
	if err != nil || !found {
		t.Fatalf("Get imported record: found=%v err=%v", found, err)
	}
	if record.Status != "succeeded" || record.CreatedAt != 1765000000 || record.Log != "$ docker build ...\n" {
		t.Fatalf("record drifted: %+v", record)
	}
	if string(record.Result) != `{"ok":true,"artifact_image_id":"sha256:aa"}` {
		t.Fatalf("result_json: %s", record.Result)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "results", succeededID+".json")); err != nil {
		t.Fatalf("evidence file: %v", err)
	}
	if rows, err := store.Records(context.Background()); err != nil || len(rows) != 2 {
		t.Fatalf("Records: %d %v", len(rows), err)
	}
}

func TestImportIsIdempotentWithoutForce(t *testing.T) {
	stateDir := t.TempDir()
	snapshot := writeSnapshot(t, snapshotRows())
	if _, _, err := runCLI(t, "-rows", snapshot, "-state", stateDir); err != nil {
		t.Fatalf("first import: %v", err)
	}
	stdout, _, err := runCLI(t, "-rows", snapshot, "-state", stateDir)
	if err != nil {
		t.Fatalf("second import: %v", err)
	}
	if !strings.Contains(stdout, "imported=0 kept=2 verified=2 mismatches=0") {
		t.Fatalf("second import counters: %s", stdout)
	}
	stdout, _, err = runCLI(t, "-rows", snapshot, "-state", stateDir, "-force")
	if err != nil {
		t.Fatalf("forced import: %v", err)
	}
	if !strings.Contains(stdout, "imported=2 kept=0") {
		t.Fatalf("forced counters: %s", stdout)
	}
}

func TestImportDetectsDriftWithoutForce(t *testing.T) {
	stateDir := t.TempDir()
	store := artifact.NewFileStore(stateDir)
	if _, err := store.ImportRecord(context.Background(), artifact.Record{
		BuildID: succeededID, ProjectSlug: "outro-projeto", Status: "failed",
		CreatedAt: 1, UpdatedAt: 2,
	}, false); err != nil {
		t.Fatalf("seed: %v", err)
	}
	snapshot := writeSnapshot(t, snapshotRows())
	_, stderr, err := runCLI(t, "-rows", snapshot, "-state", stateDir)
	if err == nil {
		t.Fatal("drift without -force must fail verification")
	}
	if !strings.Contains(stderr, "verify mismatch: "+succeededID) {
		t.Fatalf("stderr: %s", stderr)
	}
}

func TestDryRunWritesNothing(t *testing.T) {
	stateDir := t.TempDir()
	snapshot := writeSnapshot(t, snapshotRows())
	stdout, _, err := runCLI(t, "-rows", snapshot, "-state", stateDir, "-dry-run")
	if err != nil {
		t.Fatalf("dry-run: %v", err)
	}
	if !strings.Contains(stdout, "dry-run: no evidence written") {
		t.Fatalf("stdout: %s", stdout)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "results")); !os.IsNotExist(err) {
		t.Fatalf("dry-run created evidence: %v", err)
	}
}

func TestInvalidSnapshotWritesNothing(t *testing.T) {
	stateDir := t.TempDir()
	rows := snapshotRows()
	rows[1].Status = "unknown"
	snapshot := writeSnapshot(t, rows)
	_, _, err := runCLI(t, "-rows", snapshot, "-state", stateDir)
	if err == nil || !strings.Contains(err.Error(), "invalid status") {
		t.Fatalf("invalid snapshot accepted: %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(stateDir, "results")); !os.IsNotExist(statErr) {
		t.Fatalf("invalid snapshot wrote evidence: %v", statErr)
	}
}

func TestExportSQLRefusesEmptyStore(t *testing.T) {
	_, _, err := runCLI(t, "-export-sql", "-state", t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "refusing to export an empty snapshot") {
		t.Fatalf("empty export accepted: %v", err)
	}
	_, _, err = runCLI(t, "-export-sql", "-export-json", "-state", t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "mutually exclusive") {
		t.Fatalf("export flags accepted together: %v", err)
	}
	_, _, err = runCLI(t, "-state", t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "-rows is required") {
		t.Fatalf("missing -rows accepted: %v", err)
	}
}

func TestSQLAndJSONExportsRoundTrip(t *testing.T) {
	stateDir := t.TempDir()
	snapshot := writeSnapshot(t, snapshotRows())
	if _, _, err := runCLI(t, "-rows", snapshot, "-state", stateDir); err != nil {
		t.Fatalf("import: %v", err)
	}

	sqlText, _, err := runCLI(t, "-export-sql", "-state", stateDir)
	if err != nil {
		t.Fatalf("export-sql: %v", err)
	}
	for _, expected := range []string{"DELETE FROM artifacts;", "INSERT INTO artifacts(", succeededID, blockedID, "COMMIT;"} {
		if !strings.Contains(sqlText, expected) {
			t.Fatalf("SQL missing %q:\n%s", expected, sqlText)
		}
	}

	jsonText, _, err := runCLI(t, "-export-json", "-state", stateDir)
	if err != nil {
		t.Fatalf("export-json: %v", err)
	}
	exportPath := filepath.Join(t.TempDir(), "export.json")
	if err := os.WriteFile(exportPath, []byte(jsonText), 0o600); err != nil {
		t.Fatal(err)
	}
	secondState := t.TempDir()
	if _, _, err := runCLI(t, "-rows", exportPath, "-state", secondState); err != nil {
		t.Fatalf("re-import exported JSON: %v", err)
	}
	first, err := artifact.NewFileStore(stateDir).Records(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	second, err := artifact.NewFileStore(secondState).Records(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(first) != len(second) {
		t.Fatalf("round trip length: %d != %d", len(first), len(second))
	}
	for index := range first {
		if !legacy.SameRecord(first[index], second[index]) {
			t.Fatalf("record %d drifted after round trip", index)
		}
	}
}
