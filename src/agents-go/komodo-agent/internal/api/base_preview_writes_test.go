package api

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"cloudiff.local/agents/komodo-agent/internal/dockerops"
	"cloudiff.local/agents/komodo-agent/internal/hostcmd"
	"cloudiff.local/agents/komodo-agent/internal/state"
)

const (
	testPreviewStackID = "cccccccccccccccccccccccc"
	testBaseImageTag   = "cloudif/runtime-apache-php8.3-node22:v2"
	testBaseImageID    = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	testReleaseImage   = "cloudif/project-3:p9"
	testReleaseImageID = "sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"
)

type writeTestEnv struct {
	*testEnv
	host *fakeHost
	ops  *dockerops.Fake
}

func newWriteTestEnv(t *testing.T) *writeTestEnv {
	t.Helper()
	env, fh := newHostEnv(t)
	env.api.stackRoot = t.TempDir()
	env.api.baseStateDir = t.TempDir()
	env.api.stageRuntimeRoot = t.TempDir()
	env.api.previewDataRoot = t.TempDir()
	env.api.projectStateDir = t.TempDir()
	policy, err := env.api.dockerPolicy()
	if err != nil {
		t.Fatalf("dockerPolicy: %v", err)
	}
	ops := dockerops.NewFake(policy)
	env.api.dockerOps = ops
	return &writeTestEnv{testEnv: env, host: fh, ops: ops}
}

func writeProjectRuntime(t *testing.T, dir, project, template, php string) {
	t.Helper()
	body := `{"runtime":{"runtime_template":"` + template + `","php_version":"` + php + `"}}`
	if err := os.WriteFile(filepath.Join(dir, project+".json"), []byte(body), 0o644); err != nil {
		t.Fatalf("write PROJECT_STATE: %v", err)
	}
}

func seedImage(fake *dockerops.Fake, tag, id string, entrypoint, cmd []string) {
	fake.SeedImage(dockerops.ImageInspect{
		ID:       id,
		RepoTags: []string{tag},
		Config:   dockerops.ImageConfig{Entrypoint: entrypoint, Cmd: cmd},
	})
}

func dockerInspectHandler(t *testing.T) func(string, []string, string) hostcmd.Result {
	t.Helper()
	return func(name string, args []string, stdin string) hostcmd.Result {
		if name == "docker" && len(args) > 0 {
			switch args[0] {
			case "inspect":
				format := ""
				for i, arg := range args {
					if arg == "--format" && i+1 < len(args) {
						format = args[i+1]
					}
				}
				switch {
				case strings.Contains(format, "State.Health"):
					return hostcmd.Result{ExitCode: 0, Stdout: "running|healthy\n"}
				case strings.Contains(format, "Config.Image"):
					return hostcmd.Result{ExitCode: 0, Stdout: "running|" + testBaseImageTag + "\n"}
				case strings.Contains(format, "State.Status"):
					return hostcmd.Result{ExitCode: 0, Stdout: "running\n"}
				}
				return hostcmd.Result{ExitCode: 0, Stdout: `[{"State":{"Running":true,"Status":"running"}}]`}
			case "run":
				if hasArg(args, "--entrypoint") {
					return hostcmd.Result{ExitCode: 0, Stdout: "8.4.1\n"}
				}
				return hostcmd.Result{ExitCode: 0, Stdout: ""}
			}
		}
		return hostcmd.Result{ExitCode: 1}
	}
}

func gitFixtureResponder(args []string) hostcmd.Result {
	ok := func(out string) hostcmd.Result { return hostcmd.Result{ExitCode: 0, Stdout: out} }
	switch {
	case hasArg(args, "--abbrev-ref"):
		return ok("main\n")
	case hasArg(args, "fetch"), hasArg(args, "merge"):
		return ok("")
	case hasArg(args, "status"):
		return ok("")
	case hasArg(args, "rev-list"):
		return ok("0\t0\n")
	case hasArg(args, "rev-parse"):
		return ok(strings.Repeat("a", 40) + "\n")
	}
	return hostcmd.Result{ExitCode: 1}
}

// --- base ensure -------------------------------------------------------------

func TestProjectBaseEnsureCreatesWorkspaceAndState(t *testing.T) {
	env := newWriteTestEnv(t)
	writeProjectRuntime(t, env.api.projectStateDir, "demo", "node22", "8.3")
	seedImage(env.ops, testBaseImageTag, testBaseImageID,
		nil, []string{"/usr/bin/supervisord", "-n", "-c", "/etc/supervisor/supervisord.conf"})
	env.host.handler = dockerInspectHandler(t)

	rec := env.do(http.MethodPost, "/komodo/project/base/ensure",
		`{"project":"demo","public_number":7,"actor":"ana"}`, pubAuth())
	if rec.Code != http.StatusOK {
		t.Fatalf("base ensure = %d body=%s", rec.Code, rec.Body)
	}
	body := decodeBody(t, rec)
	if body["ok"] != true || body["project"] != "demo" || body["public_number"].(float64) != 7 ||
		body["workspace_container"] != "cloudif-p7-base-editor" || body["workspace_present"] != true ||
		body["base_revision"].(float64) != 0 || body["created"] != true ||
		body["shared_base"] != testBaseImageTag || body["php_requested"] != "8.3" ||
		body["php_resolved_version"] != "8.3" || body["server_id"] != "srv-1" ||
		body["terminal"] != "sh-cloudif-p7-base-editor" || body["terminal_created"] != true ||
		body["secretValuesIncluded"] != false || body["environmentValuesIncluded"] != false {
		t.Fatalf("base ensure body = %s", rec.Body)
	}
	// Workspace container was created through DockerOps with the legacy labels.
	ctr, ok := env.ops.Container("cloudif-p7-base-editor")
	if !ok {
		t.Fatal("workspace container was not created")
	}
	if ctr.Config.Labels["cloudif.project"] != "demo" || ctr.Config.Labels["cloudif.role"] != "base-editor" ||
		ctr.Config.Labels["cloudif.public-number"] != "7" || ctr.Config.Image != testBaseImageTag {
		t.Fatalf("workspace container = %#v", ctr)
	}
	runCalls := 0
	for _, call := range env.ops.Calls() {
		if call.Op == dockerops.OpRun {
			runCalls++
			if !hasArg(call.Argv, "--restart") || !hasArg(call.Argv, "unless-stopped") {
				t.Fatalf("run argv = %#v", call.Argv)
			}
		}
	}
	if runCalls != 1 {
		t.Fatalf("run calls = %d, want 1", runCalls)
	}
	row, err := env.store.GetProjectBaseState(t.Context(), "demo")
	if err != nil {
		t.Fatalf("base state: %v", err)
	}
	if row.PublicNumber != 7 || row.WorkspaceContainer != "cloudif-p7-base-editor" ||
		row.RuntimeTemplate != "node22" || row.PHPVersion != "8.3" || row.UpdatedBy != "ana" ||
		row.CurrentRevision != 0 || row.CurrentImage != "" {
		t.Fatalf("base row = %#v", row)
	}
	create := env.komodo.paramsFor("CreateTerminal")
	if len(create) != 1 || create[0]["name"] != "sh-cloudif-p7-base-editor" || create[0]["command"] != "sh" {
		t.Fatalf("CreateTerminal params = %#v", create)
	}
	if env.komodo.called("UpdateStack") {
		t.Fatal("base ensure must not touch preview stacks")
	}

	// Second ensure reuses the container (Start, not Run) and keeps the row.
	rec = env.do(http.MethodPost, "/komodo/project/base/ensure",
		`{"project":"demo","public_number":7}`, pubAuth())
	if rec.Code != http.StatusOK {
		t.Fatalf("base ensure second = %d body=%s", rec.Code, rec.Body)
	}
	body = decodeBody(t, rec)
	if body["created"] != false || body["workspace_present"] != true {
		t.Fatalf("second ensure body = %s", rec.Body)
	}
	starts := 0
	for _, call := range env.ops.Calls() {
		if call.Op == dockerops.OpStart {
			starts++
		}
	}
	if starts != 1 {
		t.Fatalf("start calls = %d, want 1", starts)
	}
}

func TestProjectBaseEnsureBuildsBaseImageAndResolvesPHP(t *testing.T) {
	env := newWriteTestEnv(t)
	// No PROJECT_STATE runtime -> legacy default php=latest, node=22.
	env.host.handler = dockerInspectHandler(t)
	rec := env.do(http.MethodPost, "/komodo/project/base/ensure",
		`{"project":"demo","public_number":4}`, pubAuth())
	if rec.Code != http.StatusOK {
		t.Fatalf("base ensure build = %d body=%s", rec.Code, rec.Body)
	}
	body := decodeBody(t, rec)
	wantTag := "cloudif/runtime-apache-phplatest-node22:v2"
	if body["ok"] != true || body["shared_base"] != wantTag {
		t.Fatalf("shared_base = %v, want %s (body=%s)", body["shared_base"], wantTag, rec.Body)
	}
	if body["php_requested"] != "latest" || body["php_resolved_version"] != "8.4.1" {
		t.Fatalf("php fields = %s", rec.Body)
	}
	built := false
	for _, call := range env.ops.Calls() {
		if call.Op == dockerops.OpBuild {
			built = true
			if !hasArg(call.Argv, "--pull=true") || !hasArg(call.Argv, wantTag) {
				t.Fatalf("build argv = %#v", call.Argv)
			}
		}
	}
	if !built {
		t.Fatal("DockerOps.Build was not called")
	}
	root := filepath.Join(env.api.baseStateDir, "runtime-bases", "phplatest-node22")
	dockerfile, err := os.ReadFile(filepath.Join(root, "Dockerfile"))
	if err != nil {
		t.Fatalf("Dockerfile missing: %v", err)
	}
	if !strings.Contains(string(dockerfile), "FROM php:apache") || !strings.Contains(string(dockerfile), "ARG NODE_MAJOR=22") {
		t.Fatalf("Dockerfile = %s", dockerfile)
	}
	if _, err := os.Stat(filepath.Join(root, "node-runner.sh")); err != nil {
		t.Fatalf("node-runner.sh missing: %v", err)
	}
}

// --- base snapshot -----------------------------------------------------------

func TestProjectBaseSnapshotCommitsAndPersistsRevision(t *testing.T) {
	env := newWriteTestEnv(t)
	writeProjectRuntime(t, env.api.projectStateDir, "demo", "node22", "8.3")
	seedImage(env.ops, testBaseImageTag, testBaseImageID,
		[]string{"/usr/bin/supervisord"}, []string{"-n"})
	env.host.handler = dockerInspectHandler(t)

	rec := env.do(http.MethodPost, "/komodo/project/base/snapshot",
		`{"project":"demo","public_number":7,"actor":"bia"}`, pubAuth())
	if rec.Code != http.StatusOK {
		t.Fatalf("base snapshot = %d body=%s", rec.Code, rec.Body)
	}
	body := decodeBody(t, rec)
	if body["ok"] != true || body["base_revision"].(float64) != 1 ||
		body["base_image"] != "cloudif/project-7:base-r1" ||
		!strings.HasPrefix(body["base_image_id"].(string), "sha256:") ||
		body["workspace_container"] != "cloudif-p7-base-editor" ||
		body["secretValuesIncluded"] != false || body["environmentValuesIncluded"] != false {
		t.Fatalf("base snapshot body = %s", rec.Body)
	}
	committed := false
	for _, call := range env.ops.Calls() {
		if call.Op == dockerops.OpCommit {
			committed = true
			if !hasArg(call.Argv, "--pause=true") || !hasArg(call.Argv, "cloudif-p7-base-editor") ||
				!hasArg(call.Argv, "cloudif/project-7:base-r1") {
				t.Fatalf("commit argv = %#v", call.Argv)
			}
		}
	}
	if !committed {
		t.Fatal("DockerOps.Commit was not called")
	}
	row, err := env.store.GetProjectBaseState(t.Context(), "demo")
	if err != nil || row.CurrentRevision != 1 || row.CurrentImage != "cloudif/project-7:base-r1" ||
		row.CurrentImageID != body["base_image_id"] || row.UpdatedBy != "bia" {
		t.Fatalf("base state = %#v err=%v", row, err)
	}
	rev, err := env.store.GetProjectBaseRevision(t.Context(), "demo", 1)
	if err != nil || rev.Image != "cloudif/project-7:base-r1" || rev.PHPVersion != "8.3" ||
		rev.RuntimeTemplate != "node22" || rev.CreatedBy != "bia" || rev.ImageID != row.CurrentImageID {
		t.Fatalf("base revision = %#v err=%v", rev, err)
	}

	// Second snapshot increments the revision and stores a second revision row.
	rec = env.do(http.MethodPost, "/komodo/project/base/snapshot",
		`{"project":"demo","public_number":7}`, pubAuth())
	if rec.Code != http.StatusOK {
		t.Fatalf("base snapshot 2 = %d body=%s", rec.Code, rec.Body)
	}
	body = decodeBody(t, rec)
	if body["base_revision"].(float64) != 2 || body["base_image"] != "cloudif/project-7:base-r2" {
		t.Fatalf("base snapshot 2 body = %s", rec.Body)
	}
	revs, err := env.store.ListProjectBaseRevisions(t.Context(), "demo", 10)
	if err != nil || len(revs) != 2 || revs[0].Revision != 2 || revs[1].Revision != 1 {
		t.Fatalf("base revisions = %#v err=%v", revs, err)
	}
	row, _ = env.store.GetProjectBaseState(t.Context(), "demo")
	if row.PublicNumber != 7 || row.CurrentRevision != 2 || row.UpdatedBy != "publication" {
		t.Fatalf("base state after 2 = %#v", row)
	}
}

func TestProjectBaseSnapshotCommitFailure(t *testing.T) {
	env := newWriteTestEnv(t)
	writeProjectRuntime(t, env.api.projectStateDir, "demo", "node22", "8.3")
	seedImage(env.ops, testBaseImageTag, testBaseImageID, []string{"/bin/true"}, nil)
	env.host.handler = dockerInspectHandler(t)
	env.ops.SetError(dockerops.OpCommit, errors.New("commit failed"))

	rec := env.do(http.MethodPost, "/komodo/project/base/snapshot",
		`{"project":"demo","public_number":7}`, pubAuth())
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("snapshot failure = %d body=%s", rec.Code, rec.Body)
	}
	body := decodeBody(t, rec)
	if body["ok"] != false || body["error"] != "base_snapshot_failed" ||
		!strings.Contains(body["detail"].(string), "commit failed") {
		t.Fatalf("snapshot failure body = %s", rec.Body)
	}
	if _, err := env.store.GetProjectBaseRevision(t.Context(), "demo", 1); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("revision must not be written on commit failure: err=%v", err)
	}
}

func TestProjectBaseValidationAndAuth(t *testing.T) {
	env := newWriteTestEnv(t)
	env.host.handler = dockerInspectHandler(t)
	rec := env.do(http.MethodPost, "/komodo/project/base/ensure", `{"project":"demo"}`, pubAuth())
	if rec.Code != http.StatusUnprocessableEntity || decodeBody(t, rec)["error"] != "invalid_project_base_request" {
		t.Fatalf("missing public number = %d body=%s", rec.Code, rec.Body)
	}
	rec = env.do(http.MethodPost, "/komodo/project/base/ensure",
		`{"project":"demo","public_number":1,"extra":true}`, pubAuth())
	if rec.Code != http.StatusBadRequest || decodeBody(t, rec)["error"] != "invalid_request" {
		t.Fatalf("extra key = %d body=%s", rec.Code, rec.Body)
	}
	rec = env.do(http.MethodPost, "/komodo/project/base/ensure", `{"project":"demo","public_number":1}`, agentAuth())
	if rec.Code != http.StatusForbidden {
		t.Fatalf("agent token base ensure = %d body=%s", rec.Code, rec.Body)
	}
	rec = env.do(http.MethodPost, "/komodo/project/base/snapshot", `{"project":"demo","public_number":1}`, agentAuth())
	if rec.Code != http.StatusForbidden {
		t.Fatalf("agent token base snapshot = %d body=%s", rec.Code, rec.Body)
	}
}

// --- preview ensure/recreate -------------------------------------------------

func newPreviewTestEnv(t *testing.T) *writeTestEnv {
	t.Helper()
	env := newWriteTestEnv(t)
	writeProjectRuntime(t, env.api.projectStateDir, "demo", "node22", "8.3")
	seedImage(env.ops, testBaseImageTag, testBaseImageID,
		nil, []string{"/usr/bin/supervisord", "-n", "-c", "/etc/supervisor/supervisord.conf"})
	workspace := filepath.Join(env.api.stackRoot, "cloudif-demo")
	if err := os.MkdirAll(filepath.Join(workspace, ".git"), 0o755); err != nil {
		t.Fatalf("workspace .git: %v", err)
	}
	var stackExists atomic.Bool
	env.komodo.override = func(op string, params map[string]any) (int, string) {
		switch op {
		case "ListStacks":
			if stackExists.Load() {
				return http.StatusOK, `[{"_id":{"$oid":"` + testPreviewStackID + `"},"name":"cloudif-p3-preview"}]`
			}
			return http.StatusOK, `[]`
		case "CreateStack":
			stackExists.Store(true)
			return http.StatusOK, `{"_id":{"$oid":"` + testPreviewStackID + `"}}`
		case "ListServers":
			return http.StatusOK, `[{"_id":"srv-1","name":"Local","info":{"state":"ok"}}]`
		default:
			return http.StatusOK, `{"ok":true}`
		}
	}
	env.host.handler = func(name string, args []string, stdin string) hostcmd.Result {
		if name == "git" {
			return gitFixtureResponder(args)
		}
		if name == "docker" && len(args) > 0 {
			switch args[0] {
			case "run":
				// apache conf probe for the compose stack
				return hostcmd.Result{ExitCode: 0}
			case "inspect":
				return dockerInspectHandler(t)(name, args, stdin)
			}
		}
		return hostcmd.Result{ExitCode: 1}
	}
	return env
}

func TestProjectPreviewEnsureCreatesStackAndPersistsState(t *testing.T) {
	env := newPreviewTestEnv(t)
	// Persistent storage manifest under the project workspace.
	workspace := filepath.Join(env.api.stackRoot, "cloudif-demo")
	if err := os.MkdirAll(filepath.Join(workspace, ".cloudif"), 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := `{"preview":{"persistentStorage":[{"name":"uploads"},{"name":"cache-1"}]}}`
	if err := os.WriteFile(filepath.Join(workspace, ".cloudif", "runtime.json"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}

	rec := env.do(http.MethodPost, "/komodo/project/preview/ensure",
		`{"project":"demo","public_number":3,"actor":"ana","environment_revision":2,"environment_digest":"d2","environment_variables":{"APP_ENV":"prod","DEBUG":"false","QUOTE":"a\"b"}}`,
		pubAuth())
	if rec.Code != http.StatusOK {
		t.Fatalf("preview ensure = %d body=%s", rec.Code, rec.Body)
	}
	body := decodeBody(t, rec)
	if body["ok"] != true || body["project"] != "demo" || body["public_number"].(float64) != 3 ||
		body["generation"].(float64) != 1 || body["stage"] != "preview" || body["stageCode"] != "W1" ||
		body["container"] != "cloudif-p3-preview-web" || body["stack_id"] != testPreviewStackID ||
		body["stack_name"] != "cloudif-p3-preview" || body["sourceImage"] != testBaseImageTag ||
		body["sourceImageId"] != testBaseImageID || body["healthy"] != true ||
		body["continuous"] != true || body["environmentRevision"].(float64) != 2 ||
		body["environmentDigest"] != "d2" || body["secretValuesIncluded"] != false {
		t.Fatalf("preview ensure body = %s", rec.Body)
	}
	if !strings.HasSuffix(body["workspace"].(string), "cloudif-demo") {
		t.Fatalf("workspace = %v", body["workspace"])
	}
	git := body["git"].(map[string]any)
	if git["ok"] != true || git["status"] != "synced" || git["branch"] != "main" || git["remoteAvailable"] != true {
		t.Fatalf("git = %#v", git)
	}

	// Compose file: deterministic content with bridge labels, mounts and health.
	composePath := filepath.Join(env.api.stackRoot, "cloudif-p3-preview", "docker-compose.yml")
	composeRaw, err := os.ReadFile(composePath)
	if err != nil {
		t.Fatalf("compose missing: %v", err)
	}
	compose := string(composeRaw)
	for _, want := range []string{
		`image: "` + testBaseImageTag + `"`,
		"container_name: cloudif-p3-preview-web",
		"restart: unless-stopped",
		`entrypoint: ["node","/opt/cloudif/preview-launcher.js"]`,
		`command: ["/usr/bin/supervisord","-n","-c","/etc/supervisor/supervisord.conf"]`,
		`cloudif.project: "demo"`,
		`cloudif.stage: "preview"`,
		`org.cloudiff.project: "demo"`,
		`org.cloudiff.public-number: "3"`,
		`org.cloudiff.stage: "preview"`,
		`org.cloudiff.source-preview-bridge: "true"`,
		`target: "/var/www/html"`,
		`target: "/run/cloudif/runtime.env"`,
		`target: "/opt/cloudif/preview-launcher.js"`,
		`target: "/var/lib/cloudif-data/uploads"`,
		`target: "/var/lib/cloudif-data/cache-1"`,
		`target: "/etc/apache2/conf-enabled/cloudif-preview-security.conf"`,
		`test: ["CMD-SHELL","curl -fsS http://127.0.0.1/.cloudif-health >/dev/null"]`,
		"          - cloudif-p3-w1-preview-web",
		"  cloudif-publications:\n    external: true",
	} {
		if !strings.Contains(compose, want) {
			t.Fatalf("compose missing %q:\n%s", want, compose)
		}
	}
	if strings.Contains(compose, `read_only: false`+"\n"+`        bind:`) == false {
		t.Fatalf("compose bind format unexpected:\n%s", compose)
	}

	// runtime.env sorted, JSON-encoded values.
	envPath := filepath.Join(env.api.stageRuntimeRoot, "p3", "w1", "runtime.env")
	envRaw, err := os.ReadFile(envPath)
	if err != nil {
		t.Fatalf("runtime.env missing: %v", err)
	}
	wantEnv := "APP_ENV=\"prod\"\nDEBUG=\"false\"\nQUOTE=\"a\\\"b\"\n"
	if string(envRaw) != wantEnv {
		t.Fatalf("runtime.env = %q, want %q", string(envRaw), wantEnv)
	}
	if _, err := os.Stat(filepath.Join(env.api.stageRuntimeRoot, "p3", "w1", "preview-launcher.js")); err != nil {
		t.Fatalf("launcher missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(env.api.previewDataRoot, "p3", "w1", "uploads")); err != nil {
		t.Fatalf("persistent uploads missing: %v", err)
	}

	// Komodo stack create/deploy payloads.
	creates := env.komodo.paramsFor("CreateStack")
	if len(creates) != 1 || creates[0]["name"] != "cloudif-p3-preview" {
		t.Fatalf("CreateStack params = %#v", creates)
	}
	cfg := creates[0]["config"].(map[string]any)
	if cfg["server_id"] != "srv-1" || cfg["files_on_host"] != true || cfg["run_build"] != false ||
		cfg["auto_pull"] != false || cfg["project_name"] != "cloudif_p3_preview" ||
		cfg["webhook_enabled"] != false || cfg["reclone"] != false || cfg["send_alerts"] != false ||
		cfg["run_directory"] != filepath.Join(env.api.stackRoot, "cloudif-p3-preview") {
		t.Fatalf("stack config = %#v", cfg)
	}
	if files := cfg["file_paths"].([]any); len(files) != 1 || files[0] != "docker-compose.yml" {
		t.Fatalf("stack file_paths = %#v", cfg["file_paths"])
	}
	deploys := env.komodo.paramsFor("DeployStack")
	if len(deploys) != 1 || deploys[0]["stack"] != testPreviewStackID {
		t.Fatalf("DeployStack params = %#v", deploys)
	}

	// Persisted state row.
	row, err := env.store.GetProjectPreviewState(t.Context(), "demo")
	if err != nil {
		t.Fatalf("preview state: %v", err)
	}
	if row.PublicNumber != 3 || row.Generation != 1 || row.Container != "cloudif-p3-preview-web" ||
		row.SourceImage != testBaseImageTag || row.SourceImageID != testBaseImageID ||
		row.StackID != testPreviewStackID || row.StackName != "cloudif-p3-preview" ||
		row.Status != "online" || row.GitSyncStatus != "synced" || row.GitHead != strings.Repeat("a", 40) ||
		row.EnvironmentRevision != 2 || row.EnvironmentDigest != "d2" || row.UpdatedBy != "ana" {
		t.Fatalf("preview row = %#v", row)
	}
	if !strings.Contains(row.StartupJSON, `"entrypoint":[]`) ||
		!strings.Contains(row.StartupJSON, `"cmd":["/usr/bin/supervisord","-n","-c","/etc/supervisor/supervisord.conf"]`) ||
		strings.Index(row.StartupJSON, "entrypoint") > strings.Index(row.StartupJSON, "cmd") {
		t.Fatalf("startup_json = %s", row.StartupJSON)
	}

	// Second ensure with the same head takes the incremental branch: updates env,
	// restarts only because the environment revision changed, no new stack.
	rec = env.do(http.MethodPost, "/komodo/project/preview/ensure",
		`{"project":"demo","public_number":3,"actor":"bia","environment_revision":3,"environment_digest":"d3","environment_variables":{"APP_ENV":"stage"}}`,
		pubAuth())
	if rec.Code != http.StatusOK {
		t.Fatalf("preview ensure incremental = %d body=%s", rec.Code, rec.Body)
	}
	body = decodeBody(t, rec)
	if body["ok"] != true || body["container"] != "cloudif-p3-preview-web" ||
		body["branch"] != "main" || body["stack_id"] != testPreviewStackID ||
		body["stack_name"] != "cloudif-p3-preview" || body["healthy"] != true ||
		body["continuous"] != true || body["environmentRevision"].(float64) != 3 ||
		body["secretValuesIncluded"] != false {
		t.Fatalf("incremental body = %s", rec.Body)
	}
	if _, hasSource := body["sourceImage"]; hasSource {
		t.Fatalf("incremental response must not include create-only fields: %s", rec.Body)
	}
	restarts := 0
	for _, call := range env.ops.Calls() {
		if call.Op == dockerops.OpRestart {
			restarts++
			if !hasArg(call.Argv, "cloudif-p3-preview-web") {
				t.Fatalf("restart argv = %#v", call.Argv)
			}
		}
	}
	if restarts != 1 {
		t.Fatalf("restart calls = %d, want 1", restarts)
	}
	row, _ = env.store.GetProjectPreviewState(t.Context(), "demo")
	if row.EnvironmentRevision != 3 || row.EnvironmentDigest != "d3" || row.UpdatedBy != "bia" || row.Status != "online" {
		t.Fatalf("preview row after incremental = %#v", row)
	}
	envRaw, _ = os.ReadFile(envPath)
	if string(envRaw) != "APP_ENV=\"stage\"\n" {
		t.Fatalf("runtime.env after incremental = %q", string(envRaw))
	}

	// Third ensure without environment change does not restart.
	rec = env.do(http.MethodPost, "/komodo/project/preview/ensure",
		`{"project":"demo","public_number":3,"environment_revision":3,"environment_digest":"d3","environment_variables":{"APP_ENV":"stage"}}`,
		pubAuth())
	if rec.Code != http.StatusOK {
		t.Fatalf("preview ensure no-op = %d body=%s", rec.Code, rec.Body)
	}
	restarts = 0
	for _, call := range env.ops.Calls() {
		if call.Op == dockerops.OpRestart {
			restarts++
		}
	}
	if restarts != 1 {
		t.Fatalf("restart calls after no-op = %d, want 1", restarts)
	}
}

func TestProjectPreviewRecreateSourcesAndOldContainerCleanup(t *testing.T) {
	env := newPreviewTestEnv(t)
	seedImage(env.ops, testReleaseImage, testReleaseImageID,
		nil, []string{"/usr/bin/supervisord", "-n", "-c", "/etc/supervisor/supervisord.conf"})
	// Seed an old-generation preview row so recreate must remove the old container.
	env.store.SeedPreviewState(state.ProjectPreviewState{
		Project: "demo", PublicNumber: 3, Generation: 2,
		Container: "cloudif-p3-w2-preview-web", SourceImage: testBaseImageTag,
		StackID: testPreviewStackID, StackName: "cloudif-p3-preview",
		WorkspacePath: filepath.Join(env.api.stackRoot, "cloudif-demo"),
		GitBranch:     "feature/x",
	})
	if err := env.store.UpsertStageProductionRelease(t.Context(), state.StageProductionRelease{
		Project: "demo", PublicNumber: 3, PublicationNumber: 9,
		Image: testReleaseImage, ImageID: testReleaseImageID,
		Container: "cloudif-p3-p9-publication-web", Status: "ready", IsActive: 1,
	}); err != nil {
		t.Fatalf("seed release: %v", err)
	}

	rec := env.do(http.MethodPost, "/komodo/project/preview/recreate",
		`{"project":"demo","public_number":3,"source":"production","actor":"ana","environment_revision":1,"environment_digest":"d1","environment_variables":{}}`,
		pubAuth())
	if rec.Code != http.StatusOK {
		t.Fatalf("preview recreate production = %d body=%s", rec.Code, rec.Body)
	}
	body := decodeBody(t, rec)
	if body["ok"] != true || body["sourceImage"] != testReleaseImage ||
		body["sourceImageId"] != testReleaseImageID || body["stack_name"] != "cloudif-p3-preview" ||
		body["container"] != "cloudif-p3-preview-web" || body["healthy"] != true {
		t.Fatalf("recreate body = %s", rec.Body)
	}
	removed := false
	for _, call := range env.ops.Calls() {
		if call.Op == dockerops.OpRemove {
			removed = true
			if !hasArg(call.Argv, "--force") || !hasArg(call.Argv, "cloudif-p3-w2-preview-web") {
				t.Fatalf("remove argv = %#v", call.Argv)
			}
		}
	}
	if !removed {
		t.Fatal("old preview container was not removed")
	}
	// First recreate registers the compose stack (no stack item existed yet).
	creates := env.komodo.paramsFor("CreateStack")
	if len(creates) != 1 || creates[0]["name"] != "cloudif-p3-preview" {
		t.Fatalf("CreateStack params = %#v", creates)
	}
	row, err := env.store.GetProjectPreviewState(t.Context(), "demo")
	if err != nil {
		t.Fatalf("preview state: %v", err)
	}
	if row.Generation != 1 || row.Container != "cloudif-p3-preview-web" ||
		row.SourceImage != testReleaseImage || row.StackName != "cloudif-p3-preview" ||
		row.GitBranch != "feature/x" {
		t.Fatalf("preview row = %#v", row)
	}
	composeRaw, err := os.ReadFile(filepath.Join(env.api.stackRoot, "cloudif-p3-preview", "docker-compose.yml"))
	if err != nil {
		t.Fatalf("compose missing: %v", err)
	}
	if !strings.Contains(string(composeRaw), `image: "`+testReleaseImage+`"`) {
		t.Fatalf("compose image = %s", composeRaw)
	}

	// source=template ignores production releases and the old source image,
	// falling back to the base runtime image; the existing stack is updated.
	rec = env.do(http.MethodPost, "/komodo/project/preview/recreate",
		`{"project":"demo","public_number":3,"source":"template"}`, pubAuth())
	if rec.Code != http.StatusOK {
		t.Fatalf("preview recreate template = %d body=%s", rec.Code, rec.Body)
	}
	body = decodeBody(t, rec)
	if body["sourceImage"] != testBaseImageTag || body["sourceImageId"] != testBaseImageID {
		t.Fatalf("template recreate body = %s", rec.Body)
	}
	updates := env.komodo.paramsFor("UpdateStack")
	if len(updates) != 1 || updates[0]["id"] != testPreviewStackID {
		t.Fatalf("UpdateStack params = %#v", updates)
	}
}

func TestProjectPreviewValidationErrors(t *testing.T) {
	env := newPreviewTestEnv(t)
	cases := []struct {
		path string
		body string
		code int
		err  string
	}{
		{"/komodo/project/preview/ensure", `{"project":"demo"}`, 400, "invalid_preview_request"},
		{"/komodo/project/preview/ensure", `{"project":"demo","public_number":"x"}`, 400, "invalid_preview_request"},
		{"/komodo/project/preview/ensure", `{"project":"demo","public_number":3,"environment_revision":"x"}`, 400, "invalid_preview_request"},
		{"/komodo/project/preview/ensure", `{"project":"demo","public_number":3,"environment_variables":{"bad-name":"x"}}`, 400, "invalid_environment_name"},
		{"/komodo/project/preview/recreate", `{"project":"demo","public_number":3,"source":"current"}`, 400, "invalid_preview_source"},
		{"/komodo/project/preview/recreate", `{"project":"demo","public_number":3}`, 400, "invalid_preview_source"},
		{"/komodo/project/preview/status", `{"project":"demo","public_number":3}`, 200, ""},
	}
	for _, tc := range cases {
		rec := env.do(http.MethodPost, tc.path, tc.body, pubAuth())
		if rec.Code != tc.code {
			t.Fatalf("%s %s = %d body=%s", tc.path, tc.body, rec.Code, rec.Body)
		}
		if tc.err != "" && decodeBody(t, rec)["error"] != tc.err {
			t.Fatalf("%s %s body = %s", tc.path, tc.body, rec.Body)
		}
	}
	// Publication token is required; the agent token is rejected.
	rec := env.do(http.MethodPost, "/komodo/project/preview/ensure",
		`{"project":"demo","public_number":3}`, agentAuth())
	if rec.Code != http.StatusForbidden {
		t.Fatalf("agent token preview ensure = %d body=%s", rec.Code, rec.Body)
	}
	// Invalid payloads must not have touched Docker or Komodo.
	for _, call := range env.ops.Calls() {
		t.Fatalf("unexpected docker call on validation failure: %#v", call)
	}
	if env.komodo.called("CreateStack") || env.komodo.called("UpdateStack") || env.komodo.called("DeployStack") {
		t.Fatal("unexpected Komodo stack write on validation failure")
	}
}

func TestProjectPreviewInvalidRuntimeAndPersistentManifest(t *testing.T) {
	env := newPreviewTestEnv(t)
	// Release image without startup argv -> preview_runtime_invalid.
	noStartupID := "sha256:eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
	seedImage(env.ops, "cloudif/no-startup:1", noStartupID, nil, nil)
	if err := env.store.UpsertStageProductionRelease(t.Context(), state.StageProductionRelease{
		Project: "demo", PublicNumber: 3, PublicationNumber: 9,
		Image: "cloudif/no-startup:1", ImageID: noStartupID,
		Container: "cloudif-p3-p9-publication-web", Status: "ready", IsActive: 1,
	}); err != nil {
		t.Fatalf("seed release: %v", err)
	}
	rec := env.do(http.MethodPost, "/komodo/project/preview/recreate",
		`{"project":"demo","public_number":3,"source":"production"}`, pubAuth())
	if rec.Code != http.StatusUnprocessableEntity || decodeBody(t, rec)["error"] != "preview_runtime_invalid" {
		t.Fatalf("invalid runtime = %d body=%s", rec.Code, rec.Body)
	}
	if env.komodo.called("CreateStack") || env.komodo.called("UpdateStack") || env.komodo.called("DeployStack") {
		t.Fatal("invalid runtime must not create a stack")
	}

	// Invalid persistent storage manifest -> typed 422 before any stack write.
	workspace := filepath.Join(env.api.stackRoot, "cloudif-demo", ".cloudif")
	if err := os.MkdirAll(workspace, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workspace, "runtime.json"), []byte(`{"preview":{"persistentStorage":[{"name":"../evil"}]}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	rec = env.do(http.MethodPost, "/komodo/project/preview/recreate",
		`{"project":"demo","public_number":3,"source":"template"}`, pubAuth())
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("invalid manifest = %d body=%s", rec.Code, rec.Body)
	}
	body := decodeBody(t, rec)
	if body["error"] != "preview_persistent_storage_invalid" || body["persistentStorage"] == nil {
		t.Fatalf("invalid manifest body = %s", rec.Body)
	}
	if env.komodo.called("UpdateStack") {
		t.Fatal("invalid manifest must not update a stack")
	}

	if err := os.WriteFile(filepath.Join(workspace, "runtime.json"), []byte(`{not-json`), 0o644); err != nil {
		t.Fatal(err)
	}
	rec = env.do(http.MethodPost, "/komodo/project/preview/recreate",
		`{"project":"demo","public_number":3,"source":"template"}`, pubAuth())
	if rec.Code != http.StatusUnprocessableEntity || decodeBody(t, rec)["error"] != "preview_runtime_manifest_invalid" {
		t.Fatalf("invalid manifest json = %d body=%s", rec.Code, rec.Body)
	}
}

func TestProjectPreviewWorkspaceUnavailable(t *testing.T) {
	env := newWriteTestEnv(t)
	writeProjectRuntime(t, env.api.projectStateDir, "demo", "node22", "8.3")
	env.api.checkoutTimeout = 20 * time.Millisecond
	env.api.checkoutPoll = 2 * time.Millisecond
	workspace := filepath.Join(env.api.stackRoot, "cloudif-demo")
	if err := os.MkdirAll(workspace, 0o755); err != nil {
		t.Fatal(err)
	}
	env.host.handler = func(name string, args []string, stdin string) hostcmd.Result {
		return hostcmd.Result{ExitCode: 1}
	}
	env.komodo.override = func(op string, params map[string]any) (int, string) {
		switch op {
		case "ListRepos":
			return http.StatusOK, `[{"_id":{"$oid":"aaaaaaaaaaaaaaaaaaaaaaaa"},"name":"cloudif-demo"}]`
		case "ListStacks":
			return http.StatusOK, `[{"_id":{"$oid":"bbbbbbbbbbbbbbbbbbbbbbbb"},"name":"cloudif-demo"}]`
		case "GetRepo", "GetStack":
			return http.StatusOK, `{}`
		default:
			return http.StatusOK, `{"ok":true}`
		}
	}
	rec := env.do(http.MethodPost, "/komodo/project/preview/ensure",
		`{"project":"demo","public_number":3}`, pubAuth())
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("workspace unavailable = %d body=%s", rec.Code, rec.Body)
	}
	body := decodeBody(t, rec)
	if body["ok"] != false || body["error"] != "preview_workspace_unavailable" ||
		body["message"] != "Não foi possível montar o repositório local do projeto." {
		t.Fatalf("workspace unavailable body = %s", rec.Body)
	}
	if !env.komodo.called("CloneRepo") || !env.komodo.called("PullStack") {
		t.Fatal("checkout reconcile did not call CloneRepo/PullStack")
	}
}

func TestProjectPreviewStateBackendUnavailable(t *testing.T) {
	env := newPreviewTestEnv(t)
	jsonl, err := state.OpenJSONL(filepath.Join(t.TempDir(), "audit.jsonl"), 0)
	if err != nil {
		t.Fatalf("OpenJSONL: %v", err)
	}
	t.Cleanup(func() { _ = jsonl.Close() })
	env.api.store = jsonl

	rec := env.do(http.MethodPost, "/komodo/project/preview/ensure",
		`{"project":"demo","public_number":3}`, pubAuth())
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("jsonl preview ensure = %d body=%s", rec.Code, rec.Body)
	}
	body := decodeBody(t, rec)
	if body["error"] != "state_unavailable" {
		t.Fatalf("jsonl preview ensure body = %s", rec.Body)
	}
	rec = env.do(http.MethodPost, "/komodo/project/base/ensure",
		`{"project":"demo","public_number":3}`, pubAuth())
	if rec.Code != http.StatusServiceUnavailable || decodeBody(t, rec)["error"] != "state_unavailable" {
		t.Fatalf("jsonl base ensure = %d body=%s", rec.Code, rec.Body)
	}
}
