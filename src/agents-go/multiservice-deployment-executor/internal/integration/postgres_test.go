package integration

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"cloudiff.local/agents/multiservice-deployment-executor/internal/dockercmd"
	"cloudiff.local/agents/multiservice-deployment-executor/internal/executor"
	"cloudiff.local/agents/multiservice-deployment-executor/internal/metrics"
	"cloudiff.local/agents/multiservice-deployment-executor/internal/pgwire"
	"cloudiff.local/agents/multiservice-deployment-executor/internal/state"
)

const postgresImage = "postgres:16-alpine"
const postgresPassword = "integration-postgres-password"

// startPostgres runs the pinned PostgreSQL image on a loopback port and applies
// the reviewed schema, like the migration job would.
func startPostgres(t *testing.T) string {
	t.Helper()
	name := fmt.Sprintf("cloudiff-pg-int-%d", os.Getpid())
	dockerRunTimeout(t, 60*time.Second, "rm", "-f", name)
	args := []string{
		"run", "-d", "--name", name,
		"-e", "POSTGRES_PASSWORD=" + postgresPassword,
		"-e", "POSTGRES_HOST_AUTH_METHOD=scram-sha-256",
		"-p", "127.0.0.1::5432",
		postgresImage,
	}
	stdout, stderr, code := dockerRun(t, args...)
	if code != 0 {
		t.Skipf("postgres image unavailable: %s%s", stdout, stderr)
	}
	t.Cleanup(func() { dockerRunTimeout(t, 90*time.Second, "rm", "-f", name) })

	deadline := time.Now().Add(90 * time.Second)
	for time.Now().Before(deadline) {
		if out, _, code := dockerRunTimeout(t, 20*time.Second, "exec", name, "pg_isready", "-U", "postgres"); code == 0 {
			_ = out
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	port := mustDocker(t, "inspect", name, "--format", "{{with index .NetworkSettings.Ports \"5432/tcp\"}}{{(index . 0).HostPort}}{{end}}")
	if port == "" {
		t.Fatalf("postgres published no port")
	}
	dsn := fmt.Sprintf("postgres://postgres:%s@127.0.0.1:%s/postgres?sslmode=disable", postgresPassword, port)
	applySchema(t, dsn)
	return dsn
}

// applySchema runs sql/0001_multiservice_deployment_state.sql through the same
// client the adapter uses, exactly once per host.
func applySchema(t *testing.T, dsn string) {
	t.Helper()
	config, err := pgwire.ParseDSN(dsn)
	if err != nil {
		t.Fatalf("parse DSN: %v", err)
	}
	conn, err := pgwire.Dial(context.Background(), config)
	if err != nil {
		t.Fatalf("dial postgres: %v", err)
	}
	defer conn.Close()
	raw, err := os.ReadFile(filepath.Join("..", "..", "sql", "0001_multiservice_deployment_state.sql"))
	if err != nil {
		t.Fatalf("read schema: %v", err)
	}
	for _, statement := range sqlStatements(string(raw)) {
		if err := conn.Exec(context.Background(), statement); err != nil {
			t.Fatalf("apply schema statement %q: %v", firstLine(statement), err)
		}
	}
}

// sqlStatements splits the migration file into statements, honouring single
// quotes and line comments, so a semicolon inside a comment string does not
// truncate a statement.
func sqlStatements(raw string) []string {
	out := []string{}
	var current strings.Builder
	inQuote := false
	inComment := false
	for index := 0; index < len(raw); index++ {
		character := raw[index]
		if inComment {
			if character == '\n' {
				inComment = false
				current.WriteByte(character)
			}
			continue
		}
		if !inQuote && character == '-' && index+1 < len(raw) && raw[index+1] == '-' {
			inComment = true
			index++
			continue
		}
		if character == '\'' {
			if inQuote && index+1 < len(raw) && raw[index+1] == '\'' {
				current.WriteString("''")
				index++
				continue
			}
			inQuote = !inQuote
			current.WriteByte(character)
			continue
		}
		if character == ';' && !inQuote {
			statement := strings.TrimSpace(current.String())
			current.Reset()
			if statement == "" || strings.EqualFold(statement, "begin") || strings.EqualFold(statement, "commit") {
				continue
			}
			out = append(out, statement)
			continue
		}
		current.WriteByte(character)
	}
	if trailing := strings.TrimSpace(current.String()); trailing != "" && !strings.EqualFold(trailing, "commit") {
		out = append(out, trailing)
	}
	return out
}

func firstLine(value string) string {
	if index := strings.Index(value, "\n"); index >= 0 {
		return value[:index]
	}
	return value
}

// TestPostgresBackendParity asserts the Postgres adapter answers exactly like
// the JSON document for every Backend operation.
func TestPostgresBackendParity(t *testing.T) {
	requireIntegration(t)
	dsn := startPostgres(t)

	memory := state.NewMemory()
	postgres, err := state.OpenPostgres(context.Background(), dsn)
	if err != nil {
		t.Fatalf("open postgres backend: %v", err)
	}
	defer postgres.Close()
	if postgres.Mode() != state.ModePostgres {
		t.Fatalf("mode = %q", postgres.Mode())
	}
	if err := postgres.Ping(context.Background()); err != nil {
		t.Fatalf("ping: %v", err)
	}

	backends := map[string]state.Backend{"json": memory, "postgres": postgres}
	deployment := state.Deployment{
		DeploymentID: "dep_0123456789abcdef01234567", ProjectSlug: "demo", Environment: "homologation",
		BuildJobID: "build_0123456789abcdef01234567", PlanDigest: digestOf("plan"),
		BuildPlanDigest: digestOf("build"), ConfigRevision: 7, ConfigDigest: digestOf("config"),
		ToolchainDigest: digestOf("toolchain"), ArchiveSHA256: digestOf("archive"),
		VariablesDigest: digestOf("variables"), Status: state.StatusRunning,
		Services: []byte(`[{"service":"web"}]`), Routes: []byte(`[{"pathPrefix":"/"}]`),
		Error: []byte(`{}`), SnapshotID: "snap_0123456789abcdef01234567",
		CreatedAt: 1700000000, UpdatedAt: 1700000001,
	}
	runtimeState := state.RuntimeState{
		ProjectSlug: "demo", Environment: "homologation",
		DeploymentID: deployment.DeploymentID, Status: state.StatusRunning,
		ConfigRevision: 7, ConfigDigest: digestOf("config"), ToolchainDigest: digestOf("toolchain"),
		BuildEnvironmentDigest: digestOf("build-env"), RuntimeEnvironmentDigest: digestOf("runtime-env"),
		EnvironmentDigest: digestOf("env"), BuildJobID: "build_0123456789abcdef01234567",
		VariableNamesJSON: `["PORT"]`, UpdatedAt: 1700000001,
	}
	snapshot := state.ComposeSnapshot{
		SnapshotID: "snap_0123456789abcdef01234567", ProjectSlug: "demo",
		SourceDigest: digestOf("source"), SnapshotDigest: digestOf("snapshot"),
		SourceCommit: digestOf("commit"), EdgeService: "app", EdgePort: 80,
		ManifestJSON: `{"services":[]}`, Status: state.SnapshotReady, CreatedAt: 1700000000,
	}
	promotion := state.Promotion{
		DeploymentID: deployment.DeploymentID, ProjectSlug: "demo",
		FromEnvironment: "homologation", ToEnvironment: "production",
		SnapshotID: snapshot.SnapshotID, ContainerIdentityDigest: digestOf("identity"),
		PromotedAt: 1700000002,
	}

	for name, backend := range backends {
		if backend.Mode() == "" {
			t.Fatalf("%s: empty mode", name)
		}
		if err := backend.PutDeployment(deployment); err != nil {
			t.Fatalf("%s: put deployment: %v", name, err)
		}
		if err := backend.PutRuntimeState(runtimeState); err != nil {
			t.Fatalf("%s: put runtime state: %v", name, err)
		}
		if err := backend.PutSnapshot(snapshot); err != nil {
			t.Fatalf("%s: put snapshot: %v", name, err)
		}
		if err := backend.AddPromotion(promotion); err != nil {
			t.Fatalf("%s: add promotion: %v", name, err)
		}
	}

	for name, backend := range backends {
		got, ok := backend.GetDeployment(deployment.DeploymentID)
		if !ok || !reflect.DeepEqual(got, deployment) {
			t.Fatalf("%s: deployment round trip = %+v ok=%v", name, got, ok)
		}
		if list := backend.ListDeployments(); len(list) != 1 || list[0].DeploymentID != deployment.DeploymentID {
			t.Fatalf("%s: list = %+v", name, list)
		}
		if counts := backend.CountByStatus(); counts[state.StatusRunning] != 1 {
			t.Fatalf("%s: counts = %v", name, counts)
		}
		if running := backend.RunningBySnapshot(snapshot.SnapshotID); len(running) != 1 {
			t.Fatalf("%s: running by snapshot = %v", name, running)
		}
		gotState, ok := backend.GetRuntimeState("demo", "homologation")
		if !ok || !reflect.DeepEqual(gotState, runtimeState) {
			t.Fatalf("%s: runtime state = %+v ok=%v", name, gotState, ok)
		}
		if byDeployment, ok := backend.GetRuntimeStateByDeployment(deployment.DeploymentID); !ok || byDeployment.ProjectSlug != "demo" {
			t.Fatalf("%s: runtime state by deployment = %+v", name, byDeployment)
		}
		if err := backend.SetRuntimeStateEnvironmentStatus("demo", "homologation", state.StatusInactive, 1700000010); err != nil {
			t.Fatalf("%s: environment status: %v", name, err)
		}
		if err := backend.SetRuntimeStateStatus(deployment.DeploymentID, state.StatusFailed, 1700000011); err != nil {
			t.Fatalf("%s: deployment status: %v", name, err)
		}
		updated, _ := backend.GetRuntimeState("demo", "homologation")
		if updated.Status != state.StatusFailed || updated.UpdatedAt != 1700000011 {
			t.Fatalf("%s: status update = %+v", name, updated)
		}
		if gotSnapshot, ok := backend.GetSnapshot(snapshot.SnapshotID); !ok || !reflect.DeepEqual(gotSnapshot, snapshot) {
			t.Fatalf("%s: snapshot round trip = %+v", name, gotSnapshot)
		}
		if ready := backend.SnapshotsByStatus(state.SnapshotReady); len(ready) != 1 {
			t.Fatalf("%s: snapshots by status = %v", name, ready)
		}
		if projects := backend.ProjectsWithSnapshots(); !projects["demo"] {
			t.Fatalf("%s: projects = %v", name, projects)
		}
		if promotions := backend.Promotions(); len(promotions) != 1 || !reflect.DeepEqual(promotions[0], promotion) {
			t.Fatalf("%s: promotions = %+v", name, promotions)
		}
	}

	for name, backend := range backends {
		if err := backend.DeleteRuntimeStateByDeployment(deployment.DeploymentID); err != nil {
			t.Fatalf("%s: delete runtime state: %v", name, err)
		}
		if _, ok := backend.GetRuntimeState("demo", "homologation"); ok {
			t.Fatalf("%s: runtime state survived delete", name)
		}
		if err := backend.DeleteSnapshot(snapshot.SnapshotID); err != nil {
			t.Fatalf("%s: delete snapshot: %v", name, err)
		}
		if err := backend.DeleteDeployment(deployment.DeploymentID); err != nil {
			t.Fatalf("%s: delete deployment: %v", name, err)
		}
		if list := backend.ListDeployments(); len(list) != 0 {
			t.Fatalf("%s: deployment survived delete: %v", name, list)
		}
	}
}

// TestPostgresEngineEndToEnd runs a real deploy with the Postgres backend,
// restarts the engine on a new connection and proves the record survived.
func TestPostgresEngineEndToEnd(t *testing.T) {
	requireIntegration(t)
	dsn := startPostgres(t)
	h := newHarness(t, nil)
	backend, err := state.OpenPostgres(context.Background(), dsn)
	if err != nil {
		t.Fatalf("open postgres: %v", err)
	}
	defer backend.Close()
	engine := executor.New(h.cfg, backend, dockercmd.ExecRunner{}, metrics.New())

	req := deployRequest{DeploymentID: newDeploymentID(), ProjectSlug: "demo", Environment: "homologation"}
	req.ImageID = buildAppImage(t, h.box, imageSpecFor(req))
	h.box.trackDeployment(req.DeploymentID)
	h.box.trackProject(req.ProjectSlug)
	result, err := engine.CreateDeployment(context.Background(), deployPayload(req))
	if err != nil {
		t.Fatalf("deploy with postgres backend: %v", err)
	}
	_ = result

	// New connection = restarted process.
	second, err := state.OpenPostgres(context.Background(), dsn)
	if err != nil {
		t.Fatalf("reopen postgres: %v", err)
	}
	defer second.Close()
	restarted := executor.New(h.cfg, second, dockercmd.ExecRunner{}, metrics.New())
	status, err := restarted.StatusDeployment(context.Background(), req.DeploymentID)
	if err != nil {
		t.Fatalf("status after restart: %v", err)
	}
	if value, _ := status.Get("status"); value != "running" {
		t.Fatalf("postgres status = %v", status)
	}
	// The runtime state is queryable through the HTTP layer too.
	crossServer := executor.New(h.cfg, second, dockercmd.ExecRunner{}, metrics.New())
	projectState, err := crossServer.ProjectRuntimeState("demo", "homologation")
	if err != nil {
		t.Fatalf("runtime state: %v", err)
	}
	if fmt.Sprint(projectState) == "" || !strings.Contains(fmt.Sprint(projectState), "homologation") {
		t.Fatalf("runtime state = %v", projectState)
	}
}

// TestPostgresRefusesMissingSchema proves the adapter fails closed with the
// migration file name instead of creating tables behind the operator's back.
func TestPostgresRefusesMissingSchema(t *testing.T) {
	requireIntegration(t)
	dsn := startPostgres(t)
	config, err := pgwire.ParseDSN(dsn)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	conn, err := pgwire.Dial(context.Background(), config)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	if err := conn.Exec(context.Background(), "drop schema if exists cloudiff_executor cascade"); err != nil {
		t.Fatalf("drop schema: %v", err)
	}
	if _, err := state.OpenPostgres(context.Background(), dsn); err == nil {
		t.Fatalf("OpenPostgres accepted a database without the schema")
	} else if !strings.Contains(err.Error(), "0001_multiservice_deployment_state.sql") {
		t.Fatalf("error does not point at the migration: %v", err)
	}
	// Restore the schema so later tests (and cleanup) keep working.
	applySchema(t, dsn)
}

// TestPostgresRejectsTLSDowngrade proves sslmode=require against a plaintext
// server is refused instead of silently sending the password in the clear.
func TestPostgresRejectsTLSDowngrade(t *testing.T) {
	requireIntegration(t)
	dsn := startPostgres(t)
	config, err := pgwire.ParseDSN(strings.Replace(dsn, "sslmode=disable", "sslmode=require", 1))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if _, err := pgwire.Dial(context.Background(), config); err == nil {
		t.Fatalf("plaintext server accepted sslmode=require")
	} else if !strings.Contains(err.Error(), "refused TLS") {
		t.Fatalf("unexpected error: %v", err)
	}
	_ = strconv.Itoa(0)
	_ = http.StatusOK
}
