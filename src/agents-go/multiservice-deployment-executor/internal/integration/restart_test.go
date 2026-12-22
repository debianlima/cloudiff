package integration

import (
	"net/http"
	"testing"

	"cloudiff.local/agents/multiservice-deployment-executor/internal/dockercmd"
	"cloudiff.local/agents/multiservice-deployment-executor/internal/executor"
	"cloudiff.local/agents/multiservice-deployment-executor/internal/metrics"
	"cloudiff.local/agents/multiservice-deployment-executor/internal/state"
)

// TestScenario05RestartRecovery is the crash/restart scenario: the engine is
// dropped without a graceful stop, the state document is reopened by a new
// engine (what a restarted process does), boot recovery runs, and the running
// deployment survives without being duplicated.
func TestScenario05RestartRecovery(t *testing.T) {
	requireIntegration(t)
	h := newHarness(t, nil)
	req := deployRequest{DeploymentID: newDeploymentID(), ProjectSlug: "demo", Environment: "homologation"}
	req.ImageID = buildAppImage(t, h.box, imageSpecFor(req))
	h.box.trackDeployment(req.DeploymentID)
	h.box.trackProject(req.ProjectSlug)
	h.mustStatus(http.MethodPost, "/v1/deployments", deployPayload(req), http.StatusCreated)

	// Simulate the crash: no shutdown, no flush; the file is already atomic.
	// A capturing snapshot row that never committed is what boot recovery must
	// clean up.
	interrupted := state.ComposeSnapshot{
		SnapshotID: "snap_000000000000000000000001", ProjectSlug: "demo",
		SourceDigest: digestOf("source"), SnapshotDigest: digestOf("snapshot"),
		SourceCommit: digestOf("commit"), EdgeService: "app", EdgePort: 80,
		ManifestJSON: `{"source_kind":"preview-runtime"}`, Status: state.SnapshotCapturing,
	}
	if err := h.store.PutSnapshot(interrupted); err != nil {
		t.Fatalf("seed interrupted snapshot: %v", err)
	}

	restarted, err := state.Open(h.cfg.StatePath)
	if err != nil {
		t.Fatalf("reopen state after crash: %v", err)
	}
	engine := executor.New(h.cfg, restarted, dockercmd.ExecRunner{}, metrics.New())
	recovery := engine.RecoverInterruptedPreviewSnapshots(t.Context())
	if value, _ := recovery.Get("failedCaptures"); value != 1 {
		t.Fatalf("recovery = %v", recovery)
	}
	if row, ok := restarted.GetSnapshot(interrupted.SnapshotID); !ok || row.Status != state.SnapshotFailed {
		t.Fatalf("interrupted snapshot after recovery = %v %v", row, ok)
	}

	// The deployment is still known after the restart and is not re-created.
	status, err := engine.StatusDeployment(t.Context(), req.DeploymentID)
	if err != nil {
		t.Fatalf("status after restart: %v", err)
	}
	if value, _ := status.Get("status"); value != "running" {
		t.Fatalf("deployment after restart = %v", status)
	}
	if replay := h.mustStatus(http.MethodPost, "/v1/deployments", deployPayload(req), http.StatusCreated); replay["idempotent"] != true {
		t.Fatalf("replay after restart = %v", replay)
	}
	if containers := split(dockerList("ps", "-a", "--filter", "label=org.cloudiff.deployment="+req.DeploymentID, "--format", "{{.Names}}")); len(containers) != 1 {
		t.Fatalf("restart must not duplicate containers: %v", containers)
	}
}
