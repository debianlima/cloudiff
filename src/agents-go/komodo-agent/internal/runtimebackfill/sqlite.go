package runtimebackfill

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

// Runner executes an external command and returns stdout. It exists so the
// read-only SQLite export path can be tested without a sqlite3 binary.
type Runner interface {
	Run(ctx context.Context, name string, args ...string) ([]byte, error)
}

// ExecRunner runs commands without a shell (fixed argv).
type ExecRunner struct{}

// Run implements Runner.
func (ExecRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return nil, fmt.Errorf("%s: %w: %s", name, err, msg)
		}
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	return out, nil
}

// SQLiteReadOnlyArgs builds the fixed argv used for every legacy read. The
// database is opened with -readonly and PRAGMA query_only=ON so the legacy
// file can never be mutated by this package.
func SQLiteReadOnlyArgs(dbPath, sql string) []string {
	return []string{
		"-readonly",
		"-batch",
		"-json",
		"-cmd",
		"PRAGMA query_only=ON",
		dbPath,
		sql,
	}
}

// ReadSQLite exports the six runtime tables from the legacy SQLite database
// through `sqlite3 -readonly`. It returns a RawExport ready for BuildDataset;
// no files are written and the SQLite file is never opened writable.
func ReadSQLite(ctx context.Context, runner Runner, sqliteBin, dbPath string, m *Manifest) (*RawExport, error) {
	if m == nil {
		m = DefaultManifest()
	}
	if runner == nil {
		runner = ExecRunner{}
	}
	if strings.TrimSpace(sqliteBin) == "" {
		sqliteBin = "sqlite3"
	}
	if strings.TrimSpace(dbPath) == "" {
		return nil, fmt.Errorf("sqlite path is empty")
	}

	raw := &RawExport{
		Format:      Format,
		GeneratedAt: time.Now().UTC().Format(time.RFC3339),
		Source: ExportSource{
			Kind:     "sqlite",
			Path:     dbPath,
			ReadOnly: true,
		},
		Tables: make(map[string]RawTable, len(m.Tables)),
	}

	for i := range m.Tables {
		spec := &m.Tables[i]
		tbl, err := readSQLiteTable(ctx, runner, sqliteBin, dbPath, spec)
		if err != nil {
			return nil, err
		}
		raw.Tables[spec.Name] = tbl
	}
	return raw, nil
}

type sqliteColumnInfo struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

func readSQLiteTable(ctx context.Context, runner Runner, sqliteBin, dbPath string, spec *Table) (RawTable, error) {
	empty := RawTable{Present: false, Columns: []string{}, RowCount: 0, Rows: []map[string]any{}}

	introspect := fmt.Sprintf("SELECT name, type FROM pragma_table_info('%s') ORDER BY cid", spec.Name)
	out, err := runSQLiteRead(ctx, runner, sqliteBin, dbPath, introspect)
	if err != nil {
		return empty, fmt.Errorf("inspect legacy table %s: %w", spec.Name, err)
	}
	infos, err := parseSQLiteColumns(out)
	if err != nil {
		return empty, fmt.Errorf("inspect legacy table %s: %w", spec.Name, err)
	}
	if len(infos) == 0 {
		// The legacy schema is created lazily; an unused table may not exist.
		return empty, nil
	}

	found := map[string]bool{}
	for _, info := range infos {
		if info.Name == "" {
			return empty, fmt.Errorf("inspect legacy table %s: empty column name", spec.Name)
		}
		if found[info.Name] {
			return empty, fmt.Errorf("inspect legacy table %s: duplicate column %q", spec.Name, info.Name)
		}
		found[info.Name] = true
		if !spec.allowedSources[info.Name] {
			return empty, fmt.Errorf("legacy table %s has column %q that is not in the backfill manifest", spec.Name, info.Name)
		}
	}
	for _, src := range spec.SourceColumns() {
		if spec.RequiredSource(src) && !found[src] {
			return empty, fmt.Errorf("legacy table %s is missing required column %q", spec.Name, src)
		}
	}

	// Select every legacy column that the manifest knows, keeping manifest
	// order so the export columns list is deterministic.
	cols := make([]string, 0, len(found))
	for _, col := range spec.AllowedSourceColumns() {
		if found[col] {
			cols = append(cols, col)
		}
	}
	quoted := make([]string, len(cols))
	for i, col := range cols {
		quoted[i] = quoteSQLiteIdent(col)
	}
	order := make([]string, len(spec.SourcePrimaryKey))
	for i, col := range spec.SourcePrimaryKey {
		order[i] = quoteSQLiteIdent(col)
	}
	query := fmt.Sprintf("SELECT %s FROM %s ORDER BY %s",
		strings.Join(quoted, ", "),
		quoteSQLiteIdent(spec.Name),
		strings.Join(order, ", "))

	out, err = runSQLiteRead(ctx, runner, sqliteBin, dbPath, query)
	if err != nil {
		return empty, fmt.Errorf("read legacy table %s: %w", spec.Name, err)
	}
	rows, err := parseSQLiteRows(out)
	if err != nil {
		return empty, fmt.Errorf("read legacy table %s: %w", spec.Name, err)
	}
	return RawTable{
		Present:  true,
		Columns:  cols,
		RowCount: len(rows),
		Rows:     rows,
	}, nil
}

func runSQLiteRead(ctx context.Context, runner Runner, sqliteBin, dbPath, query string) ([]byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	return runner.Run(ctx, sqliteBin, SQLiteReadOnlyArgs(dbPath, query)...)
}

func parseSQLiteColumns(out []byte) ([]sqliteColumnInfo, error) {
	trimmed := bytes.TrimSpace(out)
	if len(trimmed) == 0 {
		return nil, nil
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	var cols []sqliteColumnInfo
	if err := dec.Decode(&cols); err != nil {
		return nil, fmt.Errorf("decode pragma_table_info output: %w", err)
	}
	if err := ensureJSONEOF(dec); err != nil {
		return nil, fmt.Errorf("decode pragma_table_info output: %w", err)
	}
	return cols, nil
}

func parseSQLiteRows(out []byte) ([]map[string]any, error) {
	trimmed := bytes.TrimSpace(out)
	if len(trimmed) == 0 {
		return []map[string]any{}, nil
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	var rows []map[string]any
	if err := dec.Decode(&rows); err != nil {
		return nil, fmt.Errorf("decode sqlite3 -json output: %w", err)
	}
	if err := ensureJSONEOF(dec); err != nil {
		return nil, fmt.Errorf("decode sqlite3 -json output: %w", err)
	}
	if rows == nil {
		rows = []map[string]any{}
	}
	return rows, nil
}

func quoteSQLiteIdent(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}
