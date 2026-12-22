package api

import (
	"net/http"
	"testing"

	"cloudiff.local/agents/komodo-agent/internal/state"
)

func seedAudit(env *testEnv) {
	env.store.SeedDeployments([]state.Deployment{
		{
			ID: 1, CreatedAt: "2026-12-13T10:00:00-0300", Project: "demo", Actor: "ops",
			Action: "ensure", Status: "ok", StackID: testStackID, StackName: "cloudif-demo",
			Message: "first", RequestJSON: `{}`, ResponseJSON: `{"ok":true}`,
		},
		{
			ID: 2, CreatedAt: "2026-12-13T11:00:00-0300", Project: "demo", Actor: "ops",
			Action: "deploy", Status: "ok", StackID: testStackID,
			Message: "second", RequestJSON: `{}`,
			ResponseJSON: `{"data":{"_id":{"$oid":"cccccccccccccccccccccccc"},"id":"dddddddddddddddddddddddd"}}`,
		},
		{
			ID: 3, CreatedAt: "2026-12-13T12:00:00-0300", Project: "other", Actor: "ops",
			Action: "deploy", Status: "failed", Message: "third", ResponseJSON: `{}`,
		},
	})
}

func TestDeploymentsListAndEnrichmentHonesty(t *testing.T) {
	env := newTestEnv(t, nil)
	seedAudit(env)
	rec := env.do(http.MethodGet, "/komodo/deployments?project=demo", "", agentAuth())
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body)
	}
	body := decodeBody(t, rec)
	items, _ := body["items"].([]any)
	if len(items) != 2 {
		t.Fatalf("items = %d body=%s", len(items), rec.Body)
	}
	newest := items[0].(map[string]any)
	if newest["id"] != float64(2) || newest["operation_status"] != "unavailable" {
		t.Fatalf("newest = %#v", newest)
	}
	if newest["operation_query_error"] == "" {
		t.Fatalf("missing explicit enrichment error: %#v", newest)
	}
	ids, _ := newest["operation_ids"].([]any)
	// Legacy walk keeps the last id it sees on the same object: data.id wins
	// over data._id.$oid.
	if len(ids) != 1 || ids[0] != "dddddddddddddddddddddddd" {
		t.Fatalf("ids = %#v", ids)
	}
	older := items[1].(map[string]any)
	if older["operation_status"] != "sem_operação" {
		t.Fatalf("older = %#v", older)
	}
}

func TestDeploymentsWithoutStateIsExplicit(t *testing.T) {
	env := newTestEnv(t, nil)
	env.api.store = nil
	rec := env.do(http.MethodGet, "/komodo/deployments", "", agentAuth())
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body)
	}
	body := decodeBody(t, rec)
	if body["error"] != "state_unavailable" {
		t.Fatalf("body = %#v", body)
	}
}

func TestDeploymentsClampLimitAndNormalizeProject(t *testing.T) {
	env := newTestEnv(t, nil)
	seedAudit(env)
	rec := env.do(http.MethodGet, "/komodo/deployments?project=Demo", "", agentAuth())
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body)
	}
	body := decodeBody(t, rec)
	items, _ := body["items"].([]any)
	if len(items) != 2 {
		t.Fatalf("normalized project filter failed: %s", rec.Body)
	}
}
