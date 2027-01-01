package state

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNewLedgerIsValid(t *testing.T) {
	l := New()
	if err := l.Validate(); err != nil {
		t.Fatalf("new ledger invalid: %v", err)
	}
	if l.NextReleaseID != 1 {
		t.Fatalf("NextReleaseID = %d, want 1", l.NextReleaseID)
	}
	if l.CurrentRelease() != nil {
		t.Fatal("new ledger has a current release")
	}
}

func TestStoreRoundTrip(t *testing.T) {
	dir := t.TempDir()
	store := NewStore(dir)
	l, err := store.Load()
	if err != nil {
		t.Fatalf("load missing: %v", err)
	}
	id := l.ReserveReleaseID()
	prev := int64(0)
	if err := l.AddRelease(Release{
		ID:                id,
		ExecutionID:       "prd_0123456789abcdef01234567",
		ImageID:           "sha256:" + strings.Repeat("a", 64),
		ContainerName:     "cloudif-prod-public-0123456789ab",
		Status:            "active",
		CreatedAt:         100,
		PreviousReleaseID: &prev,
		BodySHA256:        "deadbeef",
		ResultJSON:        `{"ok":true}`,
	}); err != nil {
		t.Fatalf("add release: %v", err)
	}
	l.CurrentReleaseID = &id
	if err := store.Save(l); err != nil {
		t.Fatalf("save: %v", err)
	}

	got, err := store.Load()
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if got.CurrentRelease() == nil || got.CurrentRelease().ExecutionID != "prd_0123456789abcdef01234567" {
		t.Fatalf("current release not preserved: %+v", got.CurrentRelease())
	}
	if len(got.Releases) != 1 || got.Releases[0].ResultJSON != `{"ok":true}` {
		t.Fatalf("release not preserved: %+v", got.Releases)
	}
	if got.NextReleaseID != 2 {
		t.Fatalf("NextReleaseID = %d, want 2", got.NextReleaseID)
	}
}

func TestStoreWritesAtomicallyAndPrivately(t *testing.T) {
	dir := t.TempDir()
	store := NewStore(dir)
	if err := store.Save(New()); err != nil {
		t.Fatalf("save: %v", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".state-") {
			t.Fatalf("temporary file left behind: %s", e.Name())
		}
	}
	info, err := os.Stat(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() == 0 {
		t.Fatal("state file is empty")
	}
}

func TestStoreRejectsCorruptFile(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "state.json"), []byte("{not-json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewStore(dir).Load(); err == nil {
		t.Fatal("expected corrupt state to be rejected")
	}
}

func TestValidateRejectsDuplicateID(t *testing.T) {
	l := New()
	l.Releases = []Release{
		{ID: 1, ExecutionID: "a", ContainerName: "c1", Status: "active"},
		{ID: 1, ExecutionID: "b", ContainerName: "c2", Status: "standby"},
	}
	l.NextReleaseID = 2
	if err := l.Validate(); err == nil {
		t.Fatal("expected duplicate ids to be rejected")
	}
}

func TestValidateRejectsDuplicateExecutionAcrossPending(t *testing.T) {
	l := New()
	l.Releases = []Release{{ID: 1, ExecutionID: "prd_a", ContainerName: "c1", Status: "active"}}
	l.Pending = []Pending{{ExecutionID: "prd_a", ContainerName: "c2"}}
	l.NextReleaseID = 2
	if err := l.Validate(); err == nil {
		t.Fatal("expected duplicate execution id to be rejected")
	}
}

func TestValidateRejectsMissingCurrent(t *testing.T) {
	l := New()
	missing := int64(9)
	l.CurrentReleaseID = &missing
	if err := l.Validate(); err == nil {
		t.Fatal("expected missing current release to be rejected")
	}
}

func TestNormalizeRepairsNextID(t *testing.T) {
	l := New()
	l.Releases = []Release{{ID: 7, ExecutionID: "a", ContainerName: "c", Status: "active"}}
	l.NextReleaseID = 2
	l.Normalize()
	if l.NextReleaseID != 8 {
		t.Fatalf("NextReleaseID = %d, want 8", l.NextReleaseID)
	}
}

func TestReserveReleaseIDDoesNotReuse(t *testing.T) {
	l := New()
	if got := l.ReserveReleaseID(); got != 1 {
		t.Fatalf("first = %d", got)
	}
	if got := l.ReserveReleaseID(); got != 2 {
		t.Fatalf("second = %d", got)
	}
	if l.NextReleaseID != 3 {
		t.Fatalf("next = %d", l.NextReleaseID)
	}
}

func TestHistoryNewestFirstAndLimited(t *testing.T) {
	l := New()
	for i := int64(1); i <= 5; i++ {
		l.Releases = append(l.Releases, Release{ID: i, ExecutionID: string(rune('a' + i)), ContainerName: "c", Status: "standby"})
	}
	h := l.History(3)
	if len(h) != 3 {
		t.Fatalf("len = %d", len(h))
	}
	if h[0].ID != 5 || h[1].ID != 4 || h[2].ID != 3 {
		t.Fatalf("unexpected order: %+v", h)
	}
}

func TestPendingLifecycle(t *testing.T) {
	l := New()
	p := Pending{ExecutionID: "prd_x", ContainerName: "c"}
	if err := l.AddPending(p); err != nil {
		t.Fatal(err)
	}
	if l.PendingByExecutionID("prd_x") == nil {
		t.Fatal("pending not found")
	}
	if !l.RemovePending("prd_x") {
		t.Fatal("remove returned false")
	}
	if l.RemovePending("prd_x") {
		t.Fatal("second remove returned true")
	}
	if err := l.AddPending(p); err != nil {
		t.Fatal(err)
	}
	if err := l.AddPending(p); err == nil {
		t.Fatal("duplicate pending accepted")
	}
}

// TestLoadWithRequiresLedger covers the strict cutover path: a missing
// state.json is a first boot only when the caller explicitly allows it.
func TestLoadWithRequiresLedger(t *testing.T) {
	dir := t.TempDir()
	store := NewStore(dir)

	if _, err := store.LoadWith(LoadOptions{}); !errors.Is(err, ErrLedgerMissing) {
		t.Fatalf("strict load of missing ledger: %v", err)
	}
	l, err := store.LoadWith(LoadOptions{AllowEmpty: true})
	if err != nil {
		t.Fatalf("lenient load: %v", err)
	}
	if len(l.Releases) != 0 || l.CurrentReleaseID != nil {
		t.Fatalf("lenient ledger not empty: %+v", l)
	}
	if _, err := store.Load(); err != nil {
		t.Fatalf("Load: %v", err)
	}
}

// TestLoadWithRejectsUnmigratedLegacyDatabase covers the exact cutover
// footgun: the Python SQLite ledger is present, the import never ran, and a
// lenient start would adopt the live alias container and renumber releases.
func TestLoadWithRejectsUnmigratedLegacyDatabase(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, LegacyDatabaseName), []byte("SQLite format 3\x00"), 0o600); err != nil {
		t.Fatal(err)
	}
	store := NewStore(dir)
	for _, opts := range []LoadOptions{{}, {AllowEmpty: true}} {
		if _, err := store.LoadWith(opts); !errors.Is(err, ErrLegacyLedgerUnmigrated) {
			t.Fatalf("opts %+v: err = %v, want ErrLegacyLedgerUnmigrated", opts, err)
		}
	}

	// Once the import wrote state.json the legacy file is irrelevant.
	if err := store.Save(New()); err != nil {
		t.Fatal(err)
	}
	if _, err := store.LoadWith(LoadOptions{}); err != nil {
		t.Fatalf("strict load after import: %v", err)
	}
}
