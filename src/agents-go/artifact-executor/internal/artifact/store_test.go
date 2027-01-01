package artifact

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestFileStoreLifecycle(t *testing.T) {
	root := t.TempDir()
	store := NewFileStore(root)
	ctx := context.Background()
	buildID := "01234567-89ab-cdef-0123-456789abcdef"
	start := time.Unix(1765000000, 0)

	if _, found, err := store.Get(ctx, buildID); err != nil || found {
		t.Fatalf("unknown build: found=%v err=%v", found, err)
	}
	if err := store.Reserve(ctx, buildID, testSlug, start); err != nil {
		t.Fatalf("Reserve: %v", err)
	}
	record, found, err := store.Get(ctx, buildID)
	if err != nil || !found {
		t.Fatalf("Get after reserve: %v %v", found, err)
	}
	if record.Status != "running" || record.ProjectSlug != testSlug || record.Log != "reserved\n" || record.Result != nil {
		t.Fatalf("reserved record drifted: %+v", record)
	}
	result := map[string]any{"ok": true, "idempotent": false}
	if err := store.Finish(ctx, buildID, "succeeded", result, "log\n", start.Add(time.Minute)); err != nil {
		t.Fatalf("Finish: %v", err)
	}
	record, _, _ = store.Get(ctx, buildID)
	if record.Status != "succeeded" {
		t.Fatalf("status: %s", record.Status)
	}
	if record.CreatedAt != start.Unix() || record.UpdatedAt != start.Add(time.Minute).Unix() {
		t.Fatalf("timestamps: %+v", record)
	}
	var decoded map[string]any
	if err := json.Unmarshal(record.Result, &decoded); err != nil {
		t.Fatalf("result json: %v", err)
	}
	if decoded["ok"] != true {
		t.Fatalf("result: %v", decoded)
	}
	raw, err := os.ReadFile(store.path(buildID))
	if err != nil {
		t.Fatalf("read evidence: %v", err)
	}
	if !strings.Contains(string(raw), `"status":"succeeded"`) {
		t.Fatalf("evidence file: %s", raw)
	}
	if runtime.GOOS != "windows" {
		info, _ := os.Stat(store.path(buildID))
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("evidence permissions: %v", info.Mode())
		}
	}
}

func TestFileStoreImportRecordAndList(t *testing.T) {
	root := t.TempDir()
	store := NewFileStore(root)
	ctx := context.Background()
	first := Record{
		BuildID: "01234567-89ab-cdef-0123-456789abcdef", ProjectSlug: testSlug,
		Status: "succeeded", CreatedAt: 1765000000, UpdatedAt: 1765000100,
		Result: json.RawMessage(`{"ok":true}`), Log: "legacy log\n",
	}
	second := Record{
		BuildID: "fedcba98-7654-3210-fedc-ba9876543210", ProjectSlug: testSlug,
		Status: "running", CreatedAt: 1765000200, UpdatedAt: 1765000200,
	}
	if changed, err := store.ImportRecord(ctx, second, false); err != nil || !changed {
		t.Fatalf("import second: changed=%v err=%v", changed, err)
	}
	if changed, err := store.ImportRecord(ctx, first, false); err != nil || !changed {
		t.Fatalf("import first: changed=%v err=%v", changed, err)
	}
	if changed, err := store.ImportRecord(ctx, first, false); err != nil || changed {
		t.Fatalf("import duplicate must be kept: changed=%v err=%v", changed, err)
	}
	records, err := store.Records(ctx)
	if err != nil {
		t.Fatalf("Records: %v", err)
	}
	if len(records) != 2 || records[0].BuildID != first.BuildID || records[1].BuildID != second.BuildID {
		t.Fatalf("records not ordered by created_at: %+v", records)
	}
	if records[0].Status != "succeeded" || string(records[0].Result) != `{"ok":true}` || records[0].Log != "legacy log\n" {
		t.Fatalf("imported record drifted: %+v", records[0])
	}
	if records[1].Result != nil {
		t.Fatalf("running import must keep result nil: %s", records[1].Result)
	}
	info, err := os.Stat(store.path(first.BuildID))
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("imported evidence permissions: %v", info.Mode())
	}
	if changed, err := store.ImportRecord(ctx, Record{
		BuildID: first.BuildID, ProjectSlug: testSlug, Status: "failed",
		CreatedAt: 1, UpdatedAt: 2,
	}, true); err != nil || !changed {
		t.Fatalf("forced overwrite: changed=%v err=%v", changed, err)
	}
	record, _, _ := store.Get(ctx, first.BuildID)
	if record.Status != "failed" || record.Result != nil {
		t.Fatalf("overwrite drifted: %+v", record)
	}
}

func TestFileStoreImportRejectsInvalidRecords(t *testing.T) {
	store := NewFileStore(t.TempDir())
	ctx := context.Background()
	cases := []Record{
		{BuildID: "nope", Status: "succeeded"},
		{BuildID: "01234567-89ab-cdef-0123-456789abcdef", Status: "pending"},
		{BuildID: "01234567-89ab-cdef-0123-456789abcdef", Status: "succeeded", Result: json.RawMessage(`{`)},
	}
	for index, record := range cases {
		if _, err := store.ImportRecord(ctx, record, false); err == nil {
			t.Fatalf("case %d accepted", index)
		}
	}
	records, err := store.Records(ctx)
	if err != nil || len(records) != 0 {
		t.Fatalf("invalid imports wrote evidence: %d %v", len(records), err)
	}
}

func TestFileStoreRecordsRejectCorruptEvidence(t *testing.T) {
	root := t.TempDir()
	store := NewFileStore(root)
	ctx := context.Background()
	dir := filepath.Join(root, "results")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	cases := map[string]string{
		"01234567-89ab-cdef-0123-456789abcdef": `{"build_id":"fedcba98-7654-3210-fedc-ba9876543210","status":"succeeded"}`,
		"fedcba98-7654-3210-fedc-ba9876543210": `{"build_id":"fedcba98-7654-3210-fedc-ba9876543210","status":"pending"}`,
		"11111111-2222-3333-4444-555555555555": `{"build_id":"11111111-2222-3333-4444-555555555555","status":"succeeded","result_json":{}}`,
	}
	for name, content := range cases {
		if err := os.WriteFile(filepath.Join(dir, name+".json"), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.Records(ctx); err == nil {
		t.Fatal("corrupt evidence accepted")
	}
	// A non-uuid note in the directory must be ignored, not treated as corrupt.
	if err := os.WriteFile(filepath.Join(dir, "README.txt"), []byte("operator note"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Records(ctx); err == nil {
		t.Fatal("corrupt evidence accepted after note")
	}
}

func TestMemoryStoreLifecycle(t *testing.T) {
	store := NewMemoryStore()
	ctx := context.Background()
	start := time.Unix(1765000000, 0)
	if err := store.Reserve(ctx, "b1", testSlug, start); err != nil {
		t.Fatalf("Reserve: %v", err)
	}
	record, found, _ := store.Get(ctx, "b1")
	if !found || record.Status != "running" {
		t.Fatalf("reserve: %+v found=%v", record, found)
	}
	if err := store.Finish(ctx, "b1", "blocked", map[string]any{"ok": false}, "log", start); err != nil {
		t.Fatalf("Finish: %v", err)
	}
	record, _, _ = store.Get(ctx, "b1")
	if record.Status != "blocked" || len(record.Result) == 0 {
		t.Fatalf("finish: %+v", record)
	}
	if record.CreatedAt != start.Unix() {
		t.Fatalf("created_at must be preserved: %d", record.CreatedAt)
	}
}

func TestFileStoreRejectsInvalidIdentityAndStatus(t *testing.T) {
	store := NewFileStore(t.TempDir())
	ctx := context.Background()
	now := time.Unix(1765000000, 0)
	if _, _, err := store.Get(ctx, "../escape"); err == nil {
		t.Fatal("Get accepted path traversal build_id")
	}
	if err := store.Reserve(ctx, "../escape", testSlug, now); err == nil {
		t.Fatal("Reserve accepted invalid build_id")
	}
	valid := "01234567-89ab-cdef-0123-456789abcdef"
	if err := store.Reserve(ctx, valid, "../bad", now); err == nil {
		t.Fatal("Reserve accepted invalid project_slug")
	}
	if err := store.Finish(ctx, valid, "pending", nil, "", now); err == nil {
		t.Fatal("Finish accepted invalid status")
	}
	if err := store.Finish(ctx, "../escape", "succeeded", nil, "", now); err == nil {
		t.Fatal("Finish accepted invalid build_id")
	}
	if _, err := os.Stat(filepath.Join(store.Root, "results")); !os.IsNotExist(err) {
		t.Fatalf("rejected calls wrote evidence: %v", err)
	}
}
