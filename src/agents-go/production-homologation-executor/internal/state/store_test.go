package state

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"cloudiff.dev/agents/production-homologation-executor/internal/domain"
)

func TestFileStoreMissingFileIsEmptyState(t *testing.T) {
	store := NewFileStore(filepath.Join(t.TempDir(), "nested", "state.json"))
	st, err := store.Load(context.Background())
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(st.Releases) != 0 || st.CurrentReleaseID != nil {
		t.Fatalf("unexpected state: %+v", st)
	}
}

func TestFileStoreRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	store := NewFileStore(path)
	st := domain.NewState()
	prev := int64(1)
	first := st.Add(domain.Release{
		ExecutionID:   "exe_" + strings.Repeat("a", 24),
		ProjectSlug:   domain.DefaultProjectSlug,
		ImageID:       "sha256:" + strings.Repeat("b", 64),
		ContainerName: "cloudif-prod-h-" + strings.Repeat("a", 12),
		Status:        domain.StatusStandby,
		CreatedAt:     100,
		ActivatedAt:   100,
		Result:        json.RawMessage(`{"ok":true}`),
	})
	st.Add(domain.Release{
		ExecutionID:       "exe_" + strings.Repeat("c", 24),
		ProjectSlug:       domain.DefaultProjectSlug,
		ImageID:           "sha256:" + strings.Repeat("d", 64),
		ContainerName:     "cloudif-prod-h-" + strings.Repeat("c", 12),
		Status:            domain.StatusActive,
		CreatedAt:         200,
		ActivatedAt:       200,
		PreviousReleaseID: &prev,
		HealthSHA256:      "deadbeef",
		Result:            json.RawMessage(`{"ok":true}`),
	})
	st.SetCurrent(2)
	if err := store.Save(context.Background(), st); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("state file missing: %v", err)
	}

	reloaded, err := store.Load(context.Background())
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(reloaded.Releases) != 2 {
		t.Fatalf("releases = %d", len(reloaded.Releases))
	}
	cur := reloaded.Current()
	if cur == nil || cur.ID != 2 || cur.HealthSHA256 != "deadbeef" {
		t.Fatalf("current = %+v", cur)
	}
	if cur.PreviousReleaseID == nil || *cur.PreviousReleaseID != first.ID {
		t.Fatalf("previous = %v", cur.PreviousReleaseID)
	}
}

func TestFileStoreRejectsCorruptDocument(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := NewFileStore(path).Load(context.Background())
	if err == nil || !strings.Contains(err.Error(), "decode state") {
		t.Fatalf("err = %v, want decode error", err)
	}
}

func TestFileStoreRejectsInvalidState(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	bad := `{"version":1,"current_release_id":9,"releases":[{"id":1,"execution_id":"exe_x","status":"active"}]}`
	if err := os.WriteFile(path, []byte(bad), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := NewFileStore(path).Load(context.Background())
	if err == nil {
		t.Fatal("expected validation error")
	}
}

func TestFileStoreRefusesToPersistInvalidState(t *testing.T) {
	store := NewFileStore(filepath.Join(t.TempDir(), "state.json"))
	bad := domain.NewState()
	bad.Releases = append(bad.Releases, domain.Release{ID: 1, ExecutionID: "exe_x", Status: "bogus"})
	if err := store.Save(context.Background(), bad); err == nil {
		t.Fatal("expected Save to reject invalid state")
	}
}

func TestFileStoreCompactsIndentedResults(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	doc := `{
  "version": 1,
  "current_release_id": 1,
  "releases": [
    {
      "id": 1,
      "execution_id": "exe_a",
      "project_slug": "p",
      "image_id": "sha256:x",
      "container_name": "c",
      "status": "active",
      "created_at": 1,
      "activated_at": 1,
      "removed_at": 0,
      "previous_release_id": null,
      "health_sha256": "h",
      "result": {
        "ok": true,
        "status": "active"
      }
    }
  ]
}`
	if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := NewFileStore(path).Load(context.Background())
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := string(st.Releases[0].Result); got != `{"ok":true,"status":"active"}` {
		t.Fatalf("result = %q", got)
	}
}

func TestSaveLeavesNoTempFiles(t *testing.T) {
	dir := t.TempDir()
	store := NewFileStore(filepath.Join(dir, "state.json"))
	st := domain.NewState()
	st.Add(domain.Release{ExecutionID: "exe_a", Status: domain.StatusActive})
	if err := store.Save(context.Background(), st); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".tmp") {
			t.Fatalf("temp file left behind: %s", entry.Name())
		}
	}
}
