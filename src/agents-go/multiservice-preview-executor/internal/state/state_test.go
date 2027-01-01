package state

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func samplePreview(id, status string, expires, updated int64) Preview {
	return Preview{
		PreviewID:      id,
		ProjectSlug:    "project-a",
		BuildJobID:     "build_222222222222222222222222",
		PlanDigest:     "3333333333333333333333333333333333333333333333333333333333333333",
		ConfigRevision: 1,
		ArchiveSHA256:  "4444444444444444444444444444444444444444444444444444444444444444",
		Status:         status,
		Services: []Service{{
			Service:           "web",
			ImageID:           "sha256:" + "5555555555555555555555555555555555555555555555555555555555555555",
			ApplicationDigest: "6666666666666666666666666666666666666666666666666666666666666666",
			Port:              8080,
			Healthcheck:       "/",
			ContainerName:     "cloudif-pv-x-web",
			ContainerID:       "ctr-1",
			HostPort:          41000,
			ImageValidation:   map[string]any{"user": "65532:65532"},
		}},
		Routes:    []Route{{PathPrefix: "/", Service: "web"}},
		Error:     map[string]any{},
		CreatedAt: 100,
		ExpiresAt: expires,
		UpdatedAt: updated,
	}
}

func TestMemoryStoreRoundTripAndClone(t *testing.T) {
	store := NewMemory()
	ctx := context.Background()
	row := samplePreview("pv_1", "running", 200, 100)
	if err := store.Put(ctx, row); err != nil {
		t.Fatalf("put: %v", err)
	}
	got, found, err := store.Get(ctx, "pv_1")
	if err != nil || !found {
		t.Fatalf("get: found=%v err=%v", found, err)
	}
	got.Services[0].Service = "mutated"
	got.Error["code"] = "mutated"
	again, _, _ := store.Get(ctx, "pv_1")
	if again.Services[0].Service != "web" || len(again.Error) != 0 {
		t.Fatalf("store returned aliased data: %+v", again)
	}
	counts, err := store.Counts(ctx)
	if err != nil || counts["running"] != 1 {
		t.Fatalf("counts: %v %v", counts, err)
	}
}

func TestMemoryStoreExpiryAndPrune(t *testing.T) {
	store := NewMemory()
	ctx := context.Background()
	_ = store.Put(ctx, samplePreview("pv_running", "running", 100, 100))
	_ = store.Put(ctx, samplePreview("pv_failed", "failed", 100, 100))
	_ = store.Put(ctx, samplePreview("pv_deleted", "deleted", 100, 10))

	expired, err := store.ListExpired(ctx, 1000)
	if err != nil || len(expired) != 1 || expired[0].PreviewID != "pv_running" {
		t.Fatalf("expired: %v %v", expired, err)
	}
	removed, err := store.PruneTerminal(ctx, 50)
	if err != nil || removed != 1 {
		t.Fatalf("prune: %d %v", removed, err)
	}
	if _, found, _ := store.Get(ctx, "pv_deleted"); found {
		t.Fatalf("deleted row was not pruned")
	}
	if _, found, _ := store.Get(ctx, "pv_failed"); !found {
		t.Fatalf("recent terminal row must be retained")
	}
}

func TestFileStorePersistsAcrossReopen(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "previews.json")
	ctx := context.Background()

	store, err := NewFile(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if err := store.Put(ctx, samplePreview("pv_1", "running", 500, 100)); err != nil {
		t.Fatalf("put: %v", err)
	}
	if err := store.Put(ctx, samplePreview("pv_2", "failed", 500, 100)); err != nil {
		t.Fatalf("put: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("stat: %v", err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("state file mode = %o, want 600", info.Mode().Perm())
		}
	}
	if matches, _ := filepath.Glob(filepath.Join(dir, ".previews-*.tmp")); len(matches) != 0 {
		t.Fatalf("temporary files were left behind: %v", matches)
	}

	reopened, err := NewFile(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	row, found, err := reopened.Get(ctx, "pv_1")
	if err != nil || !found {
		t.Fatalf("get after reopen: found=%v err=%v", found, err)
	}
	if row.Services[0].HostPort != 41000 || row.Services[0].ImageValidation["user"] != "65532:65532" {
		t.Fatalf("internal fields were not persisted: %+v", row.Services[0])
	}
	counts, err := reopened.Counts(ctx)
	if err != nil || counts["running"] != 1 || counts["failed"] != 1 {
		t.Fatalf("counts after reopen: %v %v", counts, err)
	}
}

func TestFileStoreRejectsCorruptDocument(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "previews.json")
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, err := NewFile(path); err == nil {
		t.Fatalf("corrupt state must fail closed")
	}
	if err := os.WriteFile(path, []byte(`{"version":99,"previews":{}}`), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, err := NewFile(path); err == nil {
		t.Fatalf("unknown format version must fail closed")
	}
}

func TestFileStorePrunesTerminalRows(t *testing.T) {
	dir := t.TempDir()
	store, err := NewFile(filepath.Join(dir, "previews.json"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	ctx := context.Background()
	_ = store.Put(ctx, samplePreview("pv_old", "deleted", 100, 10))
	_ = store.Put(ctx, samplePreview("pv_new", "deleted", 100, 90))
	_ = store.Put(ctx, samplePreview("pv_run", "running", 100, 10))
	removed, err := store.PruneTerminal(ctx, 50)
	if err != nil || removed != 1 {
		t.Fatalf("prune: %d %v", removed, err)
	}
	if _, found, _ := store.Get(ctx, "pv_run"); !found {
		t.Fatalf("running row must survive pruning")
	}
}

func TestFileStoreListExpiredAndPath(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "previews.json")
	store, err := NewFile(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if store.Path() != path {
		t.Fatalf("unexpected path: %s", store.Path())
	}
	ctx := context.Background()
	_ = store.Put(ctx, samplePreview("pv_running", "running", 100, 100))
	_ = store.Put(ctx, samplePreview("pv_failed", "failed", 100, 100))

	expired, err := store.ListExpired(ctx, 1000)
	if err != nil || len(expired) != 1 || expired[0].PreviewID != "pv_running" {
		t.Fatalf("expired: %v %v", expired, err)
	}
	if live, err := store.ListExpired(ctx, 50); err != nil || len(live) != 0 {
		t.Fatalf("non-expired rows returned: %v %v", live, err)
	}
}
