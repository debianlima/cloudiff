package state

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func tempDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "komodo-agent-state-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func TestMemoryStore(t *testing.T) {
	m := NewMemory()
	m.SeedIntegration(Integration{Project: "demo", StackID: "s1"})
	if _, err := m.GetIntegration(context.Background(), "demo"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.GetIntegration(context.Background(), "nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v", err)
	}
	id1, _ := m.AppendDeployment(context.Background(), Deployment{Project: "demo", Action: "ensure"})
	id2, _ := m.AppendDeployment(context.Background(), Deployment{Project: "other", Action: "deploy"})
	if id1 != 1 || id2 != 2 {
		t.Fatalf("ids = %d %d", id1, id2)
	}
	rows, err := m.ListDeployments(context.Background(), "demo", 10)
	if err != nil || len(rows) != 1 || rows[0].Project != "demo" {
		t.Fatalf("rows = %+v err=%v", rows, err)
	}
	all, _ := m.ListDeployments(context.Background(), "", 10)
	if len(all) != 2 || all[0].ID != 2 {
		t.Fatalf("all = %+v", all)
	}
}

func TestJSONLAppendListAndReopen(t *testing.T) {
	path := filepath.Join(tempDir(t), "audit.jsonl")
	j, err := OpenJSONL(path, 0)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if _, err := j.AppendDeployment(context.Background(), Deployment{
			Project: "demo", Action: "deploy", ResponseJSON: fmt.Sprintf(`{"n":%d}`, i),
		}); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := j.ListDeployments(context.Background(), "demo", 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 || rows[0].ID != 3 || rows[1].ID != 2 {
		t.Fatalf("rows = %+v", rows)
	}
	if _, err := j.GetIntegration(context.Background(), "demo"); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("err = %v", err)
	}
	if j.Authoritative() {
		t.Fatal("jsonl must not be authoritative")
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}

	j2, err := OpenJSONL(path, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer j2.Close()
	id, err := j2.AppendDeployment(context.Background(), Deployment{Project: "demo", Action: "ensure"})
	if err != nil {
		t.Fatal(err)
	}
	if id != 4 {
		t.Fatalf("id after reopen = %d, want 4", id)
	}
}

func TestJSONLReportsCorruptFile(t *testing.T) {
	path := filepath.Join(tempDir(t), "audit.jsonl")
	if err := os.WriteFile(path, []byte("not-json\nstill-not-json\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	j, err := OpenJSONL(path, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	if _, err := j.ListDeployments(context.Background(), "", 10); err == nil {
		t.Fatal("expected an error for a fully corrupt audit file")
	}
}

func TestJSONLRotation(t *testing.T) {
	dir := tempDir(t)
	path := filepath.Join(dir, "audit.jsonl")
	j, err := OpenJSONL(path, 200)
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	for i := 0; i < 5; i++ {
		if _, err := j.AppendDeployment(context.Background(), Deployment{
			Project: "demo", Action: strings.Repeat("x", 100),
		}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(path + ".1"); err != nil {
		t.Fatalf("rotated file missing: %v", err)
	}
}

// --- fake database/sql driver -------------------------------------------------

type fakeDriver struct {
	respond   func(query string, args []driver.NamedValue) ([]string, [][]driver.Value, error)
	exec      func(query string, args []driver.NamedValue) (driver.Result, error)
	beginErr  error
	commitErr error
	mu        sync.Mutex
	queries   []string
	args      [][]driver.NamedValue
	execs     []string
	execArgs  [][]driver.NamedValue
	begins    int
	commits   int
	rollbacks int
}

func (d *fakeDriver) Open(string) (driver.Conn, error) { return &fakeConn{d: d}, nil }

type fakeConn struct{ d *fakeDriver }

type fakeTx struct{ d *fakeDriver }

func (t *fakeTx) Commit() error {
	t.d.mu.Lock()
	defer t.d.mu.Unlock()
	t.d.commits++
	return t.d.commitErr
}

func (t *fakeTx) Rollback() error {
	t.d.mu.Lock()
	defer t.d.mu.Unlock()
	t.d.rollbacks++
	return nil
}

type fakeResult struct{ affected int64 }

func (r fakeResult) LastInsertId() (int64, error) { return 0, nil }
func (r fakeResult) RowsAffected() (int64, error) { return r.affected, nil }

func rowsResult(n int64) driver.Result { return fakeResult{affected: n} }

func (c *fakeConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("prepare not supported")
}
func (c *fakeConn) Close() error { return nil }
func (c *fakeConn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}
func (c *fakeConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	c.d.mu.Lock()
	c.d.begins++
	err := c.d.beginErr
	c.d.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return &fakeTx{d: c.d}, nil
}
func (c *fakeConn) ExecContext(_ context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	c.d.mu.Lock()
	c.d.execs = append(c.d.execs, query)
	c.d.execArgs = append(c.d.execArgs, args)
	fn := c.d.exec
	c.d.mu.Unlock()
	if fn == nil {
		return nil, fmt.Errorf("unexpected exec %s", query)
	}
	return fn(query, args)
}

func (c *fakeConn) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	c.d.mu.Lock()
	c.d.queries = append(c.d.queries, query)
	c.d.args = append(c.d.args, args)
	c.d.mu.Unlock()
	cols, rows, err := c.d.respond(query, args)
	if err != nil {
		return nil, err
	}
	return &fakeRows{cols: cols, rows: rows}, nil
}

type fakeRows struct {
	cols []string
	rows [][]driver.Value
	i    int
}

func (r *fakeRows) Columns() []string { return r.cols }
func (r *fakeRows) Close() error      { return nil }
func (r *fakeRows) Next(dest []driver.Value) error {
	if r.i >= len(r.rows) {
		return io.EOF
	}
	copy(dest, r.rows[r.i])
	r.i++
	return nil
}

var fakeSeq atomic.Int64

func newFakeDB(t *testing.T, respond func(string, []driver.NamedValue) ([]string, [][]driver.Value, error)) (*sql.DB, *fakeDriver) {
	t.Helper()
	d := &fakeDriver{respond: respond}
	name := fmt.Sprintf("komodo-agent-fake-%d", fakeSeq.Add(1))
	sql.Register(name, d)
	db, err := sql.Open(name, "fake")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db, d
}

func TestPostgresPingAndList(t *testing.T) {
	db, fake := newFakeDB(t, func(query string, _ []driver.NamedValue) ([]string, [][]driver.Value, error) {
		switch {
		case strings.Contains(query, "select 1"):
			return []string{"?column?"}, [][]driver.Value{{int64(1)}}, nil
		case strings.Contains(query, "from cloudiff_executor.deployments"):
			cols := []string{"id", "created_at", "project", "tenant", "actor", "action", "status",
				"stack_id", "stack_name", "repo_id", "repo_name", "message", "request_json", "response_json"}
			return cols, [][]driver.Value{{
				int64(9), "2026-12-13T00:00:00-0300", "demo", nil, "ops", "ensure", "ok",
				"s1", "cloudif-demo", nil, nil, "done", `{"a":1}`, `{"ok":true}`,
			}}, nil
		default:
			return nil, nil, fmt.Errorf("unexpected query %s", query)
		}
	})
	p := NewPostgresWithDB(db)
	if err := p.Ping(context.Background()); err != nil {
		t.Fatal(err)
	}
	rows, err := p.ListDeployments(context.Background(), "demo", 500)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].ID != 9 || rows[0].Tenant != "" || rows[0].ResponseJSON != `{"ok":true}` {
		t.Fatalf("rows = %+v", rows)
	}
	if len(fake.args[1]) != 2 || fake.args[1][1].Value != int64(100) {
		t.Fatalf("args = %#v", fake.args[1])
	}
}

func TestPostgresIntegrationAndAppend(t *testing.T) {
	db, _ := newFakeDB(t, func(query string, args []driver.NamedValue) ([]string, [][]driver.Value, error) {
		switch {
		case strings.Contains(query, "from cloudiff_executor.integrations"):
			cols := []string{"project", "tenant", "repo_name", "repo_url", "stack_name", "stack_id",
				"repo_id", "server_id", "server_name", "status", "message", "updated_at",
				"public_number", "active_deploy", "runtime_template", "php_version"}
			return cols, [][]driver.Value{{
				"demo", nil, "cloudif-demo", "https://git/cloudif/cloudif-demo.git", "cloudif-demo", "s1",
				"r1", "srv", "Local", "ready", "", "2026-12-13",
				int64(1001), int64(4), "node22", "8.3",
			}}, nil
		case strings.Contains(query, "insert into cloudiff_executor.deployments"):
			if len(args) != 13 {
				return nil, nil, fmt.Errorf("expected 13 args, got %d", len(args))
			}
			return []string{"id"}, [][]driver.Value{{int64(42)}}, nil
		default:
			return nil, nil, fmt.Errorf("unexpected query %s", query)
		}
	})
	p := NewPostgresWithDB(db)
	i, err := p.GetIntegration(context.Background(), "demo")
	if err != nil || i.StackID != "s1" || i.ServerName != "Local" {
		t.Fatalf("integration = %+v err=%v", i, err)
	}
	id, err := p.AppendDeployment(context.Background(), Deployment{Project: "demo", Action: "ensure"})
	if err != nil || id != 42 {
		t.Fatalf("id = %d err=%v", id, err)
	}
}

func TestPostgresNotFound(t *testing.T) {
	db, _ := newFakeDB(t, func(string, []driver.NamedValue) ([]string, [][]driver.Value, error) {
		return []string{"project"}, nil, nil
	})
	p := NewPostgresWithDB(db)
	if _, err := p.GetIntegration(context.Background(), "x"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v", err)
	}
}

func TestOpenPostgresMissingDriver(t *testing.T) {
	_, err := OpenPostgres("definitely-not-registered", "postgres://x")
	if !errors.Is(err, ErrDriverNotAvailable) {
		t.Fatalf("err = %v", err)
	}
}

func TestAuditExtractRoundTrip(t *testing.T) {
	d := Deployment{Project: "demo", ResponseJSON: `{"data":{"_id":{"$oid":"abcdefabcdefabcdefabcdef"}}}`}
	raw, _ := json.Marshal(d)
	if !strings.Contains(string(raw), "abcdef") {
		t.Fatal("unexpected marshal")
	}
}
