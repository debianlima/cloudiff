package runtimebackfill

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

var fakePGSeq atomic.Int64

type fakeExecCall struct {
	query string
	args  []driver.Value
}

type fakePGDriver struct {
	mu        sync.Mutex
	begins    int
	commits   int
	rollbacks int
	execs     []fakeExecCall
	failOn    string
	store     map[string]map[string][]driver.Value
}

func (d *fakePGDriver) Open(string) (driver.Conn, error) { return &fakePGConn{d: d}, nil }

type fakePGConn struct{ d *fakePGDriver }

func (c *fakePGConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("prepare not supported")
}
func (c *fakePGConn) Close() error { return nil }
func (c *fakePGConn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}
func (c *fakePGConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	c.d.mu.Lock()
	c.d.begins++
	c.d.mu.Unlock()
	return &fakePGTx{d: c.d}, nil
}
func (c *fakePGConn) Ping(context.Context) error { return nil }
func (c *fakePGConn) ExecContext(_ context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	return c.d.exec(query, args)
}

type fakePGTx struct{ d *fakePGDriver }

func (t *fakePGTx) Commit() error {
	t.d.mu.Lock()
	t.d.commits++
	t.d.mu.Unlock()
	return nil
}
func (t *fakePGTx) Rollback() error {
	t.d.mu.Lock()
	t.d.rollbacks++
	t.d.mu.Unlock()
	return nil
}
func (t *fakePGTx) ExecContext(_ context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	return t.d.exec(query, args)
}

var fakePGInsertRE = regexp.MustCompile(`insert into cloudiff_executor\.([a-z_]+)`)

var fakePGKeyCols = map[string][]int{
	"project_base_state":        {0},
	"project_base_revisions":    {0, 1},
	"project_preview_state":     {0},
	"publication_runtimes":      {0, 1, 2},
	"stage_production_releases": {0, 2},
	"project_member_terminals":  {0, 1},
}

func (d *fakePGDriver) exec(query string, args []driver.NamedValue) (driver.Result, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	values := make([]driver.Value, len(args))
	for i := range args {
		values[i] = args[i].Value
	}
	d.execs = append(d.execs, fakeExecCall{query: query, args: values})
	if d.failOn != "" && strings.Contains(query, d.failOn) {
		return nil, errors.New("forced failure")
	}
	match := fakePGInsertRE.FindStringSubmatch(query)
	if match == nil {
		return nil, fmt.Errorf("unexpected query: %.80s", query)
	}
	table := match[1]
	keyIdx, ok := fakePGKeyCols[table]
	if !ok {
		return nil, fmt.Errorf("unexpected table %s", table)
	}
	if d.store == nil {
		d.store = map[string]map[string][]driver.Value{}
	}
	if d.store[table] == nil {
		d.store[table] = map[string][]driver.Value{}
	}
	parts := make([]string, len(keyIdx))
	for i, idx := range keyIdx {
		if idx >= len(values) {
			return nil, fmt.Errorf("missing key arg %d for %s", idx, table)
		}
		parts[i] = fmt.Sprint(values[idx])
	}
	d.store[table][strings.Join(parts, "\x1f")] = values
	return driver.RowsAffected(1), nil
}

func (d *fakePGDriver) snapshot() (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	data, err := json.Marshal(d.store)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

func newFakePG(t *testing.T) (*sql.DB, *fakePGDriver) {
	t.Helper()
	d := &fakePGDriver{}
	name := fmt.Sprintf("runtimebackfill-fake-%d", fakePGSeq.Add(1))
	sql.Register(name, d)
	db, err := sql.Open(name, "fake")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db, d
}

var expectedConflicts = map[string]string{
	"project_base_state":        "on conflict (project) do update set",
	"project_base_revisions":    "on conflict (project, revision) do update set",
	"project_preview_state":     "on conflict (project) do update set",
	"publication_runtimes":      "on conflict (project, public_number, deploy_number) do update set",
	"stage_production_releases": "on conflict (project, publication_number) do update set",
	"project_member_terminals":  "on conflict (project, username, stack_id) do update set",
}

func collapseWhitespace(s string) string { return strings.Join(strings.Fields(s), " ") }

func TestApplySingleTransactionAndUpserts(t *testing.T) {
	ds, err := LoadExport("testdata/export_valid.json", "testdata/export_valid.manifest.json", nil)
	if err != nil {
		t.Fatal(err)
	}
	db, fake := newFakePG(t)
	if err := Apply(context.Background(), db, ds); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if fake.begins != 1 || fake.commits != 1 || fake.rollbacks != 0 {
		t.Fatalf("tx counts begin=%d commit=%d rollback=%d", fake.begins, fake.commits, fake.rollbacks)
	}
	if len(fake.execs) != 14 {
		t.Fatalf("exec count = %d, want 14", len(fake.execs))
	}

	var sequence []string
	for i, call := range fake.execs {
		match := fakePGInsertRE.FindStringSubmatch(call.query)
		if match == nil {
			t.Fatalf("exec %d: not an insert: %.80s", i, call.query)
		}
		table := match[1]
		sequence = append(sequence, table)
		wantSnippet := expectedConflicts[table]
		if !strings.Contains(collapseWhitespace(call.query), wantSnippet) {
			t.Errorf("exec %d (%s): missing %q", i, table, wantSnippet)
		}
		if !strings.Contains(call.query, "=excluded.") {
			t.Errorf("exec %d (%s): not an upsert", i, table)
		}
		params := regexp.MustCompile(`\$(\d+)`).FindAllStringSubmatch(call.query, -1)
		if len(params) != len(call.args) {
			t.Errorf("exec %d (%s): placeholders=%d args=%d", i, table, len(params), len(call.args))
		}
		seen := map[string]bool{}
		max := 0
		for _, p := range params {
			seen[p[1]] = true
			n := 0
			for _, ch := range p[1] {
				n = n*10 + int(ch-'0')
			}
			if n > max {
				max = n
			}
		}
		if max != len(call.args) || len(seen) != len(call.args) {
			t.Errorf("exec %d (%s): placeholder sequence max=%d unique=%d args=%d", i, table, max, len(seen), len(call.args))
		}
	}
	wantSeq := []string{
		"project_base_state", "project_base_state",
		"project_base_revisions", "project_base_revisions", "project_base_revisions",
		"project_preview_state", "project_preview_state",
		"publication_runtimes", "publication_runtimes", "publication_runtimes",
		"stage_production_releases", "stage_production_releases",
		"project_member_terminals", "project_member_terminals",
	}
	if !equalStringSlices(sequence, wantSeq) {
		t.Fatalf("apply sequence = %v", sequence)
	}

	// Spot-check argument order and timestamp conversion on the first
	// publication_runtimes row (demo/1001/7).
	var pubArgs []driver.Value
	for _, call := range fake.execs {
		if strings.Contains(call.query, "insert into cloudiff_executor.publication_runtimes") {
			pubArgs = call.args
			break
		}
	}
	if pubArgs == nil {
		t.Fatal("publication_runtimes exec not captured")
	}
	wantTS := time.Date(2026, 12, 13, 15, 0, 0, 0, time.UTC)
	if pubArgs[0] != "demo" || pubArgs[1] != int64(1001) || pubArgs[2] != int64(7) || pubArgs[3] != "stack-w1" {
		t.Errorf("publication args prefix = %#v", pubArgs[:4])
	}
	if pubArgs[6] != "" || pubArgs[7] != "" {
		t.Errorf("publication image defaults = %#v %#v", pubArgs[6], pubArgs[7])
	}
	created, ok := pubArgs[10].(time.Time)
	if !ok || !created.Equal(wantTS) {
		t.Errorf("publication created_at arg = %#v", pubArgs[10])
	}
	updated, ok := pubArgs[11].(time.Time)
	if !ok || !updated.Equal(wantTS) {
		t.Errorf("publication updated_at arg = %#v", pubArgs[11])
	}

	// Terminal rows must carry parsed timestamps too.
	var termArgs []driver.Value
	for _, call := range fake.execs {
		if strings.Contains(call.query, "insert into cloudiff_executor.project_member_terminals") {
			termArgs = call.args
			break
		}
	}
	if len(termArgs) != 6 || termArgs[0] != "demo" || termArgs[1] != "alice" || termArgs[2] != "stack-w1" ||
		termArgs[3] != "t-1" || !strings.Contains(termArgs[4].(string), `"stack":"stack-w1"`) {
		t.Errorf("terminal args = %#v", termArgs)
	}
	if ts, ok := termArgs[5].(time.Time); !ok || !ts.Equal(time.Date(2026, 12, 13, 15, 15, 0, 0, time.UTC)) {
		t.Errorf("terminal updated_at = %#v", termArgs[5])
	}
}

func TestApplyRollsBackOnError(t *testing.T) {
	ds, err := LoadExport("testdata/export_valid.json", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	db, fake := newFakePG(t)
	fake.failOn = "stage_production_releases"
	err = Apply(context.Background(), db, ds)
	if err == nil || !strings.Contains(err.Error(), "upsert stage_production_releases") {
		t.Fatalf("err = %v", err)
	}
	if fake.begins != 1 || fake.commits != 0 || fake.rollbacks != 1 {
		t.Fatalf("tx counts begin=%d commit=%d rollback=%d", fake.begins, fake.commits, fake.rollbacks)
	}
	// 2 base + 3 revisions + 2 previews + 3 runtimes + 1 failed stage = 11.
	if len(fake.execs) != 11 {
		t.Fatalf("exec count = %d, want 11", len(fake.execs))
	}
}

func TestApplyIsIdempotentAcrossTwoRuns(t *testing.T) {
	ds, err := LoadExport("testdata/export_valid.json", "testdata/export_valid.manifest.json", nil)
	if err != nil {
		t.Fatal(err)
	}
	db, fake := newFakePG(t)
	if err := Apply(context.Background(), db, ds); err != nil {
		t.Fatalf("first Apply: %v", err)
	}
	first, err := fake.snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if err := Apply(context.Background(), db, ds); err != nil {
		t.Fatalf("second Apply: %v", err)
	}
	second, err := fake.snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if first != second {
		t.Fatalf("store changed between idempotent runs:\nfirst=%s\nsecond=%s", first, second)
	}
	if fake.begins != 2 || fake.commits != 2 || fake.rollbacks != 0 {
		t.Fatalf("tx counts begin=%d commit=%d rollback=%d", fake.begins, fake.commits, fake.rollbacks)
	}
	if len(fake.execs) != 28 {
		t.Fatalf("exec count = %d, want 28", len(fake.execs))
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	for table, want := range validCounts {
		if got := len(fake.store[table]); got != want {
			t.Errorf("%s stored keys = %d, want %d", table, got, want)
		}
	}
	if len(fake.store) != 6 {
		t.Errorf("stored tables = %d, want 6", len(fake.store))
	}
}

func TestApplyEmptyDatasetStillCommits(t *testing.T) {
	raw := &RawExport{
		Format: Format,
		Source: ExportSource{Kind: "fixture", ReadOnly: true},
		Tables: map[string]RawTable{},
	}
	for _, name := range expectedTables {
		raw.Tables[name] = RawTable{Present: false, Columns: []string{}, RowCount: 0, Rows: []map[string]any{}}
	}
	ds, err := BuildDataset(nil, raw)
	if err != nil {
		t.Fatalf("BuildDataset: %v", err)
	}
	db, fake := newFakePG(t)
	if err := Apply(context.Background(), db, ds); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if fake.begins != 1 || fake.commits != 1 || fake.rollbacks != 0 || len(fake.execs) != 0 {
		t.Fatalf("empty apply begin=%d commit=%d rollback=%d execs=%d",
			fake.begins, fake.commits, fake.rollbacks, len(fake.execs))
	}
}

func TestApplyRejectsNilInputs(t *testing.T) {
	db, _ := newFakePG(t)
	if err := Apply(context.Background(), db, nil); err == nil {
		t.Error("expected error for nil dataset")
	}
	if err := Apply(context.Background(), nil, &Dataset{}); err == nil {
		t.Error("expected error for nil database")
	}
}
