package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"cloudiff.local/agents/komodo-agent/internal/dockerops"
	"cloudiff.local/agents/komodo-agent/internal/hostcmd"
	"cloudiff.local/agents/komodo-agent/internal/state"
)

func newPublicationEnv(t *testing.T) (*testEnv, *fakeHost, *dockerops.Fake) {
	t.Helper()
	env, fh := newHostEnv(t)
	env.api.stackRoot = t.TempDir()
	env.api.projectStateDir = t.TempDir()
	env.api.baseStateDir = t.TempDir()
	env.api.publicationRoot = t.TempDir()
	env.api.publicationSecretsRoot = t.TempDir()
	env.api.stageRuntimeRoot = t.TempDir()
	env.api.deployCheckoutWait = 0
	policy, err := env.api.publicationDockerPolicy()
	if err != nil {
		t.Fatalf("publication policy: %v", err)
	}
	fake := dockerops.NewFake(policy)
	env.api.dockerOps = fake
	return env, fh, fake
}

func hasCallOp(calls []dockerops.FakeCall, op string) []dockerops.FakeCall {
	out := []dockerops.FakeCall{}
	for _, call := range calls {
		if call.Op == op {
			out = append(out, call)
		}
	}
	return out
}

func argvContains(argv []string, want string) bool {
	for _, arg := range argv {
		if arg == want {
			return true
		}
	}
	return false
}

// --- publication/deploy --------------------------------------------------------

func TestPublicationDeployHappyPath(t *testing.T) {
	env, fh, fake := newPublicationEnv(t)
	baseDir := filepath.Join(env.api.stackRoot, "cloudif-demo")
	if err := os.MkdirAll(filepath.Join(baseDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	commit := strings.Repeat("a", 40)
	baseID := "sha256:" + strings.Repeat("b", 64)
	digest := strings.Repeat("e", 64)
	expectedImage := "cloudif/publication-p1-d1:phplatest-node22"
	fake.SeedContainer(dockerops.ContainerInspect{
		ID: strings.Repeat("c", 64), Name: "/cloudif-p1-d1-web",
		State:  dockerops.ContainerState{Status: "running", Running: true, Health: &dockerops.HealthState{Status: "healthy"}},
		Config: dockerops.ContainerConfig{Image: expectedImage},
	})
	fh.handler = func(name string, args []string, stdin string) hostcmd.Result {
		if name == "git" {
			switch {
			case hasArg(args, "fetch"):
				return hostcmd.Result{ExitCode: 0}
			case hasArg(args, "rev-parse"):
				return hostcmd.Result{ExitCode: 0, Stdout: commit + "\n"}
			case hasArg(args, "ls-tree"):
				return hostcmd.Result{ExitCode: 0, Stdout: "index.php\nassets/app.js\nREADME.md\nDockerfile\n.env\n"}
			case hasArg(args, "show"):
				last := args[len(args)-1]
				switch last {
				case commit + ":index.php":
					return hostcmd.Result{ExitCode: 0, Stdout: "<?php echo 'ok';"}
				case commit + ":assets/app.js":
					return hostcmd.Result{ExitCode: 0, Stdout: "console.log(1);"}
				}
				return hostcmd.Result{ExitCode: 1}
			}
			return hostcmd.Result{ExitCode: 1}
		}
		if name == "docker" && len(args) >= 3 && args[0] == "image" && args[1] == "inspect" {
			ref := args[2]
			format := hasArg(args, "--format")
			if ref == baseID && format {
				return hostcmd.Result{ExitCode: 0, Stdout: baseID + "\n"}
			}
			if ref == "cloudif/project-1:base-r1" {
				if format {
					return hostcmd.Result{ExitCode: 0, Stdout: baseID + "\n"}
				}
				return hostcmd.Result{ExitCode: 0, Stdout: `[{"Id":"` + baseID + `","Config":{"Entrypoint":["/usr/bin/supervisord"],"Cmd":["-n"]}}]`}
			}
		}
		return hostcmd.Result{ExitCode: 1}
	}
	env.komodo.override = func(op string, params map[string]any) (int, string) {
		switch op {
		case "CreateStack":
			return http.StatusOK, `{"_id":{"$oid":"dddddddddddddddddddddddd"}}`
		case "DeployStack":
			return http.StatusOK, `{"ok":true}`
		case "ListTerminals":
			return http.StatusOK, `[]`
		case "CreateTerminal":
			return http.StatusOK, `{"ok":true}`
		}
		return http.StatusOK, defaultKomodoResponse(op)
	}
	body := `{"project":"demo","public_number":1,"deploy_number":1,"commit":"` + commit + `",` +
		`"base_revision":1,"base_image":"cloudif/project-1:base-r1","base_image_id":"` + baseID + `",` +
		`"environment_variables":{"APP_KEY":"secret-value","B":"2"},"environment_revision":2,` +
		`"environment_digest":"` + digest + `","actor":"ana"}`
	rec := env.do(http.MethodPost, "/komodo/publication/deploy", body, pubAuth())
	if rec.Code != http.StatusOK {
		t.Fatalf("deploy = %d body=%s", rec.Code, rec.Body)
	}
	out := decodeBody(t, rec)
	if out["ok"] != true || out["project"] != "demo" || out["commit"] != commit ||
		out["stack_name"] != "cloudif-p1-d1" || out["container"] != "cloudif-p1-d1-web" ||
		out["healthy"] != true || out["expected_image"] != expectedImage ||
		out["source"] != "git_commit" || out["publication_source"] != "root" ||
		out["materialization"] != "local_base_derived" ||
		out["baseRevision"].(float64) != 1 || out["baseImageId"] != baseID ||
		out["environmentRevision"].(float64) != 2 || out["environmentDigest"] != digest ||
		out["secretValuesIncluded"] != false || out["variableValuesReturned"] != false ||
		out["republished"] != false || out["content_digest"] == "" {
		t.Fatalf("deploy body = %s", rec.Body)
	}
	if strings.Contains(rec.Body.String(), "secret-value") {
		t.Fatalf("deploy response leaked a secret value: %s", rec.Body)
	}
	names := out["variableNames"].([]any)
	if len(names) != 2 || names[0] != "APP_KEY" || names[1] != "B" {
		t.Fatalf("variableNames = %#v", names)
	}
	if out["create"] != nil || out["created"] != true {
		t.Fatalf("created flag = %#v", out["created"])
	}
	// Environment written to publication-secrets and staged into the stack dir.
	envFile := filepath.Join(env.api.publicationSecretsRoot, "p1", "d1", "runtime.env")
	raw, err := os.ReadFile(envFile)
	if err != nil || string(raw) != "APP_KEY=\"secret-value\"\nB=\"2\"\n" {
		t.Fatalf("publication env = %q err=%v", raw, err)
	}
	stackDir := filepath.Join(env.api.stackRoot, "cloudif-p1-d1")
	stagedEnv, err := os.ReadFile(filepath.Join(stackDir, "runtime-config", "runtime.env"))
	if err != nil || string(stagedEnv) != string(raw) {
		t.Fatalf("staged runtime.env = %q err=%v", stagedEnv, err)
	}
	compose, err := os.ReadFile(filepath.Join(stackDir, "docker-compose.yml"))
	if err != nil || !strings.Contains(string(compose), "container_name: cloudif-p1-d1-web") ||
		!strings.Contains(string(compose), expectedImage) {
		t.Fatalf("compose = %s err=%v", compose, err)
	}
	sourceFile, err := os.ReadFile(filepath.Join(stackDir, "source", "index.php"))
	if err != nil || string(sourceFile) != "<?php echo 'ok';" {
		t.Fatalf("staged source = %q err=%v", sourceFile, err)
	}
	if _, err := os.Stat(filepath.Join(stackDir, "source", "README.md")); !os.IsNotExist(err) {
		t.Fatalf("blocked root file was staged: %v", err)
	}
	if _, err := os.Stat(filepath.Join(env.api.publicationRoot, "p1", "d1", ".cloudif-runtime-snapshot.json")); err != nil {
		t.Fatalf("snapshot missing: %v", err)
	}
	rt, err := env.store.GetPublicationRuntime(context.Background(), "demo", 1, 1)
	if err != nil || rt.Status != "ready" || rt.Container != "cloudif-p1-d1-web" || rt.StackName != "cloudif-p1-d1" {
		t.Fatalf("publication runtime = %+v err=%v", rt, err)
	}
	builds := hasCallOp(fake.Calls(), dockerops.OpBuild)
	if len(builds) != 1 || !argvContains(builds[0].Argv, expectedImage) {
		t.Fatalf("build calls = %+v", builds)
	}
	stacks := env.komodo.paramsFor("CreateStack")
	if len(stacks) != 1 || stacks[0]["name"] != "cloudif-p1-d1" {
		t.Fatalf("CreateStack params = %#v", stacks)
	}
	cfg := stacks[0]["config"].(map[string]any)
	if cfg["files_on_host"] != true || cfg["run_build"] != false || cfg["commit"] != commit ||
		cfg["file_paths"].([]any)[0] != "docker-compose.yml" || cfg["run_directory"] != stackDir ||
		cfg["server_id"] != "srv-1" {
		t.Fatalf("stack config = %#v", cfg)
	}
}

func TestPublicationDeployImmutableConflictsAndSnapshotReuse(t *testing.T) {
	env, fh, fake := newPublicationEnv(t)
	baseDir := filepath.Join(env.api.stackRoot, "cloudif-demo")
	if err := os.MkdirAll(filepath.Join(baseDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	commit := strings.Repeat("a", 40)
	otherCommit := strings.Repeat("d", 40)
	baseID := "sha256:" + strings.Repeat("b", 64)
	env.store.UpsertPublicationRuntime(context.Background(), state.PublicationRuntime{
		Project: "demo", PublicNumber: 1, DeployNumber: 1, Status: "ready", IsActive: 0,
	})
	snap := filepath.Join(env.api.publicationRoot, "p1", "d1")
	if err := os.MkdirAll(snap, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(snap, ".cloudif-commit"), []byte(otherCommit+"\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	fh.handler = func(name string, args []string, stdin string) hostcmd.Result {
		if name == "git" && hasArg(args, "rev-parse") {
			return hostcmd.Result{ExitCode: 0, Stdout: commit + "\n"}
		}
		return hostcmd.Result{ExitCode: 0}
	}
	rec := env.do(http.MethodPost, "/komodo/publication/deploy",
		`{"project":"demo","public_number":1,"deploy_number":1}`, pubAuth())
	if rec.Code != http.StatusConflict || decodeBody(t, rec)["error"] != "immutable_deploy_conflict" {
		t.Fatalf("immutable deploy = %d body=%s", rec.Code, rec.Body)
	}
	body := decodeBody(t, rec)
	if body["existing_commit"] != otherCommit || body["requested_commit"] != commit {
		t.Fatalf("immutable conflict body = %s", rec.Body)
	}

	// Non-immutable snapshot mismatch discards the old snapshot and rebuilds it.
	if err := env.store.UpsertPublicationRuntime(context.Background(), state.PublicationRuntime{
		Project: "demo", PublicNumber: 1, DeployNumber: 1, Status: "failed", IsActive: 0,
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(snap, ".cloudif-commit"), []byte(commit+"\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	snapshot := map[string]any{
		"schemaVersion": 1, "project": "demo", "publicNumber": 1, "deployNumber": 1,
		"commit": commit, "baseRevision": 1, "baseImage": "cloudif/project-1:base-r1",
		"baseImageId": baseID, "environmentRevision": 5, "environmentDigest": strings.Repeat("1", 64),
		"variableNames": []string{"A"}, "createdAt": "2026-01-01T00:00:00-0300",
	}
	rawSnap, _ := json.Marshal(snapshot)
	if err := os.WriteFile(filepath.Join(snap, ".cloudif-runtime-snapshot.json"), rawSnap, 0o640); err != nil {
		t.Fatal(err)
	}
	makeEnv := func() {
		if err := os.MkdirAll(filepath.Join(snap, "source"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(snap, "source", "index.php"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	makeEnv()
	env.store.UpsertPublicationRuntime(context.Background(), state.PublicationRuntime{
		Project: "demo", PublicNumber: 1, DeployNumber: 1, Status: "ready", IsActive: 0,
	})
	rec = env.do(http.MethodPost, "/komodo/publication/deploy",
		`{"project":"demo","public_number":1,"deploy_number":1,"base_image_id":"`+baseID+`","base_revision":1,"environment_revision":9}`, pubAuth())
	if rec.Code != http.StatusConflict || decodeBody(t, rec)["error"] != "immutable_runtime_snapshot_conflict" {
		t.Fatalf("immutable snapshot = %d body=%s", rec.Code, rec.Body)
	}

	// Immutable snapshot with matching identity is reused without any build.
	env.komodo.override = func(op string, params map[string]any) (int, string) {
		switch op {
		case "CreateStack":
			return http.StatusOK, `{"_id":{"$oid":"eeeeeeeeeeeeeeeeeeeeeeee"}}`
		case "ListTerminals":
			return http.StatusOK, `[]`
		case "CreateTerminal":
			return http.StatusOK, `{"ok":true}`
		case "UpdateStack":
			return http.StatusOK, `{"ok":true}`
		case "DeployStack":
			return http.StatusOK, `{"ok":true}`
		}
		return http.StatusOK, defaultKomodoResponse(op)
	}
	fh.handler = func(name string, args []string, stdin string) hostcmd.Result {
		if name == "git" {
			switch {
			case hasArg(args, "fetch"):
				return hostcmd.Result{ExitCode: 0}
			case hasArg(args, "rev-parse"):
				return hostcmd.Result{ExitCode: 0, Stdout: commit + "\n"}
			}
		}
		if name == "docker" && len(args) >= 3 && args[0] == "image" && args[1] == "inspect" {
			if hasArg(args, "--format") {
				return hostcmd.Result{ExitCode: 0, Stdout: baseID + "\n"}
			}
			return hostcmd.Result{ExitCode: 0, Stdout: `[{"Id":"` + baseID + `","Config":{"Entrypoint":["cmd"],"Cmd":[]}}]`}
		}
		return hostcmd.Result{ExitCode: 1}
	}
	// The previous legacy deploy left a stack with this name so UpdateStack is used.
	env.store.UpsertPublicationRuntime(context.Background(), state.PublicationRuntime{
		Project: "demo", PublicNumber: 1, DeployNumber: 1, Status: "ready", IsActive: 0,
	})
	// A deploy for a different deploy number reuses the stack list name check.
	if err := os.WriteFile(filepath.Join(snap, ".cloudif-commit"), []byte(commit+"\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	// Seed the health container for the expected image on deploy 2 and copy
	// the snapshot as deploy 2's snapshot.
	dep2Snap := filepath.Join(env.api.publicationRoot, "p1", "d2")
	if err := os.MkdirAll(filepath.Join(dep2Snap, "source"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dep2Snap, "source", "index.php"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dep2Snap, ".cloudif-commit"), []byte(commit+"\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	snapshot2 := map[string]any{
		"schemaVersion": 1, "project": "demo", "publicNumber": 1, "deployNumber": 2,
		"commit": commit, "baseRevision": 1, "baseImage": "cloudif/project-1:base-r1",
		"baseImageId": baseID, "environmentRevision": 9, "environmentDigest": "",
		"variableNames": []string{"A"}, "createdAt": "2026-01-01T00:00:00-0300",
	}
	rawSnap2, _ := json.Marshal(snapshot2)
	if err := os.WriteFile(filepath.Join(dep2Snap, ".cloudif-runtime-snapshot.json"), rawSnap2, 0o640); err != nil {
		t.Fatal(err)
	}
	image2 := "cloudif/publication-p1-d2:phplatest-node22"
	fake.SeedContainer(dockerops.ContainerInspect{
		ID: strings.Repeat("c", 64), Name: "/cloudif-p1-d2-web",
		State:  dockerops.ContainerState{Status: "running", Running: true, Health: &dockerops.HealthState{Status: "healthy"}},
		Config: dockerops.ContainerConfig{Image: image2},
	})
	rec = env.do(http.MethodPost, "/komodo/publication/deploy",
		`{"project":"demo","public_number":1,"deploy_number":2,"commit":"`+commit+`","base_image_id":"`+baseID+`","base_revision":1,"environment_revision":9}`, pubAuth())
	if rec.Code != http.StatusOK {
		t.Fatalf("deploy snapshot reuse = %d body=%s", rec.Code, rec.Body)
	}
	out := decodeBody(t, rec)
	if out["environmentRevision"].(float64) != 9 || out["baseImageId"] != baseID || out["baseRevision"].(float64) != 1 {
		t.Fatalf("reuse body = %s", rec.Body)
	}
	names := out["variableNames"].([]any)
	if len(names) != 1 || names[0] != "A" {
		t.Fatalf("reuse variableNames = %#v", names)
	}
	// Snapshot reuse skips source extraction but still materializes the derived
	// image from the frozen snapshot (legacy v144 flow).
	if builds := hasCallOp(fake.Calls(), dockerops.OpBuild); len(builds) != 1 {
		t.Fatalf("snapshot reuse build calls = %+v", builds)
	}
}

func TestPublicationDeployBaseSnapshotPath(t *testing.T) {
	env, fh, fake := newPublicationEnv(t)
	baseDir := filepath.Join(env.api.stackRoot, "cloudif-demo")
	if err := os.MkdirAll(filepath.Join(baseDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	commit := strings.Repeat("a", 40)
	expectedImage := "cloudif/publication-p1-d1:phplatest-node22"
	fake.SeedContainer(dockerops.ContainerInspect{
		ID: strings.Repeat("c", 64), Name: "/cloudif-p1-d1-web",
		State:  dockerops.ContainerState{Status: "running", Running: true, Health: &dockerops.HealthState{Status: "healthy"}},
		Config: dockerops.ContainerConfig{Image: expectedImage},
	})
	// Fake counters: Build(1) = shared base image, Run(2) = workspace container,
	// Commit(3) = base snapshot image.
	baseID := "sha256:" + fmt.Sprintf("%064x", 3)
	fh.handler = func(name string, args []string, stdin string) hostcmd.Result {
		if name == "git" {
			switch {
			case hasArg(args, "fetch"):
				return hostcmd.Result{ExitCode: 0}
			case hasArg(args, "rev-parse"):
				return hostcmd.Result{ExitCode: 0, Stdout: commit + "\n"}
			case hasArg(args, "ls-tree"):
				return hostcmd.Result{ExitCode: 0, Stdout: "index.php\n"}
			case hasArg(args, "show"):
				return hostcmd.Result{ExitCode: 0, Stdout: "<?php echo 'ok';"}
			}
			return hostcmd.Result{ExitCode: 1}
		}
		if name == "docker" {
			switch {
			case len(args) >= 2 && args[0] == "run" && hasArg(args, "--rm"):
				return hostcmd.Result{ExitCode: 0, Stdout: "8.3.1\n"}
			case len(args) >= 3 && args[0] == "image" && args[1] == "inspect":
				ref := args[2]
				if ref == "cloudif/project-1:base-r1" {
					if hasArg(args, "--format") {
						return hostcmd.Result{ExitCode: 0, Stdout: baseID + "\n"}
					}
					return hostcmd.Result{ExitCode: 0, Stdout: `[{"Id":"` + baseID + `","Config":{"Entrypoint":["/usr/bin/supervisord"],"Cmd":["-n"]}}]`}
				}
			}
		}
		return hostcmd.Result{ExitCode: 1}
	}
	env.komodo.override = func(op string, params map[string]any) (int, string) {
		switch op {
		case "CreateStack":
			return http.StatusOK, `{"_id":{"$oid":"dddddddddddddddddddddddd"}}`
		case "DeployStack":
			return http.StatusOK, `{"ok":true}`
		case "ListTerminals":
			return http.StatusOK, `[]`
		case "CreateTerminal":
			return http.StatusOK, `{"ok":true}`
		}
		return http.StatusOK, defaultKomodoResponse(op)
	}
	body := `{"project":"demo","public_number":1,"deploy_number":1,"commit":"` + commit + `","actor":"ana"}`
	rec := env.do(http.MethodPost, "/komodo/publication/deploy", body, pubAuth())
	if rec.Code != http.StatusOK {
		t.Fatalf("deploy base snapshot = %d body=%s", rec.Code, rec.Body)
	}
	out := decodeBody(t, rec)
	if out["baseRevision"].(float64) != 1 || out["baseImageId"] != baseID ||
		out["runtime_base"].(map[string]any)["snapshot"] != true ||
		out["publicationImageId"] == "" || out["environmentRevision"].(float64) != 0 ||
		out["environmentDigest"] != "" {
		t.Fatalf("base snapshot body = %s", rec.Body)
	}
	baseState, err := env.store.GetProjectBaseState(context.Background(), "demo")
	if err != nil || baseState.CurrentRevision != 1 || baseState.CurrentImage != "cloudif/project-1:base-r1" ||
		baseState.CurrentImageID != baseID || baseState.PHPVersion != "8.3.1" {
		t.Fatalf("base state = %+v err=%v", baseState, err)
	}
	if _, err := env.store.GetProjectBaseRevision(context.Background(), "demo", 1); err != nil {
		t.Fatalf("base revision row missing: %v", err)
	}
	calls := fake.Calls()
	if len(hasCallOp(calls, dockerops.OpBuild)) != 2 || len(hasCallOp(calls, dockerops.OpCommit)) != 1 ||
		len(hasCallOp(calls, dockerops.OpRun)) != 1 {
		t.Fatalf("base snapshot docker calls = %+v", calls)
	}
	// The shared base build context files are materialized under baseStateDir.
	if _, err := os.Stat(filepath.Join(env.api.baseStateDir, "runtime-bases", "phplatest-node22", "Dockerfile")); err != nil {
		t.Fatalf("base Dockerfile missing: %v", err)
	}
}

func TestPublicationDeployValidationAndFailures(t *testing.T) {
	env, fh, _ := newPublicationEnv(t)
	baseDir := filepath.Join(env.api.stackRoot, "cloudif-demo")
	if err := os.MkdirAll(filepath.Join(baseDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	commit := strings.Repeat("a", 40)
	fh.handler = func(name string, args []string, stdin string) hostcmd.Result {
		if name == "git" {
			switch {
			case hasArg(args, "fetch"):
				return hostcmd.Result{ExitCode: 0}
			case hasArg(args, "rev-parse"):
				return hostcmd.Result{ExitCode: 0, Stdout: commit + "\n"}
			}
		}
		return hostcmd.Result{ExitCode: 1}
	}
	cases := []struct {
		body string
		code int
		err  string
	}{
		{`{"project":"demo"}`, http.StatusBadRequest, "invalid_numbers"},
		{`{"project":"demo","public_number":0,"deploy_number":1}`, http.StatusBadRequest, "invalid_payload"},
		{`{"project":"demo","public_number":1,"deploy_number":1,"base_revision":"x"}`, http.StatusBadRequest, "invalid_snapshot_revision"},
		{`{"project":"demo","public_number":1,"deploy_number":1,"environment_digest":"bad"}`, http.StatusBadRequest, "invalid_environment_digest"},
		{`{"project":"demo","public_number":1,"deploy_number":1,"environment_variables":{"bad-name":"x"}}`, http.StatusUnprocessableEntity, "invalid_environment_variable_name"},
		{`{"project":"demo","public_number":1,"deploy_number":1,"environment_variables":{"A":{"nested":true}}}`, http.StatusUnprocessableEntity, "invalid_environment_variable_value"},
	}
	for _, tc := range cases {
		rec := env.do(http.MethodPost, "/komodo/publication/deploy", tc.body, pubAuth())
		if rec.Code != tc.code || decodeBody(t, rec)["error"] != tc.err {
			t.Fatalf("deploy %s = %d body=%s", tc.body, rec.Code, rec.Body)
		}
	}
	// Valid shape but no valid git commit resolves -> 422.
	fh.handler = func(name string, args []string, stdin string) hostcmd.Result {
		if name == "git" {
			switch {
			case hasArg(args, "fetch"):
				return hostcmd.Result{ExitCode: 0}
			case hasArg(args, "rev-parse"):
				return hostcmd.Result{ExitCode: 0, Stdout: "not-a-commit\n"}
			}
		}
		return hostcmd.Result{ExitCode: 1}
	}
	rec := env.do(http.MethodPost, "/komodo/publication/deploy",
		`{"project":"demo","public_number":1,"deploy_number":1}`, pubAuth())
	if rec.Code != http.StatusUnprocessableEntity || decodeBody(t, rec)["error"] != "valid_git_commit_not_found" {
		t.Fatalf("invalid commit = %d body=%s", rec.Code, rec.Body)
	}
	// Agent token must not open the publication route.
	rec = env.do(http.MethodPost, "/komodo/publication/deploy",
		`{"project":"demo","public_number":1,"deploy_number":1}`, agentAuth())
	if rec.Code != http.StatusForbidden {
		t.Fatalf("agent token deploy = %d body=%s", rec.Code, rec.Body)
	}
}

// --- publication/release -------------------------------------------------------

func seedReleaseEnv(t *testing.T, env *testEnv, fake *dockerops.Fake) (targetName, previousName, artifactID, containerID string) {
	t.Helper()
	cand, dep := 2, 1
	if err := env.store.UpsertPublicationRuntime(context.Background(), state.PublicationRuntime{
		Project: "demo", PublicNumber: 1, DeployNumber: dep, StackID: "st1",
		StackName: "cloudif-p1-d1", Container: "cloudif-p1-d1-web", Status: "ready", IsActive: 0,
	}); err != nil {
		t.Fatal(err)
	}
	env.store.SeedIntegration(state.Integration{Project: "demo", Tenant: "t1", StackID: "st1"})
	oldCand, oldDep := 1, 4
	if err := env.store.UpsertStageProductionRelease(context.Background(), state.StageProductionRelease{
		Project: "demo", PublicNumber: 1, PublicationNumber: 1, CandidateNumber: &oldCand,
		DeployNumber: &oldDep, Image: "old-image", ImageID: "sha256:" + strings.Repeat("9", 64),
		Container: "cloudif-p1-p1-publication-web", Status: "ready", IsActive: 1,
	}); err != nil {
		t.Fatal(err)
	}
	_ = cand
	artifactID = "sha256:" + strings.Repeat("f", 64)
	containerID = strings.Repeat("1", 64)
	targetName = "cloudif-p1-d1-web"
	previousName = "cloudif-p1-p1-publication-web"
	fake.SeedContainer(dockerops.ContainerInspect{
		ID: containerID, Name: "/" + targetName, Image: artifactID,
		State:  dockerops.ContainerState{Status: "running", Running: true, Health: &dockerops.HealthState{Status: "healthy"}},
		Config: dockerops.ContainerConfig{Image: "cloudif/publication-p1-d1:phplatest-node22"},
		NetworkSettings: dockerops.ContainerNetworkSettings{Networks: map[string]dockerops.ContainerNetwork{
			"cloudif-publications": {Aliases: []string{targetName}},
		}},
	})
	fake.SeedContainer(dockerops.ContainerInspect{
		ID: strings.Repeat("2", 64), Name: "/" + previousName,
		Image:  "sha256:" + strings.Repeat("3", 64),
		State:  dockerops.ContainerState{Status: "running", Running: true, Health: &dockerops.HealthState{Status: "healthy"}},
		Config: dockerops.ContainerConfig{Image: "cloudif/app:old"},
		NetworkSettings: dockerops.ContainerNetworkSettings{Networks: map[string]dockerops.ContainerNetwork{
			"cloudif-publications": {Aliases: []string{previousName, "cloudif-p1-active-web"}},
		}},
	})
	runtimeDir := filepath.Join(env.api.stackRoot, "cloudif-p1-d1", "runtime-config")
	if err := os.MkdirAll(runtimeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runtimeDir, "runtime.env"), []byte("OLD=\"1\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return targetName, previousName, artifactID, containerID
}

func releaseHostHandler(target, previous string) func(string, []string, string) hostcmd.Result {
	return func(name string, args []string, stdin string) hostcmd.Result {
		if name == "docker" && len(args) > 0 && args[0] == "ps" {
			return hostcmd.Result{ExitCode: 0, Stdout: target + "\n" + previous + "\nother\n"}
		}
		return hostcmd.Result{ExitCode: 1}
	}
}

func TestPublicationReleaseHappyPath(t *testing.T) {
	env, fh, fake := newPublicationEnv(t)
	target, previous, artifactID, containerID := seedReleaseEnv(t, env, fake)
	fh.handler = releaseHostHandler(target, previous)
	digest := strings.Repeat("e", 64)
	body := `{"project":"demo","public_number":1,"deploy_number":1,"candidate_number":2,"publication_number":3,` +
		`"environment_variables":{"APP_KEY":"novo-segredo"},"environment_revision":4,` +
		`"environment_digest":"` + digest + `","artifact_image_id":"` + artifactID + `","actor":"ana"}`
	rec := env.do(http.MethodPost, "/komodo/publication/release", body, pubAuth())
	if rec.Code != http.StatusOK {
		t.Fatalf("release = %d body=%s", rec.Code, rec.Body)
	}
	if strings.Contains(rec.Body.String(), "novo-segredo") {
		t.Fatalf("release response leaked a secret value: %s", rec.Body)
	}
	out := decodeBody(t, rec)
	if out["ok"] != true || out["project"] != "demo" || out["publication_number"].(float64) != 3 ||
		out["candidate_number"].(float64) != 2 || out["deploy_number"].(float64) != 1 ||
		out["stageCode"] != "P3" || out["container"] != target || out["stack_id"] != "st1" ||
		out["stack_name"] != "cloudif-p1-d1" || out["image"] != "cloudif/publication-p1-d1:phplatest-node22" ||
		out["artifactImageId"] != artifactID || out["containerId"] != containerID ||
		out["healthy"] != true || out["previous"] != previous ||
		out["activeAlias"] != "cloudif-p1-active-web" ||
		out["environmentRevision"].(float64) != 4 || out["environmentDigest"] != digest ||
		out["promotedInPlace"] != true || out["sameContainerAsHomologation"] != true ||
		out["secretValuesIncluded"] != false {
		t.Fatalf("release body = %s", rec.Body)
	}
	// Runtime env replaced atomically in the stack config + staged p<P> file.
	stackEnv, err := os.ReadFile(filepath.Join(env.api.stackRoot, "cloudif-p1-d1", "runtime-config", "runtime.env"))
	if err != nil || string(stackEnv) != "APP_KEY=\"novo-segredo\"\n" {
		t.Fatalf("stack runtime.env = %q err=%v", stackEnv, err)
	}
	stageEnv, err := os.ReadFile(filepath.Join(env.api.stageRuntimeRoot, "p1", "p3", "runtime.env"))
	if err != nil || string(stageEnv) != string(stackEnv) {
		t.Fatalf("stage runtime.env = %q err=%v", stageEnv, err)
	}
	// Alias moved to target; previous stopped and lost the active alias.
	gotTarget, _ := fake.Container(target)
	gotPrev, _ := fake.Container(previous)
	if aliases := gotTarget.NetworkSettings.Networks["cloudif-publications"].Aliases; !containsString(aliases, "cloudif-p1-active-web") {
		t.Fatalf("target aliases = %v", aliases)
	}
	if gotPrev.State.Running {
		t.Fatalf("previous still running: %+v", gotPrev.State)
	}
	if aliases := gotPrev.NetworkSettings.Networks["cloudif-publications"].Aliases; containsString(aliases, "cloudif-p1-active-web") {
		t.Fatalf("previous kept active alias: %v", aliases)
	}
	// Atomic store switch: old release inactive, new active with env metadata,
	// runtime active, integration counters updated.
	oldRel, _ := env.store.GetStageProductionRelease(context.Background(), "demo", 1)
	newRel, err := env.store.GetStageProductionRelease(context.Background(), "demo", 3)
	if err != nil || oldRel.IsActive != 0 || newRel.IsActive != 1 || newRel.Status != "ready" ||
		newRel.EnvironmentRevision != 4 || newRel.EnvironmentDigest != digest ||
		newRel.CreatedBy != "ana" || newRel.Image != "cloudif/publication-p1-d1:phplatest-node22" ||
		newRel.ImageID != artifactID || newRel.Container != target {
		t.Fatalf("releases old=%+v new=%+v err=%v", oldRel, newRel, err)
	}
	rt, _ := env.store.GetPublicationRuntime(context.Background(), "demo", 1, 1)
	if rt.IsActive != 1 {
		t.Fatalf("runtime is_active = %d", rt.IsActive)
	}
	integ, _ := env.store.GetIntegration(context.Background(), "demo")
	if integ.PublicNumber != 1 || integ.ActiveDeploy != 1 {
		t.Fatalf("integration = %+v", integ)
	}
	calls := fake.Calls()
	if len(hasCallOp(calls, dockerops.OpRestart)) != 1 ||
		len(hasCallOp(calls, dockerops.OpStop)) != 1 ||
		len(hasCallOp(calls, dockerops.OpNetworkDisconnect)) == 0 ||
		len(hasCallOp(calls, dockerops.OpNetworkConnect)) == 0 {
		t.Fatalf("docker calls = %+v", calls)
	}
}

func TestPublicationReleaseArtifactAndHealthValidation(t *testing.T) {
	env, fh, fake := newPublicationEnv(t)
	target, previous, artifactID, _ := seedReleaseEnv(t, env, fake)
	fh.handler = releaseHostHandler(target, previous)

	// Artifact id mismatch is a 409 before any restart/env write.
	wrong := "sha256:" + strings.Repeat("8", 64)
	rec := env.do(http.MethodPost, "/komodo/publication/release",
		`{"project":"demo","public_number":1,"deploy_number":1,"candidate_number":2,"publication_number":3,"artifact_image_id":"`+wrong+`"}`, pubAuth())
	if rec.Code != http.StatusConflict || decodeBody(t, rec)["error"] != "homologated_artifact_changed" {
		t.Fatalf("artifact mismatch = %d body=%s", rec.Code, rec.Body)
	}
	if calls := fake.Calls(); len(hasCallOp(calls, dockerops.OpRestart)) != 0 ||
		len(hasCallOp(calls, dockerops.OpStop)) != 0 || len(hasCallOp(calls, dockerops.OpNetworkConnect)) != 0 {
		t.Fatalf("artifact mismatch performed mutating docker calls: %+v", calls)
	}
	raw, _ := os.ReadFile(filepath.Join(env.api.stackRoot, "cloudif-p1-d1", "runtime-config", "runtime.env"))
	if string(raw) != "OLD=\"1\"\n" {
		t.Fatalf("env changed before validation: %q", raw)
	}

	// Unhealthy candidate -> 422.
	insp, _ := fake.Container(target)
	insp.State.Health = &dockerops.HealthState{Status: "unhealthy"}
	fake.SeedContainer(insp)
	rec = env.do(http.MethodPost, "/komodo/publication/release",
		`{"project":"demo","public_number":1,"deploy_number":1,"candidate_number":2,"publication_number":3,"artifact_image_id":"`+artifactID+`"}`, pubAuth())
	if rec.Code != http.StatusUnprocessableEntity || decodeBody(t, rec)["error"] != "homologation_candidate_not_healthy" {
		t.Fatalf("unhealthy = %d body=%s", rec.Code, rec.Body)
	}

	// Missing runtime -> 404; invalid payload -> 400; agent token -> 403.
	rec = env.do(http.MethodPost, "/komodo/publication/release",
		`{"project":"demo","public_number":1,"deploy_number":9,"candidate_number":2,"publication_number":3}`, pubAuth())
	if rec.Code != http.StatusNotFound || decodeBody(t, rec)["error"] != "homologation_runtime_not_found" {
		t.Fatalf("missing runtime = %d body=%s", rec.Code, rec.Body)
	}
	rec = env.do(http.MethodPost, "/komodo/publication/release",
		`{"project":"demo","public_number":1,"deploy_number":1,"candidate_number":2}`, pubAuth())
	if rec.Code != http.StatusBadRequest || decodeBody(t, rec)["error"] != "invalid_release_request" {
		t.Fatalf("invalid release = %d body=%s", rec.Code, rec.Body)
	}
	rec = env.do(http.MethodPost, "/komodo/publication/release",
		`{"project":"demo","public_number":1,"deploy_number":1,"candidate_number":2,"publication_number":3}`, agentAuth())
	if rec.Code != http.StatusForbidden {
		t.Fatalf("agent token release = %d body=%s", rec.Code, rec.Body)
	}
}

type failingActivationStore struct {
	*state.Memory
	err error
}

func (f *failingActivationStore) ApplyProductionReleaseActivation(context.Context, state.StageProductionRelease, string) error {
	return f.err
}

func TestPublicationReleaseStoreFailureRecovery(t *testing.T) {
	env, fh, fake := newPublicationEnv(t)
	target, previous, artifactID, _ := seedReleaseEnv(t, env, fake)
	fh.handler = releaseHostHandler(target, previous)
	env.api.store = &failingActivationStore{Memory: env.store, err: errors.New("db commit failed")}
	rec := env.do(http.MethodPost, "/komodo/publication/release",
		`{"project":"demo","public_number":1,"deploy_number":1,"candidate_number":2,"publication_number":3,"artifact_image_id":"`+artifactID+`"}`, pubAuth())
	if rec.Code != http.StatusServiceUnavailable || decodeBody(t, rec)["error"] != "production_db_commit_failed_rolled_back" {
		t.Fatalf("db failure recovery = %d body=%s", rec.Code, rec.Body)
	}
	// The previous runtime is running again with the active alias; target lost it.
	gotPrev, _ := fake.Container(previous)
	gotTarget, _ := fake.Container(target)
	if !gotPrev.State.Running {
		t.Fatalf("previous not restarted: %+v", gotPrev.State)
	}
	if aliases := gotPrev.NetworkSettings.Networks["cloudif-publications"].Aliases; !containsString(aliases, "cloudif-p1-active-web") {
		t.Fatalf("previous aliases after recovery = %v", aliases)
	}
	if aliases := gotTarget.NetworkSettings.Networks["cloudif-publications"].Aliases; containsString(aliases, "cloudif-p1-active-web") {
		t.Fatalf("target kept active alias after recovery = %v", aliases)
	}
	// No release row was committed.
	if _, err := env.store.GetStageProductionRelease(context.Background(), "demo", 3); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("release row committed despite failure: %v", err)
	}
}

func TestPublicationReleaseInitialAliasRetractionAndEnvFailure(t *testing.T) {
	env, fh, fake := newPublicationEnv(t)
	target := "cloudif-p1-d1-web"
	artifactID := "sha256:" + strings.Repeat("f", 64)
	if err := env.store.UpsertPublicationRuntime(context.Background(), state.PublicationRuntime{
		Project: "demo", PublicNumber: 1, DeployNumber: 1, StackID: "st1",
		StackName: "cloudif-p1-d1", Container: target, Status: "ready", IsActive: 0,
	}); err != nil {
		t.Fatal(err)
	}
	fake.SeedContainer(dockerops.ContainerInspect{
		ID: strings.Repeat("1", 64), Name: "/" + target, Image: artifactID,
		State:  dockerops.ContainerState{Status: "running", Running: true, Health: &dockerops.HealthState{Status: "healthy"}},
		Config: dockerops.ContainerConfig{Image: "cloudif/publication-p1-d1:phplatest-node22"},
		NetworkSettings: dockerops.ContainerNetworkSettings{Networks: map[string]dockerops.ContainerNetwork{
			"cloudif-publications": {Aliases: []string{target}},
		}},
	})
	fh.handler = func(name string, args []string, stdin string) hostcmd.Result {
		if name == "docker" && len(args) > 0 && args[0] == "ps" {
			return hostcmd.Result{ExitCode: 0, Stdout: target + "\n"}
		}
		return hostcmd.Result{ExitCode: 1}
	}
	body := `{"project":"demo","public_number":1,"deploy_number":1,"candidate_number":2,"publication_number":3,"artifact_image_id":"` + artifactID + `"}`

	// Missing runtime-config dir -> 422 before restart.
	rec := env.do(http.MethodPost, "/komodo/publication/release", body, pubAuth())
	if rec.Code != http.StatusUnprocessableEntity || decodeBody(t, rec)["error"] != "production_environment_apply_failed" ||
		decodeBody(t, rec)["detail"] != "runtime_environment_path_missing" {
		t.Fatalf("missing runtime dir = %d body=%s", rec.Code, rec.Body)
	}
	if len(hasCallOp(fake.Calls(), dockerops.OpRestart)) != 0 {
		t.Fatalf("restart attempted before env apply: %+v", fake.Calls())
	}

	// With the dir present but Store commit failing on the first release, the
	// initial active alias is retracted.
	runtimeDir := filepath.Join(env.api.stackRoot, "cloudif-p1-d1", "runtime-config")
	if err := os.MkdirAll(runtimeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	env.api.store = &failingActivationStore{Memory: env.store, err: errors.New("db down")}
	rec = env.do(http.MethodPost, "/komodo/publication/release", body, pubAuth())
	if rec.Code != http.StatusServiceUnavailable || decodeBody(t, rec)["error"] != "production_db_commit_failed_rolled_back" {
		t.Fatalf("initial alias recovery = %d body=%s", rec.Code, rec.Body)
	}
	got, _ := fake.Container(target)
	if aliases := got.NetworkSettings.Networks["cloudif-publications"].Aliases; containsString(aliases, "cloudif-p1-active-web") {
		t.Fatalf("active alias not retracted: %v", aliases)
	}
}

// --- environment helpers -------------------------------------------------------

func TestPublicationEnvironmentValidationAndWriters(t *testing.T) {
	values, code := validatePublicationEnvironment(map[string]any{
		"app_key": "v", "EMPTY": nil, "NUM": json.Number("12"),
	})
	if code != "" || values["APP_KEY"] != "v" || values["EMPTY"] != "" || values["NUM"] != "12" {
		t.Fatalf("validate = %#v code=%q", values, code)
	}
	bad := []struct {
		raw  any
		code string
	}{
		{[]any{"x"}, "invalid_environment_variables"},
		{map[string]any{"bad-name": "x"}, "invalid_environment_variable_name"},
		{map[string]any{"A": map[string]any{"x": 1}}, "invalid_environment_variable_value"},
		{map[string]any{"A": "line\nbreak"}, "invalid_environment_variable_value"},
		{map[string]any{"A": strings.Repeat("x", 16385)}, "invalid_environment_variable_value"},
	}
	for _, tc := range bad {
		if _, got := validatePublicationEnvironment(tc.raw); got != tc.code {
			t.Errorf("validatePublicationEnvironment(%#v) = %q, want %q", tc.raw, got, tc.code)
		}
	}
	root := t.TempDir()
	path, err := writeStageEnvironment(root, 3, "p", 2, map[string]string{"B": "two", "A": "one"})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil || string(raw) != "A=\"one\"\nB=\"two\"\n" {
		t.Fatalf("stage env = %q err=%v", raw, err)
	}
	if _, err := writeStageEnvironment(root, 3, "p", 2, map[string]string{"bad-name": "x"}); err == nil || err.Error() != "invalid_environment_name" {
		t.Fatalf("invalid stage name err = %v", err)
	}

	stackRoot := t.TempDir()
	stackName := "cloudif-p3-d2"
	runtimeDir := filepath.Join(stackRoot, stackName, "runtime-config")
	if err := os.MkdirAll(runtimeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runtimeDir, "runtime.env"), []byte("OLD=\"1\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runtimeEnvReplace(stackRoot, "bad-name", path); err == nil || err.Error() != "invalid_homologation_stack_name" {
		t.Fatalf("bad stack name err = %v", err)
	}
	if _, err := runtimeEnvReplace(stackRoot, stackName, filepath.Join(root, "missing.env")); err == nil || err.Error() != "runtime_environment_path_missing" {
		t.Fatalf("missing env err = %v", err)
	}
	target, err := runtimeEnvReplace(stackRoot, stackName, path)
	if err != nil {
		t.Fatalf("runtime env replace: %v", err)
	}
	replaced, err := os.ReadFile(target)
	if err != nil || string(replaced) != "A=\"one\"\nB=\"two\"\n" {
		t.Fatalf("replaced env = %q err=%v", replaced, err)
	}
	// No temporary files are left behind.
	entries, _ := os.ReadDir(runtimeDir)
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".tmp") {
			t.Fatalf("leftover temp file %s", e.Name())
		}
	}
}
