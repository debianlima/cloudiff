package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"cloudiff.local/agents/komodo-agent/internal/runtimebackfill"
)

const validFixture = "../../internal/runtimebackfill/testdata/export_valid.json"

func TestDryRunJSONVerifiesSiblingManifest(t *testing.T) {
	var out, errBuf bytes.Buffer
	code := run([]string{"-json", validFixture}, &out, &errBuf)
	if code != 0 {
		t.Fatalf("exit = %d, stderr = %s", code, errBuf.String())
	}
	if errBuf.Len() != 0 {
		t.Errorf("stderr = %s", errBuf.String())
	}
	got := out.String()
	for _, want := range []string{
		"project_base_state", "2 rows",
		"project_base_revisions", "3 rows",
		"manifest verified:",
		"validated 14 rows across 6 tables",
		"dry-run: no PostgreSQL write performed",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("stdout %q does not contain %q", got, want)
		}
	}
}

func TestDryRunInvalidExportExits2(t *testing.T) {
	dir := t.TempDir()
	bad := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(bad, []byte(`{"format":"wrong","tables":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	var out, errBuf bytes.Buffer
	code := run([]string{"-json", bad}, &out, &errBuf)
	if code != 2 {
		t.Fatalf("exit = %d, want 2", code)
	}
	msg := errBuf.String()
	if !strings.Contains(msg, `export format = "wrong"`) {
		t.Errorf("stderr = %q", msg)
	}
	if !strings.Contains(msg, `missing table "project_base_state"`) {
		t.Errorf("stderr missing missing-table problem: %q", msg)
	}
	if out.Len() != 0 {
		t.Errorf("stdout = %q, want empty on validation failure", out.String())
	}
}

func TestFlagValidation(t *testing.T) {
	cases := []struct {
		name  string
		args  []string
		code  int
		error string
	}{
		{"no input", nil, 2, "one of -sqlite or -json is required"},
		{"both inputs", []string{"-sqlite", "a.db", "-json", validFixture}, 2, "mutually exclusive"},
		{"manifest with sqlite", []string{"-sqlite", "a.db", "-manifest", "m.json"}, 2, "-manifest is only valid with -json"},
		{"manifest-out without export", []string{"-sqlite", "a.db", "-manifest-out", "m.json"}, 2, "-manifest-out requires -export"},
		{"positional", []string{"-json", validFixture, "extra"}, 2, "unexpected arguments"},
		{"apply without dsn", []string{"-json", validFixture, "-apply"}, 2, "-dsn is required with -apply"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var out, errBuf bytes.Buffer
			code := run(tc.args, &out, &errBuf)
			if code != tc.code {
				t.Fatalf("exit = %d, want %d (stderr=%s)", code, tc.code, errBuf.String())
			}
			if !strings.Contains(errBuf.String(), tc.error) {
				t.Errorf("stderr = %q, want %q", errBuf.String(), tc.error)
			}
		})
	}
}

func TestSQLiteExportPathCannotOverwriteLegacyFile(t *testing.T) {
	cases := []struct {
		name  string
		args  []string
		error string
	}{
		{"export equals sqlite", []string{"-sqlite", "legacy.db", "-export", "legacy.db"}, "must not be the legacy SQLite file"},
		{"manifest equals sqlite", []string{"-sqlite", "legacy.db", "-export", "out.json", "-manifest-out", "legacy.db"}, "must not be the legacy SQLite file"},
		{"export equals manifest", []string{"-sqlite", "legacy.db", "-export", "out.json", "-manifest-out", "out.json"}, "must differ"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var out, errBuf bytes.Buffer
			code := run(tc.args, &out, &errBuf)
			if code != 2 {
				t.Fatalf("exit = %d, want 2 (stderr=%s)", code, errBuf.String())
			}
			if !strings.Contains(errBuf.String(), tc.error) {
				t.Errorf("stderr = %q, want %q", errBuf.String(), tc.error)
			}
		})
	}
}

type fixtureSQLiteRunner struct {
	raw     *runtimebackfill.RawExport
	queries []string
}

var (
	fixtureIntrospectRE = regexp.MustCompile(`pragma_table_info\('([a-z_]+)'\)`)
	fixtureSelectRE     = regexp.MustCompile(`(?s)FROM "([a-z_]+)"`)
)

func (r *fixtureSQLiteRunner) Run(_ context.Context, _ string, args ...string) ([]byte, error) {
	query := args[len(args)-1]
	r.queries = append(r.queries, query)
	if match := fixtureIntrospectRE.FindStringSubmatch(query); match != nil {
		rt := r.raw.Tables[match[1]]
		type col struct {
			Name string `json:"name"`
			Type string `json:"type"`
		}
		cols := make([]col, 0, len(rt.Columns))
		for _, c := range rt.Columns {
			cols = append(cols, col{Name: c, Type: "TEXT"})
		}
		return json.Marshal(cols)
	}
	if match := fixtureSelectRE.FindStringSubmatch(query); match != nil {
		return json.Marshal(r.raw.Tables[match[1]].Rows)
	}
	return nil, fmt.Errorf("unexpected sqlite query: %s", query)
}

func TestSQLiteDryRunAndExportThenImport(t *testing.T) {
	raw, err := runtimebackfill.ReadExportFile(validFixture)
	if err != nil {
		t.Fatal(err)
	}
	runner := &fixtureSQLiteRunner{raw: raw}
	old := sqliteRunner
	sqliteRunner = runner
	t.Cleanup(func() { sqliteRunner = old })

	// Dry-run against the fake read-only sqlite export.
	var out, errBuf bytes.Buffer
	code := run([]string{"-sqlite", "/var/lib/cloudif/komodo-agent/komodo-agent.db"}, &out, &errBuf)
	if code != 0 {
		t.Fatalf("sqlite dry-run exit = %d, stderr = %s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "validated 14 rows across 6 tables") ||
		!strings.Contains(out.String(), "dry-run: no PostgreSQL write performed") {
		t.Errorf("stdout = %q", out.String())
	}
	if len(runner.queries) != 12 {
		t.Fatalf("sqlite queries = %d, want 12", len(runner.queries))
	}

	// Export to JSON + manifest.
	dir := t.TempDir()
	exportPath := filepath.Join(dir, "runtime.json")
	out.Reset()
	errBuf.Reset()
	code = run([]string{"-sqlite", "/var/lib/cloudif/komodo-agent/komodo-agent.db", "-export", exportPath}, &out, &errBuf)
	if code != 0 {
		t.Fatalf("sqlite export exit = %d, stderr = %s", code, errBuf.String())
	}
	manifestPath := filepath.Join(dir, "runtime.manifest.json")
	if !strings.Contains(out.String(), "exported 14 rows") ||
		!strings.Contains(out.String(), manifestPath) {
		t.Errorf("stdout = %q", out.String())
	}
	for _, p := range []string{exportPath, manifestPath} {
		if st, err := os.Stat(p); err != nil || st.Size() == 0 {
			t.Fatalf("artifact %s missing/empty: %v", p, err)
		}
	}

	// Import the exported file; the sibling manifest is auto-detected.
	out.Reset()
	errBuf.Reset()
	code = run([]string{"-json", exportPath}, &out, &errBuf)
	if code != 0 {
		t.Fatalf("import dry-run exit = %d, stderr = %s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "manifest verified: "+manifestPath) {
		t.Errorf("stdout = %q", out.String())
	}
}

func TestSQLiteRunnerErrorExits3(t *testing.T) {
	old := sqliteRunner
	sqliteRunner = errorRunner{}
	t.Cleanup(func() { sqliteRunner = old })

	var out, errBuf bytes.Buffer
	code := run([]string{"-sqlite", "/var/lib/cloudif/komodo-agent/komodo-agent.db"}, &out, &errBuf)
	if code != 3 {
		t.Fatalf("exit = %d, want 3", code)
	}
	if !strings.Contains(errBuf.String(), "read legacy sqlite:") || !strings.Contains(errBuf.String(), "boom") {
		t.Errorf("stderr = %q", errBuf.String())
	}
}

type errorRunner struct{}

func (errorRunner) Run(context.Context, string, ...string) ([]byte, error) {
	return nil, errors.New("boom")
}
