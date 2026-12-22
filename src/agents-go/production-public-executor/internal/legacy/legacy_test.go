package legacy

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func sampleRows() ([]ReleaseRow, []StateRow) {
	one := int64(1)
	two := int64(2)
	releases := []ReleaseRow{
		{ID: 1, ExecutionID: "prd_a", ImageID: "sha256:1", ContainerName: "c1", Status: "standby", CreatedAt: 10, BodySHA256: "hash1", ResultJSON: `{"ok":true}`},
		{ID: 2, ExecutionID: "prd_b", ImageID: "sha256:2", ContainerName: "c2", Status: "active", CreatedAt: 20, PreviousReleaseID: &one, BodySHA256: "hash2", ResultJSON: `{"ok":true,"n":2}`},
		{ID: 3, ExecutionID: "prd_c", ImageID: "sha256:3", ContainerName: "c3", Status: "rolled_back", CreatedAt: 30, PreviousReleaseID: &two, BodySHA256: "hash3", ResultJSON: `{"ok":false}`},
	}
	return releases, []StateRow{{Key: "current_release_id", Value: "2"}, {Key: "other", Value: "ignored"}}
}

func TestBuildLedgerPreservesLegacyRows(t *testing.T) {
	releases, kv := sampleRows()
	l, err := BuildLedger(releases, kv)
	if err != nil {
		t.Fatalf("BuildLedger: %v", err)
	}
	if len(l.Releases) != 3 {
		t.Fatalf("releases = %d", len(l.Releases))
	}
	if l.CurrentReleaseID == nil || *l.CurrentReleaseID != 2 {
		t.Fatalf("current = %v", l.CurrentReleaseID)
	}
	if l.NextReleaseID != 4 {
		t.Fatalf("next = %d", l.NextReleaseID)
	}
	got := l.ReleaseByID(2)
	if got == nil || got.PreviousReleaseID == nil || *got.PreviousReleaseID != 1 {
		t.Fatalf("release 2: %+v", got)
	}
	if err := l.Validate(); err != nil {
		t.Fatalf("validate: %v", err)
	}
}

func TestBuildLedgerWithoutStateKeepsNilCurrent(t *testing.T) {
	releases, _ := sampleRows()
	l, err := BuildLedger(releases, nil)
	if err != nil {
		t.Fatal(err)
	}
	if l.CurrentReleaseID != nil {
		t.Fatalf("current = %v", l.CurrentReleaseID)
	}
}

func TestBuildLedgerRejectsInconsistentState(t *testing.T) {
	releases, _ := sampleRows()
	cases := [][]StateRow{
		{{Key: "current_release_id", Value: "99"}},
		{{Key: "current_release_id", Value: "abc"}},
		{{Key: "current_release_id", Value: "0"}},
	}
	for i, kv := range cases {
		if _, err := BuildLedger(releases, kv); err == nil {
			t.Fatalf("case %d accepted inconsistent state", i)
		}
	}

	dup := append([]ReleaseRow(nil), releases...)
	dup[1].ID = 1
	if _, err := BuildLedger(dup, nil); err == nil {
		t.Fatal("duplicate ids accepted")
	}

	emptyExec := append([]ReleaseRow(nil), releases...)
	emptyExec[0].ExecutionID = ""
	if _, err := BuildLedger(emptyExec, nil); err == nil {
		t.Fatal("empty execution id accepted")
	}
}

func TestExportSQLEscapesAndOrders(t *testing.T) {
	releases, kv := sampleRows()
	releases[2].ResultJSON = `{"note":"it's quoted"}`
	l, err := BuildLedger(releases, kv)
	if err != nil {
		t.Fatal(err)
	}
	sql, err := ExportSQL(l)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"BEGIN IMMEDIATE;",
		"DELETE FROM state;",
		"DELETE FROM releases;",
		"INSERT INTO releases(id,execution_id,image_id,container_name,status,created_at,previous_release_id,body_sha256,result_json) VALUES (1,'prd_a'",
		"VALUES (3,'prd_c'",
		`"it''s quoted"`,
		"INSERT INTO state(key,value) VALUES ('current_release_id','2');",
		"COMMIT;",
	} {
		if !strings.Contains(sql, want) {
			t.Fatalf("SQL missing %q:\n%s", want, sql)
		}
	}
	if strings.Index(sql, "VALUES (1,") > strings.Index(sql, "VALUES (3,") {
		t.Fatal("releases are not ordered by id")
	}
}

func TestExportSQLWithoutCurrentOmitsStateRow(t *testing.T) {
	releases, _ := sampleRows()
	l, err := BuildLedger(releases, nil)
	if err != nil {
		t.Fatal(err)
	}
	sql, err := ExportSQL(l)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(sql, "INSERT INTO state") {
		t.Fatalf("unexpected state row:\n%s", sql)
	}
}

func TestLoadJSONFiles(t *testing.T) {
	dir := t.TempDir()
	releasesPath := filepath.Join(dir, "releases.json")
	statePath := filepath.Join(dir, "state.json")
	if err := os.WriteFile(releasesPath, []byte(`[{"id":1,"execution_id":"prd_a","image_id":"sha256:1","container_name":"c","status":"active","created_at":1,"previous_release_id":null,"body_sha256":"h","result_json":"{}"}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(statePath, []byte(`[{"key":"current_release_id","value":"1"}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	releases, err := LoadReleases(releasesPath)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := LoadState(statePath)
	if err != nil {
		t.Fatal(err)
	}
	l, err := BuildLedger(releases, rows)
	if err != nil {
		t.Fatal(err)
	}
	if l.CurrentRelease() == nil || l.CurrentRelease().ExecutionID != "prd_a" {
		t.Fatalf("current: %+v", l.CurrentRelease())
	}
}
