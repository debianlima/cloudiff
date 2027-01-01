package integration

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"cloudiff.local/agents/multiservice-deployment-executor/internal/config"
	"cloudiff.local/agents/multiservice-deployment-executor/internal/contract"
)

// composeProject writes a volume-only Compose stack, initialises a git checkout
// (the executor derives source_digest/commit from it) and starts it under the
// cloudif-<slug> project name.
func composeProject(t *testing.T, box *sandbox, slug, image string) string {
	t.Helper()
	directory := t.TempDir()
	composeFile := `services:
  web:
    image: ` + image + `
    command: ["httpd","-f","-p","8080","-h","/www"]
    expose: ["8080"]
    labels:
      org.cloudiff.public-port: "8080"
    volumes:
      - data:/data
volumes:
  data: {}
`
	if err := os.WriteFile(filepath.Join(directory, "docker-compose.yml"), []byte(composeFile), 0o644); err != nil {
		t.Fatalf("write compose file: %v", err)
	}
	for _, args := range [][]string{
		{"init", "-q"},
		{"add", "docker-compose.yml"},
		{"-c", "user.name=integration", "-c", "user.email=integration@example.invalid", "commit", "-q", "-m", "stack"},
	} {
		if out, code := gitCommand(t, directory, args...); code != 0 {
			t.Fatalf("git %v failed: %s", args, out)
		}
	}
	project := "cloudif-" + slug
	box.trackProject(slug)
	stdout, stderr, code := dockerRunDir(t, directory, 3*time.Minute, "compose", "-p", project, "-f", filepath.Join(directory, "docker-compose.yml"), "up", "-d")
	if code != 0 {
		t.Skipf("docker compose unavailable: %s%s", stdout, stderr)
	}
	t.Cleanup(func() {
		dockerRunDir(t, directory, 2*time.Minute, "compose", "-p", project, "-f", filepath.Join(directory, "docker-compose.yml"), "down", "-v")
	})
	deadline := time.Now().Add(90 * time.Second)
	for time.Now().Before(deadline) {
		names := split(dockerList("ps", "--filter", "label=com.docker.compose.project="+project, "--format", "{{.Names}}"))
		if len(names) > 0 {
			return directory
		}
		time.Sleep(500 * time.Millisecond)
	}
	t.Fatalf("compose project %s did not start", project)
	return ""
}

// TestScenario07HomologationToProductionPromotion runs the linked-compose path:
// capture a snapshot of a real stack, deploy it in homologation, then promote
// the same deployment to production without recreating containers.
func TestScenario07HomologationToProductionPromotion(t *testing.T) {
	requireIntegration(t)
	h := newHarness(t, func(cfg *config.Config) {
		cfg.HealthTimeout = 120 * time.Second
		cfg.HealthPollInterval = 500 * time.Millisecond
	})
	app := buildAppImage(t, h.box, imageSpec{project: "demo", service: "web", configRevision: 1,
		configDigest: digestOf("config", "demo"), toolchainDigest: digestOf("toolchain", "demo"),
		archiveSHA256: digestOf("archive", "demo"), applicationDigest: digestOf("application", "demo", "web")})
	composeProject(t, h.box, "demo", app)

	source := h.mustStatus(http.MethodGet, "/v1/compose-sources/demo", nil, http.StatusOK)
	if source["edge_service"] != "web" {
		t.Fatalf("compose source = %v", source)
	}
	sourceDigest, _ := source["source_digest"].(string)
	sourceCommit, _ := source["source_commit"].(string)
	if sourceDigest == "" || sourceCommit == "" {
		t.Fatalf("compose source missing digests: %v", source)
	}

	deploymentID := newDeploymentID()
	h.box.trackDeployment(deploymentID)
	variables := map[string]any{}
	payload := map[string]any{
		"deployment_id": deploymentID, "project_slug": "demo", "environment": "homologation",
		"deployment_plan_digest": digestOf("plan", deploymentID),
		"config_revision":        1,
		"config_digest":          digestOf("config", "demo"),
		"toolchain_digest":       digestOf("toolchain", "demo"),
		"source_digest":          sourceDigest,
		"source_commit":          sourceCommit,
		"routes":                 []any{},
		"variables":              variables,
		"variables_digest":       contract.DigestOf(variables),
	}
	created := h.mustStatus(http.MethodPost, "/v1/compose-snapshots/deploy", payload, http.StatusCreated)
	snapshotID, _ := created["snapshot_id"].(string)
	snapshotDigest, _ := created["snapshot_digest"].(string)
	if snapshotID == "" || len(snapshotDigest) != 64 {
		t.Fatalf("compose deploy = %v", created)
	}
	// The snapshot lives on disk with the private spec digest the deploy checks.
	root := filepath.Join(h.cfg.SnapshotRoot, snapshotID)
	if _, err := os.Stat(filepath.Join(root, "manifest.json")); err != nil {
		t.Fatalf("manifest: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "private-spec.json")); err != nil {
		t.Fatalf("private spec: %v", err)
	}
	names := split(dockerList("ps", "--filter", "label=org.cloudiff.deployment="+deploymentID, "--format", "{{.Names}}"))
	if len(names) == 0 {
		t.Fatalf("compose deploy created no containers")
	}

	promoted := h.mustStatus(http.MethodPost, "/v1/compose-deployments/promote", map[string]any{
		"project_slug": "demo", "deployment_id": deploymentID,
		"snapshot_id": snapshotID, "snapshot_digest": snapshotDigest,
	}, http.StatusOK)
	if promoted["environment"] != "production" || promoted["containersRecreated"] != false || promoted["containerIdsPreserved"] != true {
		t.Fatalf("promotion = %v", promoted)
	}
	// The same containers keep running; nothing was recreated.
	after := split(dockerList("ps", "--filter", "label=org.cloudiff.deployment="+deploymentID, "--format", "{{.Names}}"))
	if strings.Join(after, ",") != strings.Join(names, ",") {
		t.Fatalf("promotion changed containers: %v -> %v", names, after)
	}
	// A second promotion is idempotent.
	again := h.mustStatus(http.MethodPost, "/v1/compose-deployments/promote", map[string]any{
		"project_slug": "demo", "deployment_id": deploymentID,
		"snapshot_id": snapshotID, "snapshot_digest": snapshotDigest,
	}, http.StatusOK)
	if again["idempotent"] != true {
		t.Fatalf("second promotion = %v", again)
	}
	// A snapshot re-deploy into production must be refused.
	production := map[string]any{}
	for key, value := range payload {
		production[key] = value
	}
	production["environment"] = "production"
	production["deployment_id"] = newDeploymentID()
	conflict := h.mustStatus(http.MethodPost, "/v1/compose-snapshots/deploy", production, http.StatusConflict)
	if conflict["error"].(map[string]any)["code"] != "compose_production_requires_homologation_promotion" {
		t.Fatalf("production redeploy = %v", conflict)
	}
}
