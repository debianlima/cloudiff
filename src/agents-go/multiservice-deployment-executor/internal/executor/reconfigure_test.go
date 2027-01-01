package executor

import (
	"context"
	"encoding/json"
	"testing"

	"cloudiff.local/agents/multiservice-deployment-executor/internal/contract"
	"cloudiff.local/agents/multiservice-deployment-executor/internal/jsonx"
	"cloudiff.local/agents/multiservice-deployment-executor/internal/state"
	"cloudiff.local/agents/multiservice-deployment-executor/internal/testkit"
)

const reconfigureDeployment = "dep_0123456789abcdef01234567"

func reconfigureFixture(t *testing.T) (*Executor, *testkit.Runner, map[string]any) {
	t.Helper()
	cfg := executorConfig(t)
	store := state.NewMemory()
	services := []map[string]any{{
		"service":        "web",
		"container_name": "cloudif-dep-0123456789abcdef01234567-web",
		"container_id":   "cid",
		"port":           3000,
	}}
	rawServices, _ := json.Marshal(services)
	values := map[string]map[string]string{"web": {"A": "1"}}
	managed := map[string][]string{"web": {"B"}}
	material := map[string]any{"managed_names_by_service": managed, "values_by_service": values}
	variablesDigest := contract.DigestOf(material)
	// Python: json.dumps(material, sort_keys=True, separators=(",",":"))
	if variablesDigest != "f2e17ab8a3bad645bcfac5b7d9aceed6a5df2665c822f490ef028af64cf17f3e" {
		t.Fatalf("reconfigure digest material diverged from reference: %s", variablesDigest)
	}
	row := state.Deployment{
		DeploymentID: reconfigureDeployment, ProjectSlug: "demo", Environment: "homologation",
		Status: state.StatusRunning, SnapshotID: "snap_" + "aaaaaaaaaaaaaaaaaaaaaaaa",
		VariablesDigest: variablesDigest, Services: rawServices,
		Routes: json.RawMessage(`[]`), Error: json.RawMessage(`{}`),
	}
	if err := store.PutDeployment(row); err != nil {
		t.Fatal(err)
	}
	if err := store.PutRuntimeState(state.RuntimeState{
		ProjectSlug: "demo", Environment: "homologation", DeploymentID: reconfigureDeployment,
		Status: state.StatusRunning, RuntimeEnvironmentDigest: "1111111111111111111111111111111111111111111111111111111111111111",
		EnvironmentDigest: "2222222222222222222222222222222222222222222222222222222222222222",
		VariableNamesJSON: `{"web":["B"]}`,
	}); err != nil {
		t.Fatal(err)
	}
	runner := &testkit.Runner{}
	engine := New(cfg, store, runner, nil)
	payload := map[string]any{
		"deployment_id":              reconfigureDeployment,
		"project_slug":               "demo",
		"environment":                "homologation",
		"values_by_service":          map[string]any{"web": map[string]any{"A": "1"}},
		"managed_names_by_service":   map[string]any{"web": []any{"B"}},
		"variables_digest":           variablesDigest,
		"runtime_environment_digest": "1111111111111111111111111111111111111111111111111111111111111111",
		"environment_digest":         "2222222222222222222222222222222222222222222222222222222222222222",
	}
	return engine, runner, payload
}

func TestReconfigureIdempotentWhenNothingChanged(t *testing.T) {
	engine, runner, payload := reconfigureFixture(t)
	result, err := engine.ReconfigureComposeDeployment(context.Background(), payload)
	if err != nil {
		t.Fatalf("reconfigure: %v", err)
	}
	object := result.(jsonx.Object)
	if mustGet(object, "idempotent") != true || mustGet(object, "containersRecreated") != false {
		t.Fatalf("expected idempotent replay: %v", object)
	}
	if len(runner.Calls()) != 0 {
		t.Fatalf("idempotent replay must not touch docker: %v", runner.Calls())
	}
}

func TestReconfigureRejectsChangedDigest(t *testing.T) {
	engine, _, payload := reconfigureFixture(t)
	payload["variables_digest"] = "3333333333333333333333333333333333333333333333333333333333333333"
	_, err := engine.ReconfigureComposeDeployment(context.Background(), payload)
	typed, ok := contract.AsError(err)
	if !ok || typed.Code != "variables_digest_mismatch" || typed.Status != 409 {
		t.Fatalf("expected digest mismatch, got %v", err)
	}
}

func TestReconfigureRequiresSnapshotDeployment(t *testing.T) {
	engine, _, payload := reconfigureFixture(t)
	row, _ := engine.store.GetDeployment(reconfigureDeployment)
	row.SnapshotID = ""
	_ = engine.store.PutDeployment(row)
	_, err := engine.ReconfigureComposeDeployment(context.Background(), payload)
	typed, ok := contract.AsError(err)
	if !ok || typed.Code != "compose_snapshot_required" {
		t.Fatalf("expected snapshot requirement, got %v", err)
	}
}

func TestPromoteUnknownDeployment(t *testing.T) {
	engine, _, _ := reconfigureFixture(t)
	_, err := engine.PromoteComposeDeployment(context.Background(), map[string]any{
		"project_slug": "demo", "deployment_id": "dep_ffffffffffffffffffffffff",
		"snapshot_id":     "snap_aaaaaaaaaaaaaaaaaaaaaaaa",
		"snapshot_digest": "4444444444444444444444444444444444444444444444444444444444444444",
	})
	typed, ok := contract.AsError(err)
	if !ok || typed.Code != "deployment_not_found" || typed.Status != 404 {
		t.Fatalf("expected not found, got %v", err)
	}
}
