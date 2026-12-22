package integration

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"cloudiff.local/agents/multiservice-deployment-executor/internal/config"
	"cloudiff.local/agents/multiservice-deployment-executor/internal/executor"
)

// mongoDependency is the exact binding the broker sends for a managed MongoDB.
func mongoDependency(name, service, database, username string) map[string]any {
	return map[string]any{
		"kind": "mongodb", "name": name, "service": service,
		"database": database, "username": username, "persistent": true,
		"variableMap": map[string]any{
			"host": "MONGO_HOST", "port": "MONGO_PORT", "database": "MONGO_DB",
			"username": "MONGO_USER", "password": "MONGO_PASSWORD",
		},
	}
}

// TestManagedMongoDBLifecycle exercises the whole managed MongoDB path against
// the pinned Chainguard image: volume + container creation, bootstrap admin
// user, application user/database, authentication, reuse on a later deploy and
// rejection of a credential that does not authenticate.
func TestManagedMongoDBLifecycle(t *testing.T) {
	requireIntegration(t)
	h := newHarness(t, func(cfg *config.Config) {
		cfg.HealthTimeout = 120 * time.Second
		cfg.HealthPollInterval = 250 * time.Millisecond
	})
	first := deployRequest{
		DeploymentID: newDeploymentID(), ProjectSlug: "demo", Environment: "homologation",
		Variables:    map[string]any{"web": map[string]any{"PORT": "3000", "MONGO_PASSWORD": "s3cret-integration"}},
		Dependencies: []any{mongoDependency("db", "web", "appdb", "appuser")},
	}
	first.ImageID = buildAppImage(t, h.box, imageSpecFor(first))
	h.box.trackDeployment(first.DeploymentID)
	h.box.trackProject(first.ProjectSlug)

	body := h.mustStatus(http.MethodPost, "/v1/deployments", deployPayload(first), http.StatusCreated)
	if body["persistent_dependencies"] != true {
		t.Fatalf("persistent_dependencies = %v", body)
	}
	dependencies := body["dependencies"].([]any)
	if len(dependencies) != 1 {
		t.Fatalf("dependencies = %v", dependencies)
	}
	dependency := dependencies[0].(map[string]any)
	container := dependency["container_name"].(string)
	volume := dependency["volume_name"].(string)
	if container != "cloudif-managed-demo-homologation-db" || volume != "cloudif-data-demo-homologation-db" {
		t.Fatalf("managed names = %v / %v", container, volume)
	}
	if dependency["image_id"] != executor.MongoDBImageID {
		t.Fatalf("dependency image = %v", dependency["image_id"])
	}
	// The bound variables must be names only, never values.
	names := dependency["variable_names"].([]any)
	if len(names) != 5 {
		t.Fatalf("variable_names = %v", names)
	}
	for _, name := range names {
		if strings.Contains(name.(string), "s3cret") {
			t.Fatalf("secret leaked in variable names: %v", names)
		}
	}
	if body["variable_values_returned"] != false || body["secrets_persisted"] != false {
		t.Fatalf("secret flags: %v", body)
	}

	// The container is running as the pinned non-root user with the approved
	// labels and a persistent volume on /data/db.
	labels := mustDocker(t, "inspect", container, "--format", "{{json .Config.Labels}}")
	for _, want := range []string{
		`"org.cloudiff.managed-dependency":"mongodb"`,
		`"org.cloudiff.project":"demo"`,
		`"org.cloudiff.database":"appdb"`,
		`"org.cloudiff.username":"appuser"`,
	} {
		if !strings.Contains(labels, want) {
			t.Fatalf("dependency labels missing %q: %s", want, labels)
		}
	}
	if user := mustDocker(t, "inspect", container, "--format", "{{.Config.User}}"); user != "65532:65532" {
		t.Fatalf("dependency runs as %q", user)
	}
	volumeLabels := mustDocker(t, "volume", "inspect", volume, "--format", "{{json .Labels}}")
	if !strings.Contains(volumeLabels, `"org.cloudiff.project":"demo"`) {
		t.Fatalf("volume labels: %s", volumeLabels)
	}
	// The application credential really authenticates inside the container.
	probe := []string{"exec", container, "/usr/bin/mongo", "--quiet", "--host", "127.0.0.1", "--port", "27017", "--eval", "db.runCommand({ping:1}).ok"}
	if out := mustDocker(t, probe...); !strings.Contains(out, "1") {
		t.Fatalf("mongodb ping = %q", out)
	}

	// A second deployment in the same project/environment reuses the very same
	// volume and container instead of restamping them.
	createdAt := mustDocker(t, "inspect", container, "--format", "{{.Created}}")
	second := deployRequest{
		DeploymentID: newDeploymentID(), ProjectSlug: "demo", Environment: "homologation",
		Variables:    map[string]any{"web": map[string]any{"PORT": "3000", "MONGO_PASSWORD": "s3cret-integration"}},
		Dependencies: []any{mongoDependency("db", "web", "appdb", "appuser")},
	}
	second.ImageID = first.ImageID
	h.box.trackDeployment(second.DeploymentID)
	h.mustStatus(http.MethodPost, "/v1/deployments", deployPayload(second), http.StatusCreated)
	if again := mustDocker(t, "inspect", container, "--format", "{{.Created}}"); again != createdAt {
		t.Fatalf("managed container was recreated (%s != %s)", again, createdAt)
	}

	// A different password must be rejected by the persistent credential check.
	third := deployRequest{
		DeploymentID: newDeploymentID(), ProjectSlug: "demo", Environment: "homologation",
		Variables:    map[string]any{"web": map[string]any{"PORT": "3000", "MONGO_PASSWORD": "wrong-password"}},
		Dependencies: []any{mongoDependency("db", "web", "appdb", "appuser")},
	}
	third.ImageID = first.ImageID
	status, conflict, _ := h.do(http.MethodPost, "/v1/deployments", deployPayload(third))
	if status != http.StatusConflict {
		t.Fatalf("wrong credential = %d body=%v", status, conflict)
	}
	if conflict["error"].(map[string]any)["code"] != "dependency_credentials_mismatch" {
		t.Fatalf("unexpected code: %v", conflict)
	}
}
