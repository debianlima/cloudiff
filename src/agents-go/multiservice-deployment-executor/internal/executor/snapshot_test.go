package executor

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"cloudiff.local/agents/multiservice-deployment-executor/internal/config"
	"cloudiff.local/agents/multiservice-deployment-executor/internal/contract"
	"cloudiff.local/agents/multiservice-deployment-executor/internal/jsonx"
	"cloudiff.local/agents/multiservice-deployment-executor/internal/state"
	"cloudiff.local/agents/multiservice-deployment-executor/internal/testkit"
)

const testCommit = "0123456789abcdef0123456789abcdef01234567"

func executorConfig(t *testing.T) config.Config {
	t.Helper()
	root := t.TempDir()
	return config.Config{
		Token: "token", Port: 18230, Host: "127.0.0.1",
		StatePath: root + "/state.json", RunDir: root + "/run",
		BridgeRoot: root + "/bridges", SnapshotRoot: root + "/snapshots",
		RuntimeRoot: root + "/runtime", PreviewDataRoot: root + "/preview-data",
		SnapshotMaxBytes: 10 << 20, ArchiveAttempts: 1,
		HealthTimeout: time.Second, HealthPollInterval: time.Millisecond,
		ReconfigureTimeout: time.Second, MaxConcurrentDeploys: 1,
	}
}

// checkoutDir returns a temporary Compose checkout in the same form the
// engine derives from the `com.docker.compose.project.working_dir` label:
// composeSourceRows() runs the label through filepath.Abs before shelling out
// to git. t.TempDir() alone is not equivalent - when TMPDIR carries forward
// slashes (e.g. C:/Users/... on Windows) Abs rewrites them to the native
// separator, so a fixture registered with the raw string never matches.
func checkoutDir(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs(t.TempDir())
	if err != nil {
		t.Fatalf("abs checkout: %v", err)
	}
	return root
}

func composeInspectRow(t *testing.T, workingDir string) string {
	t.Helper()
	labels := map[string]any{
		"com.docker.compose.project":             "cloudif-demo",
		"com.docker.compose.service":             "web",
		"com.docker.compose.project.working_dir": workingDir,
		"com.docker.compose.config-hash":         "hash",
		"org.cloudiff.public-port":               "3000",
	}
	document := []any{map[string]any{
		"Id":    "c1",
		"Name":  "/cloudif-demo-web-1",
		"Image": "sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd",
		"State": map[string]any{"Running": true},
		"Config": map[string]any{
			"Labels":       labels,
			"Env":          []any{"A=1", "B=2"},
			"ExposedPorts": map[string]any{"3000/tcp": map[string]any{}},
			"Entrypoint":   nil,
			"Cmd":          []any{"serve"},
			"User":         "1000:1000",
			"WorkingDir":   "/app",
		},
		"HostConfig": map[string]any{
			"NetworkMode":    "cloudif-demo_default",
			"ReadonlyRootfs": true,
			"CapAdd":         []any{},
			"CapDrop":        []any{"ALL"},
			"Memory":         536870912,
			"NanoCpus":       1000000000,
			"ShmSize":        67108864,
			"Tmpfs":          map[string]any{},
		},
		"Mounts": []any{map[string]any{
			"Type": "bind", "Source": filepath.Join(workingDir, "data"),
			"Destination": "/data", "RW": true,
		}},
		"NetworkSettings": map[string]any{"Networks": map[string]any{"cloudif-demo_default": map[string]any{}}},
	}}
	raw, _ := json.Marshal(document)
	return string(raw)
}

func TestComposeSourceState(t *testing.T) {
	cfg := executorConfig(t)
	workingDir := checkoutDir(t)
	fixture := &testkit.Runner{}
	fixture.
		OnPrefix("docker", []string{"ps", "-a", "--filter", "label=com.docker.compose.project=cloudif-demo"}, testkit.OK("c1\n")).
		OnPrefix("docker", []string{"inspect"}, testkit.OK(composeInspectRow(t, workingDir))).
		OnPrefix("docker", []string{"network", "inspect"}, testkit.OK(`[{"Internal":true,"Labels":{"com.docker.compose.project":"cloudif-demo"}}]`)).
		OnPrefix("git", []string{"-C", workingDir, "rev-parse", "HEAD"}, testkit.OK(testCommit+"\n"))
	engine := New(cfg, state.NewMemory(), fixture, nil)
	result, err := engine.ComposeSourceState(context.Background(), "demo")
	if err != nil {
		t.Fatalf("source state: %v", err)
	}
	source := result.(jsonx.Object)
	if contract.PyStr(mustGet(source, "source_kind")) != "linked-compose" {
		t.Fatalf("source kind: %v", result)
	}
	if contract.PyStr(mustGet(source, "edge_service")) != "web" || contract.PyStr(mustGet(source, "edge_port")) != "3000" {
		t.Fatalf("edge: %v", result)
	}
	services := mustGet(source, "services").([]jsonx.Object)
	service := services[0]
	if contract.PyStr(mustGet(service, "service")) != "web" {
		t.Fatalf("service: %v", service)
	}
	mounts := mustGet(service, "mounts").([]jsonx.Object)
	if len(mounts) != 1 || contract.PyStr(mustGet(mounts[0], "sourceRef")) != "data" {
		t.Fatalf("bind ref must stay inside the checkout: %v", mounts)
	}
	if contract.PyStr(mustGet(service, "service_digest")) == "" {
		t.Fatalf("service digest missing")
	}
	if contract.PyStr(mustGet(source, "source_digest")) == "" {
		t.Fatalf("source digest missing")
	}
}

func TestCreateAndRemoveComposeSnapshot(t *testing.T) {
	cfg := executorConfig(t)
	workingDir := checkoutDir(t)
	if err := os.MkdirAll(filepath.Join(workingDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(workingDir, "data"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workingDir, "data", "file.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	fixture := &testkit.Runner{}
	fixture.
		OnPrefix("docker", []string{"ps", "-a", "--filter", "label=com.docker.compose.project=cloudif-demo"}, testkit.OK("c1\n")).
		OnPrefix("docker", []string{"inspect"}, testkit.OK(composeInspectRow(t, workingDir))).
		OnPrefix("docker", []string{"network", "inspect"}, testkit.OK(`[{"Internal":true,"Labels":{"com.docker.compose.project":"cloudif-demo"}}]`)).
		OnPrefix("docker", []string{"pause"}, testkit.OK("")).
		OnPrefix("docker", []string{"unpause"}, testkit.OK("")).
		OnFunc(testkit.WriteFileHandler("rootfs-bytes")).
		OnPrefix("sync", []string{}, testkit.OK("")).
		OnPrefix("git", []string{"-C", workingDir, "rev-parse", "HEAD"}, testkit.OK(testCommit+"\n")).
		OnPrefix("docker", []string{"ps", "-aq", "--filter", "label=org.cloudiff.snapshot"}, testkit.OK("")).
		OnPrefix("docker", []string{"images", "--filter", "label=org.cloudiff.snapshot"}, testkit.OK(""))
	store := state.NewMemory()
	engine := New(cfg, store, fixture, nil)
	source, err := engine.ComposeSourceState(context.Background(), "demo")
	if err != nil {
		t.Fatalf("source: %v", err)
	}
	sourceDigest := contract.PyStr(mustGet(source.(jsonx.Object), "source_digest"))
	snapshot, err := engine.CreateComposeSnapshot(context.Background(), "demo", sourceDigest, "dep_0123456789abcdef01234567", testCommit)
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if contract.PyStr(mustGet(snapshot, "status")) != "ready" || mustGet(snapshot, "ok") != true {
		t.Fatalf("snapshot not ready: %v", snapshot)
	}
	snapshotID := contract.PyStr(mustGet(snapshot, "snapshot_id"))
	root := filepath.Join(cfg.SnapshotRoot, snapshotID)
	for _, relative := range []string{"manifest.json", "private-spec.json", "artifacts/web/rootfs.tar.gz"} {
		if _, err := os.Stat(filepath.Join(root, relative)); err != nil {
			t.Fatalf("missing %s: %v", relative, err)
		}
	}
	manifestRaw, err := os.ReadFile(filepath.Join(root, "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := decodeJSONUseNumber(manifestRaw)
	if err != nil {
		t.Fatal(err)
	}
	if contract.PyStr(manifest["private_spec_sha256"]) == "" || contract.PyStr(manifest["artifact_bytes"]) == "0" {
		t.Fatalf("manifest incomplete: %v", manifest)
	}
	if digest := contract.PyStr(mustGet(snapshot, "snapshot_digest")); digest != contract.DigestOf(manifest) {
		t.Fatalf("snapshot digest must hash the manifest document")
	}
	status, err := engine.ComposeSnapshotStatus(snapshotID)
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	if contract.PyStr(mustGet(status.(jsonx.Object), "snapshot_id")) != snapshotID {
		t.Fatalf("status mismatch")
	}
	removed, err := engine.RemoveComposeSnapshot(context.Background(), snapshotID)
	if err != nil {
		t.Fatalf("remove: %v", err)
	}
	if contract.PyStr(mustGet(removed.(jsonx.Object), "status")) != "removed" {
		t.Fatalf("remove result: %v", removed)
	}
	if _, err := os.Stat(root); !os.IsNotExist(err) {
		t.Fatalf("snapshot root still exists: %v", err)
	}
}

func TestDeployComposeSnapshotRequiresPrivateSpec(t *testing.T) {
	cfg := executorConfig(t)
	store := state.NewMemory()
	snapshotID := "snap_" + strings.Repeat("a", 24)
	if err := os.MkdirAll(filepath.Join(cfg.SnapshotRoot, snapshotID), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := store.PutSnapshot(state.ComposeSnapshot{
		SnapshotID: snapshotID, ProjectSlug: "demo", Status: state.SnapshotReady,
		SnapshotDigest: strings.Repeat("b", 64), EdgeService: "web", EdgePort: 3000,
		ManifestJSON: `{"private_spec_sha256":"` + strings.Repeat("c", 64) + `"}`,
	}); err != nil {
		t.Fatal(err)
	}
	engine := New(cfg, store, &testkit.Runner{}, nil)
	payload := map[string]any{
		"deployment_id": "dep_0123456789abcdef01234567", "project_slug": "demo",
		"environment": "homologation", "deployment_plan_digest": strings.Repeat("d", 64),
		"config_revision": 1, "config_digest": strings.Repeat("e", 64),
		"toolchain_digest": strings.Repeat("f", 64),
		"variables":        map[string]any{}, "variables_digest": contract.DigestOf(map[string]any{}),
		"routes": []any{}, "snapshot_id": snapshotID,
	}
	_, err := engine.DeployComposeSnapshot(context.Background(), payload)
	typed, ok := contract.AsError(err)
	if !ok || typed.Code != "compose_snapshot_private_spec_invalid" {
		t.Fatalf("expected private spec guard, got %v", err)
	}
}

func mustGet(object jsonx.Object, key string) any {
	value, _ := object.Get(key)
	return value
}
