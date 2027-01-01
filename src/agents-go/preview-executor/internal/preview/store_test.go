package preview

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func samplePreview(id string) Preview {
	return Preview{
		ID:                    id,
		ProjectSlug:           DefaultProjects[0],
		ContainerName:         ContainerName(id),
		URL:                   PreviewURL(DefaultPublicBaseURL, id),
		CreatedAt:             1_700_000_000,
		ExpiresAt:             1_700_003_600,
		Status:                StatusActive,
		SiteDigest:            hex64('b'),
		ArtifactImageID:       "sha256:" + hex64('a'),
		ImmutableSourceDigest: hex64('b'),
		SourceCommit:          hex40('c'),
	}
}

func TestMemoryStore(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryStore()
	if _, found, err := store.Get(ctx, "missing"); err != nil || found {
		t.Fatalf("get missing: found=%v err=%v", found, err)
	}
	p := samplePreview("prv_0123456789abcdef0123")
	if err := store.Save(ctx, p); err != nil {
		t.Fatalf("save: %v", err)
	}
	got, found, err := store.Get(ctx, p.ID)
	if err != nil || !found || got != p {
		t.Fatalf("get: got=%+v found=%v err=%v", got, found, err)
	}
	if err := store.UpdateStatus(ctx, p.ID, StatusRemoved); err != nil {
		t.Fatalf("update: %v", err)
	}
	got, _, _ = store.Get(ctx, p.ID)
	if got.Status != StatusRemoved {
		t.Errorf("status = %q", got.Status)
	}
	if err := store.UpdateStatus(ctx, "prv_aaaaaaaaaaaaaaaaaaaa", StatusRemoved); err != nil {
		t.Errorf("update missing must be a no-op: %v", err)
	}
}

func TestMemoryStoreListSorted(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryStore()
	b := samplePreview("prv_bbbbbbbbbbbbbbbbbbbb")
	a := samplePreview("prv_aaaaaaaaaaaaaaaaaaaa")
	_ = store.Save(ctx, b)
	_ = store.Save(ctx, a)
	list, err := store.List(ctx)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(list) != 2 || list[0].ID != a.ID || list[1].ID != b.ID {
		t.Fatalf("list = %+v", list)
	}
}

func TestFileStorePersistence(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "previews.json")
	store, err := OpenFileStore(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	p := samplePreview("prv_0123456789abcdef0123")
	if err := store.Save(ctx, p); err != nil {
		t.Fatalf("save: %v", err)
	}
	if err := store.UpdateStatus(ctx, p.ID, StatusRemoved); err != nil {
		t.Fatalf("update: %v", err)
	}

	reopened, err := OpenFileStore(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	got, found, err := reopened.Get(ctx, p.ID)
	if err != nil || !found {
		t.Fatalf("get after reopen: found=%v err=%v", found, err)
	}
	if got.Status != StatusRemoved {
		t.Errorf("status after reopen = %q", got.Status)
	}
	if got.SourceCommit != p.SourceCommit {
		t.Errorf("source commit after reopen = %q", got.SourceCommit)
	}
	list, err := reopened.List(ctx)
	if err != nil || len(list) != 1 {
		t.Fatalf("list = %v err=%v", list, err)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	// Windows does not model POSIX permission bits; the 0600 intent is
	// asserted where the platform supports it.
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Errorf("state file mode = %o, want 600", info.Mode().Perm())
	}
}

func TestFileStoreRejectsCorruptState(t *testing.T) {
	path := filepath.Join(t.TempDir(), "previews.json")
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenFileStore(path); err == nil {
		t.Fatal("expected parse error")
	}

	if err := os.WriteFile(path, []byte(`{"version":1,"previews":[{"id":"nope"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenFileStore(path); err == nil {
		t.Fatal("expected invalid id error")
	}
}

func TestOpenStoreSelection(t *testing.T) {
	store, err := OpenStore("")
	if err != nil {
		t.Fatalf("memory: %v", err)
	}
	if _, ok := store.(*MemoryStore); !ok {
		t.Fatalf("empty path = %T, want *MemoryStore", store)
	}
	store, err = OpenStore(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatalf("file: %v", err)
	}
	if _, ok := store.(*FileStore); !ok {
		t.Fatalf("path = %T, want *FileStore", store)
	}
	if _, err := OpenStore("  "); err != nil {
		t.Fatalf("blank path: %v", err)
	}
}

func TestImportLegacyJSON(t *testing.T) {
	dir := t.TempDir()
	exportPath := filepath.Join(dir, "previews-export.json")
	export := `[
	  {"id":"prv_0123456789abcdef0123","project_slug":"atalhos-cloudif-iff1860746",
	   "container_name":null,"url":null,"created_at":1700000000,"expires_at":1700003600,
	   "status":null,"site_digest":null,
	   "artifact_image_id":"sha256:` + hex64('a') + `",
	   "immutable_source_digest":"` + hex64('b') + `"}
	]`
	if err := os.WriteFile(exportPath, []byte(export), 0o600); err != nil {
		t.Fatal(err)
	}
	rows, err := LoadLegacyJSON(exportPath)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("rows = %d", len(rows))
	}
	if err := ValidateLegacyRows(rows); err != nil {
		t.Fatalf("validate: %v", err)
	}

	ctx := context.Background()
	store := NewMemoryStore()
	n, err := ImportLegacy(ctx, rows, store)
	if err != nil || n != 1 {
		t.Fatalf("import: n=%d err=%v", n, err)
	}
	got, found, _ := store.Get(ctx, "prv_0123456789abcdef0123")
	if !found {
		t.Fatal("imported record missing")
	}
	if got.ContainerName != "cloudif-prv-0123456789abcdef0123" {
		t.Errorf("container name = %q", got.ContainerName)
	}
	if got.URL != "https://cloudiff.duckdns.org/preview/prv_0123456789abcdef0123/" {
		t.Errorf("url = %q", got.URL)
	}
	if got.Status != StatusActive {
		t.Errorf("status = %q", got.Status)
	}
	if got.SiteDigest != got.ImmutableSourceDigest {
		t.Errorf("site digest = %q", got.SiteDigest)
	}
	if got.SourceCommit != "" {
		t.Errorf("source commit = %q", got.SourceCommit)
	}
}

func TestValidateLegacyRowsRejectsBadID(t *testing.T) {
	rows := []LegacyRow{{ID: "prv_bad"}}
	if err := ValidateLegacyRows(rows); err == nil {
		t.Fatal("expected error")
	}
}

func TestValidateLegacyRowsRejectsDuplicates(t *testing.T) {
	row := LegacyRow{ID: "prv_0123456789abcdef0123"}
	if err := ValidateLegacyRows([]LegacyRow{row, row}); err == nil {
		t.Fatal("expected duplicate error")
	}
}

func legacyExportFor(t *testing.T, rows ...LegacyRow) LegacyExport {
	t.Helper()
	raw, err := json.Marshal(rows)
	if err != nil {
		t.Fatalf("encode export: %v", err)
	}
	sum := sha256.Sum256(raw)
	return LegacyExport{Rows: rows, SHA256: hex.EncodeToString(sum[:])}
}

func TestLoadLegacyExportDigest(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "export.json")
	body := `[{"id":"prv_0123456789abcdef0123"}]`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	export, err := LoadLegacyExport(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	want := sha256.Sum256([]byte(body))
	if export.SHA256 != hex.EncodeToString(want[:]) {
		t.Errorf("digest = %q", export.SHA256)
	}
	if len(export.Rows) != 1 {
		t.Errorf("rows = %d", len(export.Rows))
	}
}

func TestImportLegacyFileWritesAtomically(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "nested", "state.json")
	export := legacyExportFor(t,
		LegacyRow{ID: "prv_0123456789abcdef0123"},
		LegacyRow{ID: "prv_0123456789abcdef0124"},
	)

	result, err := ImportLegacyFile(ctx, path, export, ImportOptions{Expect: 2})
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	if result.Rows != 2 || result.Imported != 2 || result.Added != 2 || result.Total != 2 {
		t.Errorf("result = %+v", result)
	}
	if result.ExportSHA256 != export.SHA256 {
		t.Errorf("digest = %q, want %q", result.ExportSHA256, export.SHA256)
	}
	store, err := OpenFileStore(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if list, _ := store.List(ctx); len(list) != 2 {
		t.Fatalf("previews = %d", len(list))
	}
	// No staging files may survive a successful import.
	entries, _ := os.ReadDir(filepath.Dir(path))
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".previews-") {
			t.Errorf("leftover temp file %s", entry.Name())
		}
	}
}

func TestImportLegacyFileRefusesNonEmptyState(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	first := legacyExportFor(t, LegacyRow{ID: "prv_0123456789abcdef0123"})
	if _, err := ImportLegacyFile(ctx, path, first, ImportOptions{}); err != nil {
		t.Fatalf("seed import: %v", err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	second := legacyExportFor(t, LegacyRow{ID: "prv_0123456789abcdef0124"})
	_, err = ImportLegacyFile(ctx, path, second, ImportOptions{})
	if err == nil || !strings.Contains(err.Error(), "already holds") {
		t.Fatalf("error = %v, want already holds", err)
	}
	after, _ := os.ReadFile(path)
	if !bytes.Equal(before, after) {
		t.Fatal("refused import changed the state file")
	}
}

func TestImportLegacyFileMerge(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	if _, err := ImportLegacyFile(ctx, path,
		legacyExportFor(t, LegacyRow{ID: "prv_0123456789abcdef0123"}), ImportOptions{}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	result, err := ImportLegacyFile(ctx, path,
		legacyExportFor(t,
			LegacyRow{ID: "prv_0123456789abcdef0123"},
			LegacyRow{ID: "prv_0123456789abcdef0124"},
		), ImportOptions{Merge: true})
	if err != nil {
		t.Fatalf("merge: %v", err)
	}
	if result.Added != 1 || result.Updated != 1 || result.Total != 2 {
		t.Errorf("result = %+v", result)
	}
}

func TestImportLegacyFileRejectsBeforeWriting(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	existing := legacyExportFor(t, LegacyRow{ID: "prv_0123456789abcdef0123"})
	if _, err := ImportLegacyFile(ctx, path, existing, ImportOptions{}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	before, _ := os.ReadFile(path)

	cases := []struct {
		name   string
		export LegacyExport
		opts   ImportOptions
		want   string
	}{
		{
			name:   "duplicate ids",
			export: legacyExportFor(t, LegacyRow{ID: "prv_0123456789abcdef0124"}, LegacyRow{ID: "prv_0123456789abcdef0124"}),
			want:   "duplicates",
		},
		{
			name:   "bad row",
			export: legacyExportFor(t, LegacyRow{ID: "prv_0123456789abcdef0124"}, LegacyRow{ID: "prv_BAD"}),
			want:   "invalid preview id",
		},
		{
			name:   "expect mismatch",
			export: legacyExportFor(t, LegacyRow{ID: "prv_0123456789abcdef0124"}),
			opts:   ImportOptions{Expect: 2, Merge: true},
			want:   "expected 2",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ImportLegacyFile(ctx, path, tc.export, tc.opts); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
			after, _ := os.ReadFile(path)
			if !bytes.Equal(before, after) {
				t.Fatal("rejected import changed the state file")
			}
		})
	}
}

func TestReplaceAllWriteFailureRollsBackSnapshot(t *testing.T) {
	dir := t.TempDir()
	blocker := filepath.Join(dir, "blocker")
	if err := os.WriteFile(blocker, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := samplePreview("prv_0123456789abcdef0123")
	store := &FileStore{path: filepath.Join(blocker, "state.json"), data: map[string]Preview{old.ID: old}}

	next := map[string]Preview{samplePreview("prv_0123456789abcdef0124").ID: samplePreview("prv_0123456789abcdef0124")}
	if err := store.replaceAll(next); err == nil {
		t.Fatal("expected persist error")
	}
	if len(store.data) != 1 || store.data[old.ID] != old {
		t.Fatalf("in-memory snapshot not rolled back: %+v", store.data)
	}
}
