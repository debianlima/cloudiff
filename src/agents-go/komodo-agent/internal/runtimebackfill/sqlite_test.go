package runtimebackfill

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"testing"
)

type fakeSQLiteCall struct {
	name string
	args []string
}

type fakeSQLiteRunner struct {
	calls []fakeSQLiteCall
	run   func(query string) ([]byte, error)
}

func (r *fakeSQLiteRunner) Run(_ context.Context, name string, args ...string) ([]byte, error) {
	cloned := append([]string{}, args...)
	r.calls = append(r.calls, fakeSQLiteCall{name: name, args: cloned})
	query := args[len(args)-1]
	return r.run(query)
}

var (
	sqliteIntrospectRE = regexp.MustCompile(`pragma_table_info\('([a-z_]+)'\)`)
	sqliteSelectRE     = regexp.MustCompile(`(?s)FROM "([a-z_]+)"`)
	sqliteWriteRE      = regexp.MustCompile(`(?i)\b(insert|update|delete|drop|alter|create|replace)\b`)
)

func standardSQLiteRunner(t *testing.T, raw *RawExport, absent map[string]bool) *fakeSQLiteRunner {
	t.Helper()
	m := DefaultManifest()
	return &fakeSQLiteRunner{run: func(query string) ([]byte, error) {
		if match := sqliteIntrospectRE.FindStringSubmatch(query); match != nil {
			name := match[1]
			if absent[name] {
				return []byte("[]"), nil
			}
			rt, ok := raw.Tables[name]
			if !ok {
				return nil, fmt.Errorf("unknown table %s", name)
			}
			spec, ok := m.Table(name)
			if !ok {
				return nil, fmt.Errorf("unknown spec %s", name)
			}
			type colInfo struct {
				Name string `json:"name"`
				Type string `json:"type"`
			}
			cols := make([]colInfo, 0, len(rt.Columns))
			for _, col := range rt.Columns {
				typ := "TEXT"
				if spec.SourceType(col) == "int" {
					typ = "INTEGER"
				}
				cols = append(cols, colInfo{Name: col, Type: typ})
			}
			return json.Marshal(cols)
		}
		if match := sqliteSelectRE.FindStringSubmatch(query); match != nil {
			name := match[1]
			rt, ok := raw.Tables[name]
			if !ok {
				return nil, fmt.Errorf("unknown table %s", name)
			}
			return json.Marshal(rt.Rows)
		}
		return nil, fmt.Errorf("unexpected sqlite query: %s", query)
	}}
}

func TestReadSQLiteReadOnlyExport(t *testing.T) {
	fixture, err := ReadExportFile("testdata/export_valid.json")
	if err != nil {
		t.Fatal(err)
	}
	fixtureDS, err := LoadExport("testdata/export_valid.json", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	dbPath := "/var/lib/cloudif/komodo-agent/komodo-agent.db"
	runner := standardSQLiteRunner(t, fixture, nil)

	raw, err := ReadSQLite(context.Background(), runner, "sqlite3", dbPath, nil)
	if err != nil {
		t.Fatalf("ReadSQLite: %v", err)
	}
	if len(runner.calls) != 12 {
		t.Fatalf("sqlite invocations = %d, want 12 (introspect+select per table)", len(runner.calls))
	}
	for i, call := range runner.calls {
		if call.name != "sqlite3" {
			t.Errorf("call %d binary = %q", i, call.name)
		}
		query := call.args[len(call.args)-1]
		wantArgs := SQLiteReadOnlyArgs(dbPath, query)
		if !sameStringSlice(call.args, wantArgs) {
			t.Errorf("call %d args = %v, want %v", i, call.args, wantArgs)
		}
		if len(call.args) < 7 || call.args[0] != "-readonly" || call.args[1] != "-batch" || call.args[2] != "-json" ||
			call.args[3] != "-cmd" || call.args[4] != "PRAGMA query_only=ON" || call.args[5] != dbPath {
			t.Errorf("call %d is not read-only: %v", i, call.args)
		}
		if !strings.HasPrefix(strings.ToUpper(strings.TrimSpace(query)), "SELECT ") {
			t.Errorf("call %d is not a SELECT: %s", i, query)
		}
		if sqliteWriteRE.MatchString(query) {
			t.Errorf("call %d contains a write keyword: %s", i, query)
		}
	}

	if raw.Format != Format {
		t.Errorf("format = %q", raw.Format)
	}
	if raw.Source.Kind != "sqlite" || !raw.Source.ReadOnly || raw.Source.Path != dbPath {
		t.Errorf("source = %+v", raw.Source)
	}
	m := DefaultManifest()
	for i := range m.Tables {
		spec := &m.Tables[i]
		rt := raw.Tables[spec.Name]
		if !rt.Present {
			t.Errorf("%s present = false", spec.Name)
		}
		if !equalStringSlices(sortedCopy(rt.Columns), sortedCopy(spec.AllowedSourceColumns())) {
			t.Errorf("%s columns = %v, want %v", spec.Name, rt.Columns, spec.AllowedSourceColumns())
		}
		if rt.RowCount != validCounts[spec.Name] || len(rt.Rows) != validCounts[spec.Name] {
			t.Errorf("%s rows = %d/%d, want %d", spec.Name, rt.RowCount, len(rt.Rows), validCounts[spec.Name])
		}
	}
	// Each table select must order by the legacy primary key.
	if !strings.Contains(findSelectQuery(runner.calls, "publication_runtimes"), `ORDER BY "project", "deploy_number"`) {
		t.Errorf("publication select missing PK order: %s", findSelectQuery(runner.calls, "publication_runtimes"))
	}

	ds, err := BuildDataset(nil, raw)
	if err != nil {
		t.Fatalf("BuildDataset on sqlite export: %v", err)
	}
	if ds.TotalRows() != 14 {
		t.Fatalf("total rows = %d, want 14", ds.TotalRows())
	}
	for name, want := range fixtureDS.Digests {
		if ds.Digests[name] != want {
			t.Errorf("%s digest from sqlite export = %s, want %s", name, ds.Digests[name], want)
		}
	}
}

func findSelectQuery(calls []fakeSQLiteCall, table string) string {
	for _, c := range calls {
		q := c.args[len(c.args)-1]
		if strings.Contains(q, `FROM "`+table+`"`) {
			return q
		}
	}
	return ""
}

func TestReadSQLiteMissingTable(t *testing.T) {
	fixture, err := ReadExportFile("testdata/export_valid.json")
	if err != nil {
		t.Fatal(err)
	}
	runner := standardSQLiteRunner(t, fixture, map[string]bool{"project_member_terminals": true})
	raw, err := ReadSQLite(context.Background(), runner, "sqlite3", "legacy.db", nil)
	if err != nil {
		t.Fatalf("ReadSQLite: %v", err)
	}
	rt := raw.Tables["project_member_terminals"]
	if rt.Present || len(rt.Columns) != 0 || rt.RowCount != 0 || len(rt.Rows) != 0 {
		t.Errorf("missing table = %+v, want present=false empty", rt)
	}
	for _, call := range runner.calls {
		q := call.args[len(call.args)-1]
		if strings.Contains(q, `FROM "project_member_terminals"`) {
			t.Errorf("select ran for absent table: %s", q)
		}
	}
	ds, err := BuildDataset(nil, raw)
	if err != nil {
		t.Fatalf("BuildDataset with absent table: %v", err)
	}
	if ds.Present["project_member_terminals"] || ds.Counts["project_member_terminals"] != 0 {
		t.Errorf("dataset absent table present=%t count=%d", ds.Present["project_member_terminals"], ds.Counts["project_member_terminals"])
	}
	if ds.TotalRows() != 12 {
		t.Errorf("total rows = %d, want 12", ds.TotalRows())
	}
}

func TestReadSQLiteMissingTableEmptyOutput(t *testing.T) {
	// Simulate an older sqlite3 that prints nothing for an empty pragma result.
	runner := &fakeSQLiteRunner{run: func(query string) ([]byte, error) {
		if sqliteIntrospectRE.MatchString(query) {
			return []byte("  \n"), nil
		}
		return nil, fmt.Errorf("select must not run for absent tables: %s", query)
	}}
	raw, err := ReadSQLite(context.Background(), runner, "sqlite3", "legacy.db", nil)
	if err != nil {
		t.Fatalf("ReadSQLite: %v", err)
	}
	for name, rt := range raw.Tables {
		if rt.Present || len(rt.Rows) != 0 || rt.RowCount != 0 {
			t.Errorf("%s = %+v, want absent", name, rt)
		}
	}
	if _, err := BuildDataset(nil, raw); err != nil {
		t.Fatalf("all-absent export should validate: %v", err)
	}
}

func TestReadSQLiteRejectsColumnDrift(t *testing.T) {
	fixture, err := ReadExportFile("testdata/export_valid.json")
	if err != nil {
		t.Fatal(err)
	}
	t.Run("unknown legacy column", func(t *testing.T) {
		base := standardSQLiteRunner(t, fixture, nil)
		runner := &fakeSQLiteRunner{run: func(query string) ([]byte, error) {
			if strings.Contains(query, "pragma_table_info('project_base_state')") {
				return []byte(`[{"name":"project","type":"TEXT"},{"name":"legacy_marker","type":"TEXT"}]`), nil
			}
			return base.run(query)
		}}
		_, err := ReadSQLite(context.Background(), runner, "sqlite3", "legacy.db", nil)
		if err == nil || !strings.Contains(err.Error(), `legacy table project_base_state has column "legacy_marker"`) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("missing required legacy column", func(t *testing.T) {
		base := standardSQLiteRunner(t, fixture, nil)
		runner := &fakeSQLiteRunner{run: func(query string) ([]byte, error) {
			if strings.Contains(query, "pragma_table_info('project_member_terminals')") {
				return []byte(`[{"name":"project","type":"TEXT"},{"name":"username","type":"TEXT"},{"name":"updated_at","type":"TEXT"}]`), nil
			}
			return base.run(query)
		}}
		_, err := ReadSQLite(context.Background(), runner, "sqlite3", "legacy.db", nil)
		if err == nil || !strings.Contains(err.Error(), `legacy table project_member_terminals is missing required column "stack_id"`) {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestReadSQLitePropagatesRunnerErrors(t *testing.T) {
	fixture, err := ReadExportFile("testdata/export_valid.json")
	if err != nil {
		t.Fatal(err)
	}
	base := standardSQLiteRunner(t, fixture, nil)
	runner := &fakeSQLiteRunner{run: func(query string) ([]byte, error) {
		if strings.Contains(query, `FROM "publication_runtimes"`) {
			return nil, errors.New("boom")
		}
		return base.run(query)
	}}
	_, err = ReadSQLite(context.Background(), runner, "sqlite3", "legacy.db", nil)
	if err == nil || !strings.Contains(err.Error(), "read legacy table publication_runtimes") || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("err = %v", err)
	}
}

func TestSQLiteReadOnlyArgs(t *testing.T) {
	args := SQLiteReadOnlyArgs("/tmp/legacy.db", "SELECT 1")
	want := []string{"-readonly", "-batch", "-json", "-cmd", "PRAGMA query_only=ON", "/tmp/legacy.db", "SELECT 1"}
	if !sameStringSlice(args, want) {
		t.Fatalf("args = %v, want %v", args, want)
	}
}

func TestParseSQLiteOutput(t *testing.T) {
	cols, err := parseSQLiteColumns([]byte("  \n"))
	if err != nil || len(cols) != 0 {
		t.Fatalf("empty columns: %v %v", cols, err)
	}
	cols, err = parseSQLiteColumns([]byte(`[{"name":"project","type":"TEXT"}]`))
	if err != nil || len(cols) != 1 || cols[0].Name != "project" {
		t.Fatalf("columns = %v err=%v", cols, err)
	}
	if _, err := parseSQLiteColumns([]byte("not-json")); err == nil {
		t.Fatal("expected error for invalid columns JSON")
	}

	rows, err := parseSQLiteRows([]byte(""))
	if err != nil || len(rows) != 0 {
		t.Fatalf("empty rows: %v %v", rows, err)
	}
	rows, err = parseSQLiteRows([]byte("[]"))
	if err != nil || rows == nil || len(rows) != 0 {
		t.Fatalf("[] rows: %v %v", rows, err)
	}
	rows, err = parseSQLiteRows([]byte(`[{"n":1,"s":"x"}]`))
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows = %v err=%v", rows, err)
	}
	if _, ok := rows[0]["n"].(json.Number); !ok {
		t.Fatalf("number not preserved as json.Number: %T", rows[0]["n"])
	}
	if _, err := parseSQLiteRows([]byte("{bad")); err == nil {
		t.Fatal("expected error for invalid rows JSON")
	}
}
