package state

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestPersistsAcrossReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	store, err := Open(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if err := store.PutDeployment(Deployment{
		DeploymentID: "dep_0123456789abcdef01234567",
		ProjectSlug:  "demo", Environment: "homologation", Status: StatusRunning,
		Services: json.RawMessage(`[]`), Routes: json.RawMessage(`[]`), Error: json.RawMessage(`{}`),
	}); err != nil {
		t.Fatalf("put: %v", err)
	}
	if err := store.PutRuntimeState(RuntimeState{
		ProjectSlug: "demo", Environment: "homologation",
		DeploymentID: "dep_0123456789abcdef01234567", Status: StatusRunning,
		VariableNamesJSON: `{"web":["A"]}`, UpdatedAt: 1,
	}); err != nil {
		t.Fatalf("runtime: %v", err)
	}
	if err := store.PutSnapshot(ComposeSnapshot{SnapshotID: "snap_aaaaaaaaaaaaaaaaaaaaaaaa", ProjectSlug: "demo", Status: SnapshotReady, ManifestJSON: "{}"}); err != nil {
		t.Fatalf("snapshot: %v", err)
	}

	reopened, err := Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if _, ok := reopened.GetDeployment("dep_0123456789abcdef01234567"); !ok {
		t.Fatal("deployment lost")
	}
	if runtime, ok := reopened.GetRuntimeState("demo", "homologation"); !ok || runtime.VariableNamesJSON == "" {
		t.Fatal("runtime state lost")
	}
	if _, ok := reopened.GetSnapshot("snap_aaaaaaaaaaaaaaaaaaaaaaaa"); !ok {
		t.Fatal("snapshot lost")
	}
	if counts := reopened.CountByStatus(); counts[StatusRunning] != 1 {
		t.Fatalf("counts = %v", counts)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("state file: %v", err)
	}
}

func TestConcurrentWritesAreSerialised(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	var waitGroup sync.WaitGroup
	for index := 0; index < 40; index++ {
		waitGroup.Add(1)
		go func(index int) {
			defer waitGroup.Done()
			_ = store.PutDeployment(Deployment{
				DeploymentID: fmt.Sprintf("dep_%024x", index),
				Status:       StatusRunning,
				Services:     json.RawMessage(`[]`),
				Routes:       json.RawMessage(`[]`),
				Error:        json.RawMessage(`{}`),
			})
		}(index)
	}
	waitGroup.Wait()
	if deployments := store.ListDeployments(); len(deployments) != 40 {
		t.Fatalf("expected 40 deployments, got %d", len(deployments))
	}
}

func TestPromotionLogIsAppendOnly(t *testing.T) {
	store := NewMemory()
	promotion := Promotion{DeploymentID: "dep_0123456789abcdef01234567", FromEnvironment: "homologation", ToEnvironment: "production"}
	if err := store.AddPromotion(promotion); err != nil {
		t.Fatal(err)
	}
	if err := store.AddPromotion(promotion); err != nil {
		t.Fatal(err)
	}
	if promotions := store.Promotions(); len(promotions) != 2 {
		t.Fatalf("expected append-only log, got %d", len(promotions))
	}
}
