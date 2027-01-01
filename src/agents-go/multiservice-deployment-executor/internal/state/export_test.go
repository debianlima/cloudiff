package state

import (
	"crypto/sha256"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

const legacySchema = `
import json, sqlite3, sys
conn = sqlite3.connect(sys.argv[1])
conn.executescript('''
create table deployments(
  deployment_id text primary key,
  project_slug text not null,
  environment text not null,
  build_job_id text not null,
  plan_digest text not null,
  build_plan_digest text not null,
  config_revision integer not null,
  config_digest text not null,
  toolchain_digest text not null,
  archive_sha256 text not null,
  variables_digest text not null,
  status text not null,
  services_json text not null,
  routes_json text not null,
  error_json text not null default '{}',
  created_at integer not null,
  updated_at integer not null
);
create table runtime_states(
  project_slug text not null,
  environment text not null,
  deployment_id text not null,
  status text not null,
  config_revision integer not null,
  config_digest text not null,
  toolchain_digest text not null,
  build_environment_digest text not null,
  runtime_environment_digest text not null,
  environment_digest text not null,
  build_job_id text not null,
  variable_names_json text not null,
  updated_at integer not null,
  primary key(project_slug,environment)
);
create table compose_snapshots(
  snapshot_id text primary key,
  project_slug text not null,
  source_digest text not null,
  snapshot_digest text not null,
  source_commit text not null,
  edge_service text not null,
  edge_port integer not null,
  manifest_json text not null,
  status text not null,
  created_at integer not null
);
create table deployment_promotions(
  id integer primary key autoincrement,
  deployment_id text not null,
  project_slug text not null,
  from_environment text not null,
  to_environment text not null,
  snapshot_id text not null default '',
  container_identity_digest text not null,
  promoted_at integer not null
);
''')
# The reference adds snapshot_id with ALTER on upgrade; the exporter must handle
# a legacy file that already has it (and one that does not).
conn.execute("alter table deployments add column snapshot_id text not null default ''")
services = json.dumps([{"service": "web", "host_port": 1234, "container_name": "cloudif-dep_web"}], separators=(",", ":"), ensure_ascii=False)
routes = json.dumps([{"pathPrefix": "/", "service": "web", "stripPrefix": False}], separators=(",", ":"))
error = json.dumps({"code": "legacy_error"}, separators=(",", ":"))
conn.execute(
  "insert into deployments values (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)",
  ("dep_0123456789abcdef01234567", "demo", "homologation",
   "build_0123456789abcdef01234567", "a" * 64, "b" * 64, 7,
   "c" * 64, "d" * 64, "e" * 64, "f" * 64, "running",
   services, routes, error, 1700000000, 1700000001, "snap_0123456789abcdef01234567"),
)
names = json.dumps({"web": ["PORT", "SECRET"]}, separators=(",", ":"))
conn.execute(
  "insert into runtime_states values (?,?,?,?,?,?,?,?,?,?,?,?,?)",
  ("demo", "homologation", "dep_0123456789abcdef01234567", "running", 7,
   "c" * 64, "d" * 64, "1" * 64, "2" * 64, "3" * 64,
   "build_0123456789abcdef01234567", names, 1700000001),
)
manifest = json.dumps({"source_kind": "preview-runtime"}, separators=(",", ":"))
conn.execute(
  "insert into compose_snapshots values (?,?,?,?,?,?,?,?,?,?)",
  ("snap_0123456789abcdef01234567", "demo", "4" * 64, "5" * 64, "6" * 40,
   "app", 80, manifest, "ready", 1700000000),
)
conn.execute(
  "insert into deployment_promotions(deployment_id, project_slug, from_environment, to_environment, snapshot_id, container_identity_digest, promoted_at) values (?,?,?,?,?,?,?)",
  ("dep_0123456789abcdef01234567", "demo", "homologation", "production",
   "snap_0123456789abcdef01234567", "9" * 64, 1700000002),
)
conn.commit()
conn.close()
`

func findPython(t *testing.T) string {
	t.Helper()
	for _, name := range []string{"python3", "python", "py"} {
		path, err := exec.LookPath(name)
		if err != nil {
			continue
		}
		// Windows ships a Microsoft Store stub named python3 that fails at
		// runtime; probe that the interpreter actually executes.
		if err := exec.Command(path, "-c", "import sqlite3").Run(); err == nil {
			return path
		}
	}
	t.Skip("no working python3/python with sqlite3 available; export parity test skipped")
	return ""
}

func TestLegacySQLiteExportParity(t *testing.T) {
	python := findPython(t)
	root := t.TempDir()
	fixture := filepath.Join(root, "fixture.py")
	if err := os.WriteFile(fixture, []byte(legacySchema), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	database := filepath.Join(root, "deployments.db")
	cmd := exec.Command(python, fixture, database)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build legacy sqlite fixture: %v\n%s", err, output)
	}
	before, err := os.ReadFile(database)
	if err != nil {
		t.Fatalf("read fixture database: %v", err)
	}
	beforeHash := sha256.Sum256(before)

	output := filepath.Join(root, "state-export.json")
	script := filepath.Join("..", "..", "tools", "export_state.py")
	cmd = exec.Command(python, script, "--database", database, "--output", output)
	stdout, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("run exporter: %v\n%s", err, stdout)
	}
	// The exporter prints per-table counts just like the cutover gate requires.
	var counts map[string]int
	if err := json.Unmarshal(stdout, &counts); err != nil {
		t.Fatalf("exporter counts %q: %v", stdout, err)
	}
	wantCounts := map[string]int{
		"deployments": 1, "runtime_states": 1,
		"compose_snapshots": 1, "deployment_promotions": 1,
	}
	if !reflect.DeepEqual(counts, wantCounts) {
		t.Fatalf("exporter counts = %v, want %v", counts, wantCounts)
	}
	after, err := os.ReadFile(database)
	if err != nil {
		t.Fatalf("read fixture database after export: %v", err)
	}
	if sha256.Sum256(after) != beforeHash {
		t.Fatal("exporter modified the source database")
	}

	store, err := Open(output)
	if err != nil {
		t.Fatalf("open exported state: %v", err)
	}
	deployment, ok := store.GetDeployment("dep_0123456789abcdef01234567")
	if !ok {
		t.Fatal("exported deployment missing")
	}
	wantDeployment := Deployment{
		DeploymentID: "dep_0123456789abcdef01234567", ProjectSlug: "demo",
		Environment: "homologation", BuildJobID: "build_0123456789abcdef01234567",
		PlanDigest: strings.Repeat("a", 64), BuildPlanDigest: strings.Repeat("b", 64),
		ConfigRevision: 7, ConfigDigest: strings.Repeat("c", 64),
		ToolchainDigest: strings.Repeat("d", 64), ArchiveSHA256: strings.Repeat("e", 64),
		VariablesDigest: strings.Repeat("f", 64), Status: StatusRunning,
		Services:   json.RawMessage(`[{"service":"web","host_port":1234,"container_name":"cloudif-dep_web"}]`),
		Routes:     json.RawMessage(`[{"pathPrefix":"/","service":"web","stripPrefix":false}]`),
		Error:      json.RawMessage(`{"code":"legacy_error"}`),
		SnapshotID: "snap_0123456789abcdef01234567",
		CreatedAt:  1700000000, UpdatedAt: 1700000001,
	}
	if !reflect.DeepEqual(deployment, wantDeployment) {
		t.Fatalf("deployment parity:\n got %+v\nwant %+v", deployment, wantDeployment)
	}
	runtimeState, ok := store.GetRuntimeState("demo", "homologation")
	if !ok {
		t.Fatal("exported runtime state missing")
	}
	wantRuntime := RuntimeState{
		ProjectSlug: "demo", Environment: "homologation",
		DeploymentID: "dep_0123456789abcdef01234567", Status: StatusRunning,
		ConfigRevision: 7, ConfigDigest: strings.Repeat("c", 64),
		ToolchainDigest:          strings.Repeat("d", 64),
		BuildEnvironmentDigest:   strings.Repeat("1", 64),
		RuntimeEnvironmentDigest: strings.Repeat("2", 64),
		EnvironmentDigest:        strings.Repeat("3", 64),
		BuildJobID:               "build_0123456789abcdef01234567",
		VariableNamesJSON:        `{"web":["PORT","SECRET"]}`, UpdatedAt: 1700000001,
	}
	if !reflect.DeepEqual(runtimeState, wantRuntime) {
		t.Fatalf("runtime state parity:\n got %+v\nwant %+v", runtimeState, wantRuntime)
	}
	snapshot, ok := store.GetSnapshot("snap_0123456789abcdef01234567")
	if !ok {
		t.Fatal("exported snapshot missing")
	}
	wantSnapshot := ComposeSnapshot{
		SnapshotID: "snap_0123456789abcdef01234567", ProjectSlug: "demo",
		SourceDigest: strings.Repeat("4", 64), SnapshotDigest: strings.Repeat("5", 64),
		SourceCommit: strings.Repeat("6", 40), EdgeService: "app", EdgePort: 80,
		ManifestJSON: `{"source_kind":"preview-runtime"}`,
		Status:       SnapshotReady, CreatedAt: 1700000000,
	}
	if !reflect.DeepEqual(snapshot, wantSnapshot) {
		t.Fatalf("snapshot parity:\n got %+v\nwant %+v", snapshot, wantSnapshot)
	}
	promotions := store.Promotions()
	if len(promotions) != 1 {
		t.Fatalf("promotions = %+v", promotions)
	}
	wantPromotion := Promotion{
		DeploymentID: "dep_0123456789abcdef01234567", ProjectSlug: "demo",
		FromEnvironment: "homologation", ToEnvironment: "production",
		SnapshotID:              "snap_0123456789abcdef01234567",
		ContainerIdentityDigest: strings.Repeat("9", 64), PromotedAt: 1700000002,
	}
	if !reflect.DeepEqual(promotions[0], wantPromotion) {
		t.Fatalf("promotion parity:\n got %+v\nwant %+v", promotions[0], wantPromotion)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(output)
		if err != nil {
			t.Fatalf("stat export: %v", err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("export mode = %v, want 0600", info.Mode().Perm())
		}
	}
}
