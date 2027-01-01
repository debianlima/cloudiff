package state

import (
	"context"
	"errors"
	"strings"
	"testing"
)

type fakeSQLite struct {
	releases []byte
	state    []byte
	err      error
	queries  []string
}

func (f *fakeSQLite) QueryJSON(ctx context.Context, dbPath, query string) ([]byte, error) {
	f.queries = append(f.queries, query)
	if f.err != nil {
		return nil, f.err
	}
	if strings.Contains(query, "FROM releases") {
		return f.releases, nil
	}
	return f.state, nil
}

func TestImportSQLiteConvertsLegacyRows(t *testing.T) {
	runner := &fakeSQLite{
		releases: []byte(`[
			{"id":1,"execution_id":"exe_aaaaaaaaaaaaaaaaaaaaaaaa","project_slug":"atalhos-cloudif-iff1860746","image_id":"sha256:` + strings.Repeat("a", 64) + `","container_name":"cloudif-prod-h-aaaaaaaaaaaa","status":"standby","created_at":100,"activated_at":100,"removed_at":0,"previous_release_id":null,"health_sha256":"aa","result_json":"{\"ok\":true,\"status\":\"active\"}"},
			{"id":2,"execution_id":"exe_bbbbbbbbbbbbbbbbbbbbbbbb","project_slug":"atalhos-cloudif-iff1860746","image_id":"sha256:` + strings.Repeat("b", 64) + `","container_name":"cloudif-prod-h-bbbbbbbbbbbb","status":"active","created_at":"200","activated_at":"200","removed_at":"0","previous_release_id":"1","health_sha256":"bb","result_json":"{\"ok\":true}"}
		]`),
		state: []byte(`[{"key":"current_release_id","value":"2"}]`),
	}
	st, err := ImportSQLite(context.Background(), runner, "/legacy/state.sqlite3")
	if err != nil {
		t.Fatalf("ImportSQLite: %v", err)
	}
	if len(st.Releases) != 2 {
		t.Fatalf("releases = %d", len(st.Releases))
	}
	if st.Releases[1].CreatedAt != 200 {
		t.Fatalf("string numeric column not parsed: %+v", st.Releases[1])
	}
	if st.Releases[1].PreviousReleaseID == nil || *st.Releases[1].PreviousReleaseID != 1 {
		t.Fatalf("previous_release_id = %v", st.Releases[1].PreviousReleaseID)
	}
	if st.CurrentReleaseID == nil || *st.CurrentReleaseID != 2 {
		t.Fatalf("current = %v", st.CurrentReleaseID)
	}
	if string(st.Releases[0].Result) != `{"ok":true,"status":"active"}` {
		t.Fatalf("result_json = %s", st.Releases[0].Result)
	}
	if err := st.Validate(); err != nil {
		t.Fatalf("imported state invalid: %v", err)
	}
}

func TestImportSQLiteEmptyDatabase(t *testing.T) {
	runner := &fakeSQLite{releases: []byte(`[]`), state: []byte(`[]`)}
	st, err := ImportSQLite(context.Background(), runner, "db")
	if err != nil {
		t.Fatalf("ImportSQLite: %v", err)
	}
	if len(st.Releases) != 0 || st.CurrentReleaseID != nil {
		t.Fatalf("unexpected state: %+v", st)
	}
}

func TestImportSQLiteNullOutput(t *testing.T) {
	runner := &fakeSQLite{releases: []byte(""), state: []byte("null")}
	st, err := ImportSQLite(context.Background(), runner, "db")
	if err != nil {
		t.Fatalf("ImportSQLite: %v", err)
	}
	if len(st.Releases) != 0 {
		t.Fatalf("unexpected state: %+v", st)
	}
}

func TestImportSQLiteRejectsDanglingCurrent(t *testing.T) {
	runner := &fakeSQLite{
		releases: []byte(`[{"id":1,"execution_id":"exe_aaaaaaaaaaaaaaaaaaaaaaaa","project_slug":"p","image_id":"sha256:` + strings.Repeat("a", 64) + `","container_name":"c","status":"active","created_at":1,"activated_at":1,"removed_at":0,"previous_release_id":null,"health_sha256":"h","result_json":"{}"}]`),
		state:    []byte(`[{"key":"current_release_id","value":9}]`),
	}
	if _, err := ImportSQLite(context.Background(), runner, "db"); err == nil {
		t.Fatal("expected dangling current_release_id to fail")
	}
}

func TestImportSQLitePropagatesRunnerError(t *testing.T) {
	runner := &fakeSQLite{err: errors.New("sqlite3: not found")}
	if _, err := ImportSQLite(context.Background(), runner, "db"); err == nil {
		t.Fatal("expected runner error")
	}
}

func TestImportSQLiteIgnoresUnknownStateKeys(t *testing.T) {
	runner := &fakeSQLite{
		releases: []byte(`[]`),
		state:    []byte(`[{"key":"other","value":"1"},{"key":"current_release_id","value":null}]`),
	}
	st, err := ImportSQLite(context.Background(), runner, "db")
	if err != nil {
		t.Fatalf("ImportSQLite: %v", err)
	}
	if st.CurrentReleaseID != nil {
		t.Fatalf("current = %v", st.CurrentReleaseID)
	}
}
