package legacy

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cloudiff/artifact-executor/internal/artifact"
)

const (
	succeededID = "01234567-89ab-cdef-0123-456789abcdef"
	blockedID   = "fedcba98-7654-3210-fedc-ba9876543210"
	runningID   = "11111111-2222-3333-4444-555555555555"
)

func text(value string) *string { return &value }

func sampleRows() []Row {
	return []Row{
		{
			BuildID: succeededID, ProjectSlug: "validacao-botao-cloudif-iff1860746",
			Status: "succeeded", CreatedAt: 1765000000, UpdatedAt: 1765000100,
			ResultJSON: text(`{"ok": true, "artifact_image_id": "sha256:aa"}`),
			LogText:    text("$ docker build ...\n"),
		},
		{
			BuildID: blockedID, ProjectSlug: "atalhos-cloudif-iff1860746",
			Status: "blocked", CreatedAt: 1765000200, UpdatedAt: 1765000300,
			ResultJSON: nil, LogText: nil,
		},
	}
}

func TestRecordsPreserveLegacyRows(t *testing.T) {
	records, err := Records(sampleRows())
	if err != nil {
		t.Fatalf("Records: %v", err)
	}
	if len(records) != 2 {
		t.Fatalf("records: %d", len(records))
	}
	if records[0].BuildID != succeededID || records[0].Status != "succeeded" ||
		records[0].CreatedAt != 1765000000 || records[0].UpdatedAt != 1765000100 {
		t.Fatalf("first record drifted: %+v", records[0])
	}
	if string(records[0].Result) != `{"ok":true,"artifact_image_id":"sha256:aa"}` {
		t.Fatalf("result not compacted: %s", records[0].Result)
	}
	if records[1].Result != nil {
		t.Fatalf("null result must stay nil: %s", records[1].Result)
	}
	if records[1].Log != "" {
		t.Fatalf("null log must be empty: %q", records[1].Log)
	}
	// Records are ordered by created_at, which sampleRows already satisfies.
	if records[0].CreatedAt > records[1].CreatedAt {
		t.Fatalf("records not sorted by created_at")
	}
}

func TestRecordsRejectInvalidSnapshots(t *testing.T) {
	cases := []struct {
		name string
		rows []Row
		want string
	}{
		{"build id", []Row{{BuildID: "nope", ProjectSlug: "proj", Status: "succeeded", CreatedAt: 1, UpdatedAt: 1}}, "invalid build_id"},
		{"status", []Row{{BuildID: succeededID, ProjectSlug: "proj", Status: "pending", CreatedAt: 1, UpdatedAt: 1}}, "invalid status"},
		{"slug", []Row{{BuildID: succeededID, ProjectSlug: "Proj!", Status: "succeeded", CreatedAt: 1, UpdatedAt: 1}}, "invalid project_slug"},
		{"timestamps", []Row{{BuildID: succeededID, ProjectSlug: "proj", Status: "succeeded", CreatedAt: 0, UpdatedAt: 0}}, "invalid timestamps"},
		{"inverted timestamps", []Row{{BuildID: succeededID, ProjectSlug: "proj", Status: "succeeded", CreatedAt: 10, UpdatedAt: 5}}, "invalid timestamps"},
		{"duplicate", []Row{
			{BuildID: succeededID, ProjectSlug: "proj", Status: "succeeded", CreatedAt: 1, UpdatedAt: 1},
			{BuildID: succeededID, ProjectSlug: "proj", Status: "failed", CreatedAt: 2, UpdatedAt: 2},
		}, "duplicate build_id"},
		{"result json", []Row{{BuildID: succeededID, ProjectSlug: "proj", Status: "succeeded", CreatedAt: 1, UpdatedAt: 1, ResultJSON: text(`{"ok":`)}}, "result_json"},
		{"empty result json", []Row{{BuildID: succeededID, ProjectSlug: "proj", Status: "succeeded", CreatedAt: 1, UpdatedAt: 1, ResultJSON: text("   ")}}, "result_json is empty"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			_, err := Records(testCase.rows)
			if err == nil || !strings.Contains(err.Error(), testCase.want) {
				t.Fatalf("want error containing %q, got %v", testCase.want, err)
			}
		})
	}
}

func TestLoadRowsEmptyAndMalformed(t *testing.T) {
	dir := t.TempDir()
	empty := filepath.Join(dir, "empty.json")
	if err := os.WriteFile(empty, []byte("\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	rows, err := LoadRows(empty)
	if err != nil || len(rows) != 0 {
		t.Fatalf("empty snapshot: rows=%v err=%v", rows, err)
	}
	broken := filepath.Join(dir, "broken.json")
	if err := os.WriteFile(broken, []byte("[{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadRows(broken); err == nil {
		t.Fatal("malformed snapshot accepted")
	}
	if _, err := LoadRows(filepath.Join(dir, "missing.json")); err == nil {
		t.Fatal("missing snapshot accepted")
	}
}

func TestExportSQLRecreatesLegacyTable(t *testing.T) {
	records, err := Records([]Row{
		{
			BuildID: succeededID, ProjectSlug: "validacao-botao-cloudif-iff1860746",
			Status: "succeeded", CreatedAt: 1765000000, UpdatedAt: 1765000100,
			ResultJSON: text(`{"ok":true,"note":"O'Brien"}`), LogText: text("log\n"),
		},
	})
	if err != nil {
		t.Fatalf("Records: %v", err)
	}
	sql, err := ExportSQL(records)
	if err != nil {
		t.Fatalf("ExportSQL: %v", err)
	}
	for _, expected := range []string{
		"PRAGMA journal_mode=WAL;",
		"BEGIN IMMEDIATE;",
		"DELETE FROM artifacts;",
		"INSERT INTO artifacts(build_id,project_slug,status,created_at,updated_at,result_json,log_text) VALUES ('" + succeededID + "'",
		"O''Brien",
		"COMMIT;",
	} {
		if !strings.Contains(sql, expected) {
			t.Fatalf("SQL missing %q:\n%s", expected, sql)
		}
	}
	if _, err := ExportSQL(nil); err == nil {
		t.Fatal("empty export must fail")
	}
}

func TestExportJSONRoundTrip(t *testing.T) {
	original, err := Records(sampleRows())
	if err != nil {
		t.Fatalf("Records: %v", err)
	}
	raw, err := ExportJSON(original)
	if err != nil {
		t.Fatalf("ExportJSON: %v", err)
	}
	path := filepath.Join(t.TempDir(), "snapshot.json")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	rows, err := LoadRows(path)
	if err != nil {
		t.Fatalf("LoadRows: %v", err)
	}
	restored, err := Records(rows)
	if err != nil {
		t.Fatalf("Records(round trip): %v", err)
	}
	if len(restored) != len(original) {
		t.Fatalf("round trip length: %d != %d", len(restored), len(original))
	}
	for index := range original {
		if !SameRecord(original[index], restored[index]) {
			t.Fatalf("record %d drifted:\nwant %+v\ngot  %+v", index, original[index], restored[index])
		}
	}
}

func TestSameRecordIgnoresJSONFormatting(t *testing.T) {
	left := artifact.Record{
		BuildID: succeededID, ProjectSlug: "proj", Status: "succeeded",
		CreatedAt: 1, UpdatedAt: 2, Result: json.RawMessage(`{"a": 1, "b": [2]}`), Log: "x",
	}
	right := artifact.Record{
		BuildID: succeededID, ProjectSlug: "proj", Status: "succeeded",
		CreatedAt: 1, UpdatedAt: 2, Result: json.RawMessage(`{"a":1,"b":[2]}`), Log: "x",
	}
	if !SameRecord(left, right) {
		t.Fatal("formatting-only difference reported as drift")
	}
	right.Status = "failed"
	if SameRecord(left, right) {
		t.Fatal("status difference not detected")
	}
	right.Status = "succeeded"
	right.Log = "y"
	if SameRecord(left, right) {
		t.Fatal("log difference not detected")
	}
}

func TestSummarize(t *testing.T) {
	records := []artifact.Record{
		{BuildID: runningID, ProjectSlug: "p", Status: "running", CreatedAt: 30, UpdatedAt: 30},
		{BuildID: succeededID, ProjectSlug: "p", Status: "succeeded", CreatedAt: 10, UpdatedAt: 20, Result: json.RawMessage(`{"ok":true}`)},
		{BuildID: blockedID, ProjectSlug: "p", Status: "blocked", CreatedAt: 20, UpdatedAt: 20},
	}
	summary := Summarize(records)
	if summary.Total != 3 || summary.WithResult != 1 {
		t.Fatalf("summary: %+v", summary)
	}
	if summary.Oldest != 10 || summary.Newest != 30 {
		t.Fatalf("summary range: %+v", summary)
	}
	if got := FormatStatuses(summary); got != "blocked=1,running=1,succeeded=1" {
		t.Fatalf("statuses: %s", got)
	}
}

func TestExportRejectsInvalidSlug(t *testing.T) {
	records := []artifact.Record{{
		BuildID: succeededID, ProjectSlug: "Projeto Invalido!", Status: "succeeded",
		CreatedAt: 1, UpdatedAt: 1,
	}}
	if _, err := ExportSQL(records); err == nil || !strings.Contains(err.Error(), "invalid project_slug") {
		t.Fatalf("ExportSQL accepted invalid slug: %v", err)
	}
	if _, err := ExportJSON(records); err == nil || !strings.Contains(err.Error(), "invalid project_slug") {
		t.Fatalf("ExportJSON accepted invalid slug: %v", err)
	}
}
