package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"cloudiff.local/agents/preview-executor/internal/shadow"
)

func emptyEnv(string) string { return "" }

const (
	legacyDigest = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	legacyImage  = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
)

// legacyRow builds one sqlite3 -json row with the columns of the legacy table.
func legacyRow(id, container string, created int64) string {
	return `{"id":"` + id + `",` +
		`"project_slug":"atalhos-cloudif-iff1860746",` +
		`"container_name":"` + container + `",` +
		`"url":"https://cloudiff.duckdns.org/preview/` + id + `/",` +
		`"created_at":` + itoa(created) + `,"expires_at":` + itoa(created+3600) + `,` +
		`"status":"active","site_digest":"` + legacyDigest + `",` +
		`"artifact_image_id":"` + legacyImage + `",` +
		`"immutable_source_digest":"` + legacyDigest + `"}`
}

func itoa(n int64) string {
	digits := "0123456789"
	if n == 0 {
		return "0"
	}
	var out []byte
	for n > 0 {
		out = append([]byte{digits[n%10]}, out...)
		n /= 10
	}
	return string(out)
}

func writeExport(t *testing.T, dir, body string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatalf("create export dir: %v", err)
	}
	path := filepath.Join(dir, "previews-export.json")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write export: %v", err)
	}
	return path
}

func requireAbsent(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("state file %s must not exist (err=%v)", path, err)
	}
}

func TestRunRejectsUnknownCommand(t *testing.T) {
	if code := run([]string{"bogus"}, emptyEnv); code != 2 {
		t.Fatalf("exit = %d, want 2", code)
	}
}

func TestRunServeRejectsInvalidConfig(t *testing.T) {
	// An empty listen address fails Config.Validate before any bind attempt.
	if code := run([]string{"-addr", "", "serve"}, emptyEnv); code != 2 {
		t.Fatalf("exit = %d, want 2", code)
	}
}

func TestRunImportLegacyRequiresFlags(t *testing.T) {
	dir := t.TempDir()
	export := writeExport(t, dir, "[]")

	if code := run([]string{"import-legacy"}, emptyEnv); code != 2 {
		t.Fatalf("missing -from exit = %d, want 2", code)
	}
	if code := run([]string{"import-legacy", "-from", export}, emptyEnv); code != 2 {
		t.Fatalf("missing -state exit = %d, want 2", code)
	}
}

func TestRunImportLegacyDryRunWritesNothing(t *testing.T) {
	dir := t.TempDir()
	export := writeExport(t, dir, "["+
		legacyRow("prv_0123456789abcdef0123", "cloudif-prv-0123456789abcdef0123", 1700000000)+","+
		legacyRow("prv_0123456789abcdef0124", "cloudif-prv-0123456789abcdef0124", 1700000001)+
		"]")
	state := filepath.Join(dir, "state.json")

	if code := run([]string{"import-legacy", "-dry-run", "-from", export, "-state", state}, emptyEnv); code != 0 {
		t.Fatalf("dry-run exit = %d, want 0", code)
	}
	requireAbsent(t, state)
}

func TestRunImportLegacyWritesState(t *testing.T) {
	dir := t.TempDir()
	export := writeExport(t, dir, "["+legacyRow("prv_0123456789abcdef0123", "cloudif-prv-0123456789abcdef0123", 1700000000)+"]")
	state := filepath.Join(dir, "nested", "state.json")

	if code := run([]string{"import-legacy", "-from", export, "-state", state}, emptyEnv); code != 0 {
		t.Fatalf("import exit = %d, want 0", code)
	}

	raw, err := os.ReadFile(state)
	if err != nil {
		t.Fatalf("read state: %v", err)
	}
	var decoded struct {
		Version  int `json:"version"`
		Previews []struct {
			ID            string `json:"id"`
			ContainerName string `json:"container_name"`
			Status        string `json:"status"`
		} `json:"previews"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("decode state: %v (%s)", err, raw)
	}
	if decoded.Version != 1 {
		t.Errorf("version = %d, want 1", decoded.Version)
	}
	if len(decoded.Previews) != 1 {
		t.Fatalf("previews = %d, want 1 (%s)", len(decoded.Previews), raw)
	}
	got := decoded.Previews[0]
	if got.ID != "prv_0123456789abcdef0123" ||
		got.ContainerName != "cloudif-prv-0123456789abcdef0123" ||
		got.Status != "active" {
		t.Errorf("preview = %+v", got)
	}
}

// A bad row anywhere in the export must abort the whole import: the cutover
// cannot start from a state file that holds only the rows before the failure.
func TestRunImportLegacyRejectsBadExportAtomically(t *testing.T) {
	dir := t.TempDir()
	export := writeExport(t, dir, "["+
		legacyRow("prv_0123456789abcdef0123", "cloudif-prv-0123456789abcdef0123", 1700000000)+","+
		`{"id":"prv_INVALID","project_slug":"atalhos-cloudif-iff1860746","created_at":1700000001}`+
		"]")
	state := filepath.Join(dir, "state.json")

	if code := run([]string{"import-legacy", "-from", export, "-state", state}, emptyEnv); code != 1 {
		t.Fatalf("exit = %d, want 1", code)
	}
	requireAbsent(t, state)
}

func TestRunImportLegacyRejectsMalformedExport(t *testing.T) {
	dir := t.TempDir()
	export := writeExport(t, dir, "{")
	state := filepath.Join(dir, "state.json")

	if code := run([]string{"import-legacy", "-from", export, "-state", state}, emptyEnv); code != 1 {
		t.Fatalf("exit = %d, want 1", code)
	}
	requireAbsent(t, state)
}

func TestRunImportLegacyRejectsMissingExport(t *testing.T) {
	dir := t.TempDir()
	state := filepath.Join(dir, "state.json")

	if code := run([]string{"import-legacy", "-from", filepath.Join(dir, "absent.json"), "-state", state}, emptyEnv); code != 1 {
		t.Fatalf("exit = %d, want 1", code)
	}
	requireAbsent(t, state)
}

func TestRunImportLegacyRefusesNonEmptyStateWithoutMerge(t *testing.T) {
	dir := t.TempDir()
	first := writeExport(t, dir, "["+legacyRow("prv_0123456789abcdef0123", "cloudif-prv-0123456789abcdef0123", 1700000000)+"]")
	state := filepath.Join(dir, "state.json")
	if code := run([]string{"import-legacy", "-from", first, "-state", state}, emptyEnv); code != 0 {
		t.Fatalf("seed exit = %d, want 0", code)
	}
	before, err := os.ReadFile(state)
	if err != nil {
		t.Fatal(err)
	}

	second := writeExport(t, filepath.Join(dir, "second"), "["+legacyRow("prv_0123456789abcdef0124", "cloudif-prv-0123456789abcdef0124", 1700000001)+"]")
	// writeExport uses a fixed file name; move it next to the first export.
	second = filepath.Join(dir, "second", "previews-export.json")
	if code := run([]string{"import-legacy", "-from", second, "-state", state}, emptyEnv); code != 1 {
		t.Fatalf("exit = %d, want 1", code)
	}
	after, _ := os.ReadFile(state)
	if string(before) != string(after) {
		t.Fatal("refused import changed the state file")
	}
}

func TestRunImportLegacyMerge(t *testing.T) {
	dir := t.TempDir()
	first := writeExport(t, dir, "["+legacyRow("prv_0123456789abcdef0123", "cloudif-prv-0123456789abcdef0123", 1700000000)+"]")
	state := filepath.Join(dir, "state.json")
	if code := run([]string{"import-legacy", "-from", first, "-state", state}, emptyEnv); code != 0 {
		t.Fatalf("seed exit = %d, want 0", code)
	}
	second := writeExport(t, filepath.Join(dir, "second"), "["+legacyRow("prv_0123456789abcdef0124", "cloudif-prv-0123456789abcdef0124", 1700000001)+"]")
	second = filepath.Join(dir, "second", "previews-export.json")
	if code := run([]string{"import-legacy", "-from", second, "-state", state, "-merge"}, emptyEnv); code != 0 {
		t.Fatalf("merge exit = %d, want 0", code)
	}
	raw, err := os.ReadFile(state)
	if err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		Previews []struct {
			ID string `json:"id"`
		} `json:"previews"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if len(decoded.Previews) != 2 {
		t.Fatalf("previews = %d, want 2", len(decoded.Previews))
	}
}

func TestRunImportLegacyExpectMismatchWritesNothing(t *testing.T) {
	dir := t.TempDir()
	export := writeExport(t, dir, "["+legacyRow("prv_0123456789abcdef0123", "cloudif-prv-0123456789abcdef0123", 1700000000)+"]")
	state := filepath.Join(dir, "state.json")
	if code := run([]string{"import-legacy", "-from", export, "-state", state, "-expect", "2"}, emptyEnv); code != 1 {
		t.Fatalf("exit = %d, want 1", code)
	}
	requireAbsent(t, state)
}

func TestRunImportLegacyRejectsDuplicateIDs(t *testing.T) {
	dir := t.TempDir()
	row := legacyRow("prv_0123456789abcdef0123", "cloudif-prv-0123456789abcdef0123", 1700000000)
	export := writeExport(t, dir, "["+row+","+row+"]")
	state := filepath.Join(dir, "state.json")
	if code := run([]string{"import-legacy", "-from", export, "-state", state}, emptyEnv); code != 1 {
		t.Fatalf("exit = %d, want 1", code)
	}
	requireAbsent(t, state)
}

func TestRunVersionCommand(t *testing.T) {
	if code := run([]string{"version"}, emptyEnv); code != 0 {
		t.Fatalf("version exit = %d", code)
	}
}

func TestRunShadowRequiresFlags(t *testing.T) {
	if code := run([]string{"shadow"}, emptyEnv); code != 2 {
		t.Fatalf("shadow exit = %d, want 2", code)
	}
	if code := run([]string{"shadow-gate"}, emptyEnv); code != 2 {
		t.Fatalf("shadow-gate exit = %d, want 2", code)
	}
}

func TestRunShadowGateAcceptsAndRejects(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "shadow.jsonl")
	ledger, err := shadow.OpenLedger(path)
	if err != nil {
		t.Fatalf("ledger: %v", err)
	}
	now := time.Now().UTC()
	for i := 0; i < 2; i++ {
		sample := shadow.Sample{
			At:               now.Add(time.Duration(i-2) * time.Second),
			RunID:            "cli-test",
			Pass:             true,
			CandidateVersion: "0.1.0",
			DockerAPIVersion: "1.52",
			Checks:           []shadow.Check{{Name: "probe", Pass: true}},
		}
		if err := ledger.Append(sample); err != nil {
			t.Fatalf("append: %v", err)
		}
	}
	args := []string{"shadow-gate", "-ledger", path, "-min-duration", "1s", "-max-gap", "2s", "-max-age", "1h", "-require-docker-api", "", "-expect-version", "0.1.0"}
	if code := run(args, emptyEnv); code != 0 {
		t.Fatalf("short gate exit = %d, want 0", code)
	}
	args[4] = "24h"
	if code := run(args, emptyEnv); code != 1 {
		t.Fatalf("24h gate exit = %d, want 1", code)
	}
}
