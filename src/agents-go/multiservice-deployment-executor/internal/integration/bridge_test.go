package integration

import (
	"net/http"
	"strings"
	"testing"
)

// ensurePublicationNetwork creates the shared bridge network when the host does
// not have it yet, and records whether this test owns it.
func ensurePublicationNetwork(t *testing.T, box *sandbox) {
	t.Helper()
	if _, _, code := dockerRun(t, "network", "inspect", "cloudif-publications"); code == 0 {
		return
	}
	mustDocker(t, "network", "create", "--label", "org.cloudiff.publication-bridge=true", "cloudif-publications")
	box.trackNetwork("cloudif-publications")
}

// TestPublicationBridgeLifecycle renders, starts and stops a real nginx bridge
// against a real deployment. It needs host bind mounts (the rendered nginx.conf
// is mounted read-only into the pinned image).
func TestPublicationBridgeLifecycle(t *testing.T) {
	requireIntegration(t)
	requireBinds(t)
	h := newHarness(t, nil)
	ensurePublicationNetwork(t, h.box)

	req := deployRequest{DeploymentID: newDeploymentID(), ProjectSlug: "demo", Environment: "homologation"}
	req.ImageID = buildAppImage(t, h.box, imageSpecFor(req))
	h.box.trackDeployment(req.DeploymentID)
	h.box.trackProject(req.ProjectSlug)
	h.mustStatus(http.MethodPost, "/v1/deployments", deployPayload(req), http.StatusCreated)

	payload := map[string]any{
		"project_slug": "demo", "deployment_id": req.DeploymentID,
		"public_number": 8123, "stage": "homologation", "number": 7,
	}
	body := h.mustStatus(http.MethodPost, "/v1/publication-bridges", payload, http.StatusCreated)
	bridge := body["bridge"].(string)
	if bridge != "cloudif-p8123-d7-web" {
		t.Fatalf("bridge name = %s", bridge)
	}
	if body["image_id"] != publicationBridgeImage() {
		t.Fatalf("bridge image = %v", body["image_id"])
	}
	if body["user"] != "101:101" || body["read_only"] != true || body["idempotent"] != false {
		t.Fatalf("bridge hardening = %v", body)
	}
	labels := mustDocker(t, "inspect", bridge, "--format", "{{json .Config.Labels}}")
	for _, want := range []string{
		`"org.cloudiff.publication-bridge":"true"`,
		`"org.cloudiff.project":"demo"`,
		`"org.cloudiff.deployment":"` + req.DeploymentID + `"`,
		`"org.cloudiff.stage":"homologation"`,
	} {
		if !strings.Contains(labels, want) {
			t.Fatalf("bridge labels missing %q: %s", want, labels)
		}
	}
	mounts := mustDocker(t, "inspect", bridge, "--format", "{{json .Mounts}}")
	if !strings.Contains(mounts, "nginx.conf") {
		t.Fatalf("bridge config mount missing: %s", mounts)
	}
	// The bridge really answers its health endpoint from inside the container.
	probe := mustDocker(t, "exec", bridge, "wget", "-qO-", "http://127.0.0.1/__cloudif_bridge_health")
	if !strings.Contains(probe, `"ok":true`) {
		t.Fatalf("bridge health = %s", probe)
	}
	// A replay reconciles instead of creating a second bridge.
	replay := h.mustStatus(http.MethodPost, "/v1/publication-bridges", payload, http.StatusCreated)
	if replay["idempotent"] != true {
		t.Fatalf("bridge replay = %v", replay)
	}
	// Deactivation stops the bridge but keeps the container for rollback.
	deactivation := map[string]any{"project_slug": "demo", "deployment_id": req.DeploymentID, "stage": "homologation"}
	stopped := h.mustStatus(http.MethodPost, "/v1/publication-bridges/deactivate", deactivation, http.StatusOK)
	if !strings.Contains(strings.Join(anyStrings(stopped["bridgesStopped"]), ","), bridge) {
		t.Fatalf("deactivate = %v", stopped)
	}
	state := mustDocker(t, "inspect", bridge, "--format", "{{.State.Status}}")
	if state != "exited" && state != "created" {
		t.Fatalf("bridge state after deactivate = %s", state)
	}
}

// TestPublicationBridgeActivation proves the stable alias moves to the requested
// publication bridge and leaves exactly one holder.
func TestPublicationBridgeActivation(t *testing.T) {
	requireIntegration(t)
	requireBinds(t)
	h := newHarness(t, nil)
	ensurePublicationNetwork(t, h.box)

	req := deployRequest{DeploymentID: newDeploymentID(), ProjectSlug: "demo", Environment: "production"}
	req.ImageID = buildAppImage(t, h.box, imageSpecFor(req))
	h.box.trackDeployment(req.DeploymentID)
	h.box.trackProject(req.ProjectSlug)
	h.mustStatus(http.MethodPost, "/v1/deployments", deployPayload(req), http.StatusCreated)

	for number := 1; number <= 2; number++ {
		h.mustStatus(http.MethodPost, "/v1/publication-bridges", map[string]any{
			"project_slug": "demo", "deployment_id": req.DeploymentID,
			"public_number": 8124, "stage": "publication", "number": number,
			"runtime_host": "8124.cloudiff.duckdns.org",
		}, http.StatusCreated)
	}
	activation := h.mustStatus(http.MethodPost, "/v1/publication-bridges/activate", map[string]any{
		"project_slug": "demo", "public_number": 8124, "publication_number": 2,
	}, http.StatusOK)
	if activation["active_alias"] != "cloudif-p8124-active-web" {
		t.Fatalf("activation = %v", activation)
	}
	target := "cloudif-p8124-p2-publication-web"
	aliases := mustDocker(t, "inspect", target, "--format", "{{json .NetworkSettings.Networks}}")
	if !strings.Contains(aliases, "cloudif-p8124-active-web") {
		t.Fatalf("alias not applied: %s", aliases)
	}
	// Moving the alias to publication 1 leaves only that holder.
	h.mustStatus(http.MethodPost, "/v1/publication-bridges/activate", map[string]any{
		"project_slug": "demo", "public_number": 8124, "publication_number": 1,
	}, http.StatusOK)
	first := "cloudif-p8124-p1-publication-web"
	firstAliases := mustDocker(t, "inspect", first, "--format", "{{json .NetworkSettings.Networks}}")
	if !strings.Contains(firstAliases, "cloudif-p8124-active-web") {
		t.Fatalf("alias did not move: %s", firstAliases)
	}
	second := mustDocker(t, "network", "inspect", "cloudif-publications", "--format", "{{json .Containers}}")
	if strings.Count(second, "cloudif-p8124-active-web") > 1 {
		t.Fatalf("alias duplicated: %s", second)
	}
}

func publicationBridgeImage() string {
	return "sha256:65645c7bb6a0661892a8b03b89d0743208a18dd2f3f17a54ef4b76fb8e2f2a10"
}

func anyStrings(value any) []string {
	items, ok := value.([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		out = append(out, strings.TrimSpace(item.(string)))
	}
	return out
}
