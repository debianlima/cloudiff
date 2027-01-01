package sealed

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// wantFallbackDoc is the exact document produced by the legacy Python fallback
// dict, with created_at pinned to 1765660000. Do not reuse the production
// builder here: this literal is the contract.
const wantFallbackDoc = `{"project_slug":"atalhos-cloudif-iff1860746","sealed":true,"activation_allowed":false,"production_effects_enabled":false,"active_release_id":null,"artifact_alias_attached":false,"published_ports":[],"created_at":1765660000}`

func newTestStore(t *testing.T, content string, create bool) *Store {
	t.Helper()
	path := filepath.Join(t.TempDir(), "state.json")
	if create {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatalf("write state: %v", err)
		}
	}
	store := NewStore(path)
	store.now = func() time.Time { return time.Unix(1765660000, 0) }
	return store
}

func TestReadMissingFileFallsBack(t *testing.T) {
	store := newTestStore(t, "", false)

	snap := store.Read()
	if snap.Err != nil {
		t.Fatalf("missing state file must not be an error, got %v", snap.Err)
	}
	if snap.Source != SourceFallback {
		t.Fatalf("source = %q, want %q", snap.Source, SourceFallback)
	}
	if string(snap.Raw) != wantFallbackDoc {
		t.Fatalf("fallback document mismatch\n got: %s\nwant: %s", snap.Raw, wantFallbackDoc)
	}
}

func TestReadFilePreservesOrderAndCompacts(t *testing.T) {
	content := `{
  "project_slug": "atalhos-cloudif-iff1860746",
  "sealed": true,
  "note": "a < b & c",
  "published_ports": [],
  "active_release_id": "rel_0001"
}`
	store := newTestStore(t, content, true)

	snap := store.Read()
	if snap.Err != nil {
		t.Fatalf("unexpected error: %v", snap.Err)
	}
	if snap.Source != SourceFile {
		t.Fatalf("source = %q, want %q", snap.Source, SourceFile)
	}
	want := `{"project_slug":"atalhos-cloudif-iff1860746","sealed":true,"note":"a < b & c","published_ports":[],"active_release_id":"rel_0001"}`
	if string(snap.Raw) != want {
		t.Fatalf("document mismatch\n got: %s\nwant: %s", snap.Raw, want)
	}
}

func TestReadInvalidFileFallsBack(t *testing.T) {
	store := newTestStore(t, `{"sealed":`, true)

	snap := store.Read()
	if !errors.Is(snap.Err, ErrStateInvalid) {
		t.Fatalf("error = %v, want ErrStateInvalid", snap.Err)
	}
	if snap.Source != SourceFallback {
		t.Fatalf("source = %q, want %q", snap.Source, SourceFallback)
	}
	if string(snap.Raw) != wantFallbackDoc {
		t.Fatalf("fallback document mismatch: %s", snap.Raw)
	}
}

func TestReadEmptyFileFallsBack(t *testing.T) {
	store := newTestStore(t, "", true)

	snap := store.Read()
	if !errors.Is(snap.Err, ErrStateInvalid) {
		t.Fatalf("error = %v, want ErrStateInvalid", snap.Err)
	}
}

func TestReadOversizedFileFallsBack(t *testing.T) {
	store := newTestStore(t, `"`+strings.Repeat("a", maxStateBytes)+`"`, true)

	snap := store.Read()
	if !errors.Is(snap.Err, ErrStateTooLarge) {
		t.Fatalf("error = %v, want ErrStateTooLarge", snap.Err)
	}
	if len(snap.Raw) >= maxStateBytes {
		t.Fatalf("fallback returned %d bytes", len(snap.Raw))
	}
}

func TestReadDirectoryFallsBack(t *testing.T) {
	store := NewStore(t.TempDir())

	snap := store.Read()
	if snap.Err == nil {
		t.Fatal("reading a directory must report an error")
	}
	if snap.Source != SourceFallback {
		t.Fatalf("source = %q, want %q", snap.Source, SourceFallback)
	}
}

func TestReadNonObjectDocumentPassesThrough(t *testing.T) {
	// The Python service loaded any JSON value (json.load) and echoed it.
	store := newTestStore(t, "null", true)

	snap := store.Read()
	if snap.Err != nil {
		t.Fatalf("unexpected error: %v", snap.Err)
	}
	if string(snap.Raw) != "null" {
		t.Fatalf("document = %s, want null", snap.Raw)
	}
}

func TestStoreNeverWrites(t *testing.T) {
	store := newTestStore(t, `{"sealed":true}`, true)
	before, err := os.Stat(store.Path())
	if err != nil {
		t.Fatal(err)
	}

	for range 10 {
		_ = store.Read()
	}

	after, err := os.Stat(store.Path())
	if err != nil {
		t.Fatal(err)
	}
	if !after.ModTime().Equal(before.ModTime()) || after.Size() != before.Size() {
		t.Fatalf("state file changed: %v/%d -> %v/%d", before.ModTime(), before.Size(), after.ModTime(), after.Size())
	}
}
