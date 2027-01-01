package state

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func newFileStore(t *testing.T) *FileStore {
	t.Helper()
	st, err := Open(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return st
}

func release(eid string, prev *int64) Release {
	return Release{
		ExecutionID:       eid,
		ImageID:           "sha256:" + strings.Repeat("1", 64),
		ContainerName:     "cloudif-prod-canary-" + eid[len(eid)-10:],
		Status:            StatusActive,
		CreatedAt:         1700000000,
		PreviousReleaseID: prev,
		BodySHA256:        strings.Repeat("a", 64),
		ResultJSON:        `{"ok":true}`,
	}
}

func TestOpenCreatesEmptyDocument(t *testing.T) {
	st := newFileStore(t)
	raw, err := os.ReadFile(st.Path())
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	var snap Snapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if snap.Schema != Schema || snap.NextReleaseID != 1 || snap.CurrentReleaseID != nil || len(snap.Releases) != 0 {
		t.Fatalf("unexpected initial snapshot: %+v", snap)
	}
}

func TestCommitDeployAssignsIDsAndMovesCurrent(t *testing.T) {
	ctx := context.Background()
	st := newFileStore(t)

	first, err := st.CommitDeploy(ctx, release("can_0123456789abcdef01234567", nil))
	if err != nil {
		t.Fatalf("CommitDeploy 1: %v", err)
	}
	if first.ID != 1 || first.PreviousReleaseID != nil {
		t.Fatalf("first = %+v", first)
	}

	second, err := st.CommitDeploy(ctx, release("can_89abcdef0123456789abcd", nil))
	if err != nil {
		t.Fatalf("CommitDeploy 2: %v", err)
	}
	if second.ID != 2 || second.PreviousReleaseID == nil || *second.PreviousReleaseID != 1 {
		t.Fatalf("second = %+v", second)
	}

	snap, err := st.Load(ctx)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if snap.CurrentReleaseID == nil || *snap.CurrentReleaseID != 2 {
		t.Fatalf("current = %v", snap.CurrentReleaseID)
	}
	if snap.Releases[0].Status != StatusStandby {
		t.Fatalf("release 1 status = %q, want standby", snap.Releases[0].Status)
	}
	if snap.Releases[1].Status != StatusActive {
		t.Fatalf("release 2 status = %q, want active", snap.Releases[1].Status)
	}

	// Reopen: the document is the source of truth.
	reopened, err := Open(st.Path())
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	again, err := reopened.Load(ctx)
	if err != nil {
		t.Fatalf("Load reopened: %v", err)
	}
	if len(again.Releases) != 2 || *again.CurrentReleaseID != 2 {
		t.Fatalf("reopened snapshot = %+v", again)
	}
}

func TestCommitDeployRejectsDuplicateExecutionID(t *testing.T) {
	ctx := context.Background()
	st := newFileStore(t)
	if _, err := st.CommitDeploy(ctx, release("can_0123456789abcdef01234567", nil)); err != nil {
		t.Fatalf("first: %v", err)
	}
	_, err := st.CommitDeploy(ctx, release("can_0123456789abcdef01234567", nil))
	if !errors.Is(err, ErrDuplicate) {
		t.Fatalf("err = %v, want ErrDuplicate", err)
	}
	snap, _ := st.Load(ctx)
	if len(snap.Releases) != 1 {
		t.Fatalf("duplicate append: %+v", snap.Releases)
	}
}

func TestCommitRollbackTransitions(t *testing.T) {
	ctx := context.Background()
	st := newFileStore(t)
	if _, err := st.CommitDeploy(ctx, release("can_0123456789abcdef01234567", nil)); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CommitDeploy(ctx, release("can_89abcdef0123456789abcd", nil)); err != nil {
		t.Fatal(err)
	}
	if err := st.CommitRollback(ctx, 2, 1); err != nil {
		t.Fatalf("CommitRollback: %v", err)
	}
	snap, _ := st.Load(ctx)
	if *snap.CurrentReleaseID != 1 {
		t.Fatalf("current = %d", *snap.CurrentReleaseID)
	}
	if snap.Releases[0].Status != StatusActive || snap.Releases[1].Status != StatusRolledBack {
		t.Fatalf("statuses = %q/%q", snap.Releases[0].Status, snap.Releases[1].Status)
	}
	if err := st.CommitRollback(ctx, 2, 1); !errors.Is(err, ErrInvariant) {
		t.Fatalf("second rollback err = %v, want ErrInvariant", err)
	}
}

func TestLoadSeesExternalEdits(t *testing.T) {
	ctx := context.Background()
	st := newFileStore(t)
	if _, err := st.CommitDeploy(ctx, release("can_0123456789abcdef01234567", nil)); err != nil {
		t.Fatal(err)
	}
	snap, err := st.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	snap.Releases[0].ContainerName = "edited-by-operator"
	raw, _ := json.Marshal(snap)
	if err := os.WriteFile(st.Path(), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	again, err := st.Load(ctx)
	if err != nil {
		t.Fatalf("Load after edit: %v", err)
	}
	if again.Releases[0].ContainerName != "edited-by-operator" {
		t.Fatalf("stale cache: %+v", again.Releases[0])
	}
}

func TestLoadRejectsCorruptDocument(t *testing.T) {
	st := newFileStore(t)
	if err := os.WriteFile(st.Path(), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Load(context.Background()); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("err = %v, want ErrCorrupt", err)
	}
}

func TestLoadRejectsBrokenInvariants(t *testing.T) {
	cases := map[string]Snapshot{
		"schema":   {Schema: "other/v1", NextReleaseID: 1},
		"next id":  {Schema: Schema, NextReleaseID: 1, Releases: []Release{{ID: 3, ExecutionID: "can_x"}}},
		"current":  {Schema: Schema, NextReleaseID: 2, CurrentReleaseID: ptr[int64](9), Releases: []Release{}},
		"dup exec": {Schema: Schema, NextReleaseID: 3, Releases: []Release{{ID: 1, ExecutionID: "can_x"}, {ID: 2, ExecutionID: "can_x"}}},
		"prev ref": {Schema: Schema, NextReleaseID: 3, Releases: []Release{{ID: 1, ExecutionID: "can_x", PreviousReleaseID: ptr[int64](7)}}},
	}
	for name, snap := range cases {
		t.Run(name, func(t *testing.T) {
			if err := snap.Validate(); err == nil {
				t.Fatalf("Validate accepted %+v", snap)
			}
		})
	}
}

func TestMemoryMatchesFileSemantics(t *testing.T) {
	ctx := context.Background()
	m := NewMemory()
	if _, err := m.CommitDeploy(ctx, release("can_0123456789abcdef01234567", nil)); err != nil {
		t.Fatal(err)
	}
	if _, err := m.CommitDeploy(ctx, release("can_89abcdef0123456789abcd", nil)); err != nil {
		t.Fatal(err)
	}
	if err := m.CommitRollback(ctx, 2, 1); err != nil {
		t.Fatal(err)
	}
	snap, _ := m.Load(ctx)
	if *snap.CurrentReleaseID != 1 || snap.Releases[1].Status != StatusRolledBack {
		t.Fatalf("snapshot = %+v", snap)
	}
	snap.Releases[0].ContainerName = "mutated"
	fresh, _ := m.Load(ctx)
	if fresh.Releases[0].ContainerName == "mutated" {
		t.Fatal("Load leaked internal state")
	}
}

func TestApplyDeployRejectsPreviousMismatch(t *testing.T) {
	snap := NewSnapshot()
	if _, err := ApplyDeploy(&snap, release("can_0123456789abcdef01234567", nil)); err != nil {
		t.Fatal(err)
	}
	bad := release("can_89abcdef0123456789abcd", ptr[int64](99))
	if _, err := ApplyDeploy(&snap, bad); !errors.Is(err, ErrInvariant) {
		t.Fatalf("err = %v, want ErrInvariant", err)
	}
}

func TestLoadsExportedLegacyState(t *testing.T) {
	// testdata/exported-state.json is produced by scripts/export-sqlite-state.py
	// from testdata/legacy-state.sqlite3 (schema copied from the Python agent).
	raw, err := os.ReadFile("testdata/exported-state.json")
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	path := filepath.Join(t.TempDir(), "state.json")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := Open(path)
	if err != nil {
		t.Fatalf("Open exported state: %v", err)
	}
	snap, err := st.Load(context.Background())
	if err != nil {
		t.Fatalf("Load exported state: %v", err)
	}
	if len(snap.Releases) != 2 || snap.NextReleaseID != 3 {
		t.Fatalf("snapshot = %+v", snap)
	}
	if snap.CurrentReleaseID == nil || *snap.CurrentReleaseID != 2 {
		t.Fatalf("current = %v", snap.CurrentReleaseID)
	}
	if snap.Releases[0].Status != StatusStandby || snap.Releases[1].Status != StatusActive {
		t.Fatalf("statuses = %q/%q", snap.Releases[0].Status, snap.Releases[1].Status)
	}
	if !strings.Contains(snap.Releases[0].ResultJSON, `"atomic_switch":true`) {
		t.Fatalf("result_json is not the stored Python string: %q", snap.Releases[0].ResultJSON)
	}
	// The ledger keeps working after the import.
	next, err := st.CommitDeploy(context.Background(), release("can_89abcdef0123456789abcd", ptr[int64](2)))
	if err != nil {
		t.Fatalf("CommitDeploy after import: %v", err)
	}
	if next.ID != 3 {
		t.Fatalf("post-import id = %d, want 3", next.ID)
	}
}

func ptr[T any](v T) *T { return &v }
