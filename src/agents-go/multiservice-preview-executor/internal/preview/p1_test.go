package preview_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"cloudiff.local/agents/multiservice-preview-executor/internal/preview"
)

// P1 of VALIDATION.md §5: a transient Engine listing failure must not turn a
// DELETE into a 502. The preview row still becomes terminal and the network is
// released; the CLI did the same with the daemon down.
func TestDeleteSucceedsWhenDockerListingFails(t *testing.T) {
	service, fake, store := newHarness(t, nil, nil)
	payload := validPayload()
	registerValidImages(fake, payload)
	previewID := payloadPreviewID(payload)
	if _, err := service.Create(context.Background(), payload); err != nil {
		t.Fatalf("create: %v", err)
	}

	fake.ListErr = errors.New("engine: connection refused")
	result, err := service.Delete(context.Background(), previewID, "deleted")
	if err != nil {
		t.Fatalf("delete must tolerate a transient Engine failure: %v", err)
	}
	if result["status"] != "deleted" {
		t.Fatalf("unexpected status: %#v", result["status"])
	}
	if result["containersRemoved"] != 0 {
		t.Fatalf("containersRemoved must reflect real removals: %#v", result["containersRemoved"])
	}
	row, found, err := store.Get(context.Background(), previewID)
	if err != nil || !found {
		t.Fatalf("state read: found=%v err=%v", found, err)
	}
	if row.Status != "deleted" {
		t.Fatalf("expected terminal status deleted, got %q", row.Status)
	}
}

// Pilot error found in review: the removal counter incremented even when the
// Engine refused the removal, over-reporting containersRemoved.
func TestDeleteCountsOnlySuccessfulRemovals(t *testing.T) {
	service, fake, _ := newHarness(t, nil, nil)
	payload := validPayload()
	registerValidImages(fake, payload)
	previewID := payloadPreviewID(payload)
	if _, err := service.Create(context.Background(), payload); err != nil {
		t.Fatalf("create: %v", err)
	}

	fake.RemoveErr = errors.New("engine: removal refused")
	result, err := service.Delete(context.Background(), previewID, "deleted")
	if err != nil {
		t.Fatalf("delete: %v", err)
	}
	if result["containersRemoved"] != 0 {
		t.Fatalf("expected 0 removed, got %#v", result["containersRemoved"])
	}
	if removed := fake.Removed(); len(removed) != 0 {
		t.Fatalf("fake recorded removals that failed: %v", removed)
	}
}

// A container that lost its loopback binding must map to the contract error
// 502 preview_port_unavailable, not to a generic 500 from http://127.0.0.1:0.
func TestProxyRejectsPreviewWithoutLoopbackPort(t *testing.T) {
	service, fake, _ := newHarness(t, nil, nil)
	payload := validPayload()
	registerValidImages(fake, payload)
	fake.HostPorts["web"] = 0
	previewID := payloadPreviewID(payload)
	if _, err := service.Create(context.Background(), payload); err != nil {
		t.Fatalf("create: %v", err)
	}

	_, err := service.Proxy(context.Background(), previewID, "/", "GET", nil, nil)
	contractErr := requireContractError(t, err, "preview_port_unavailable", 502)
	detail, ok := contractErr.Detail.(map[string]any)
	if !ok {
		t.Fatalf("detail is not an object: %#v", contractErr.Detail)
	}
	want := preview.ContainerName(previewID, "web")
	if detail["container"] != want {
		t.Fatalf("detail.container = %#v, want %q", detail["container"], want)
	}
}

// A replay is only idempotent while the stored preview is still running. If the
// reconciliation inside the replay drops it to failed, the answer is the
// conflict case of CONTRACT §4.5, never 201 with status=failed.
func TestIdempotentReplayRejectsPreviewThatStoppedRunning(t *testing.T) {
	service, fake, _ := newHarness(t, nil, nil)
	payload := validPayload()
	registerValidImages(fake, payload)
	previewID := payloadPreviewID(payload)
	if _, err := service.Create(context.Background(), payload); err != nil {
		t.Fatalf("create: %v", err)
	}
	fake.DeleteContainer(preview.ContainerName(previewID, "api"))

	_, err := service.Create(context.Background(), payload)
	requireContractError(t, err, "preview_id_conflict", 409)
	if !strings.Contains(err.Error(), "preview_id_conflict") {
		t.Fatalf("unexpected error: %v", err)
	}
}
