package api

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"cloudiff.local/agents/komodo-agent/internal/dockerops"
	"cloudiff.local/agents/komodo-agent/internal/hostcmd"
	"cloudiff.local/agents/komodo-agent/internal/state"
)

func okJSON(body string) hostcmd.Result {
	return hostcmd.Result{ExitCode: 0, Stdout: body}
}

// --- preview/terminal -------------------------------------------------------

func TestPreviewTerminalPersistedStackBranch(t *testing.T) {
	env, fh := newHostEnv(t)
	env.store.SeedPreviewState(state.ProjectPreviewState{
		Project: "demo", PublicNumber: 3, Generation: 1, Container: "cloudif-p3-w1-preview-web",
		StackID: testStackID, StackName: "cloudif-p3-preview",
	})
	fh.handler = func(name string, args []string, stdin string) hostcmd.Result {
		if name == "docker" && len(args) > 0 && args[0] == "inspect" && hasArg(args, "--format") {
			return okJSON("running|healthy\n")
		}
		return hostcmd.Result{ExitCode: 1}
	}
	created := false
	env.komodo.override = func(op string, params map[string]any) (int, string) {
		switch op {
		case "ListTerminals":
			if created {
				return http.StatusOK, `[{"name":"cloudif-preview","command":"exec sh"}]`
			}
			return http.StatusOK, `[]`
		case "CreateTerminal":
			created = true
			return http.StatusOK, `{"ok":true}`
		}
		return http.StatusOK, defaultKomodoResponse(op)
	}
	rec := env.do(http.MethodPost, "/komodo/project/preview/terminal", `{"project":"demo","public_number":3}`, pubAuth())
	if rec.Code != http.StatusOK {
		t.Fatalf("preview terminal = %d body=%s", rec.Code, rec.Body)
	}
	body := decodeBody(t, rec)
	if body["ok"] != true || body["terminal"] != "cloudif-preview" || body["target_mode"] != "stack" ||
		body["stack_id"] != testStackID || body["stack_name"] != "cloudif-p3-preview" ||
		body["generation"].(float64) != 1 || body["stageCode"] != "W1" ||
		body["terminalReady"] != true || body["secretValuesIncluded"] != false ||
		body["container"] != "cloudif-p3-w1-preview-web" {
		t.Fatalf("preview terminal body = %s", rec.Body)
	}
	creates := env.komodo.paramsFor("CreateTerminal")
	if len(creates) != 1 {
		t.Fatalf("CreateTerminal calls = %d", len(creates))
	}
	target := creates[0]["target"].(map[string]any)
	params := target["params"].(map[string]any)
	if target["type"] != "Stack" || params["stack"] != testStackID || params["service"] != "web" ||
		creates[0]["name"] != "cloudif-preview" || creates[0]["command"] != "sh" || creates[0]["mode"] != "exec" {
		t.Fatalf("CreateTerminal params = %#v", creates[0])
	}

	// Missing preview row -> preview_stack_not_ready (409).
	env2, _ := newHostEnv(t)
	rec = env2.do(http.MethodPost, "/komodo/project/preview/terminal", `{"project":"demo","public_number":3}`, pubAuth())
	if rec.Code != http.StatusConflict || decodeBody(t, rec)["error"] != "preview_stack_not_ready" {
		t.Fatalf("preview not ready = %d body=%s", rec.Code, rec.Body)
	}

	// Agent token is rejected by the publication auth class.
	rec = env.do(http.MethodPost, "/komodo/project/preview/terminal", `{"project":"demo","public_number":3}`, agentAuth())
	if rec.Code != http.StatusForbidden {
		t.Fatalf("agent token preview terminal = %d body=%s", rec.Code, rec.Body)
	}
}

func TestPreviewTerminalLinkedComposeAndSourceLinkBranches(t *testing.T) {
	env, fh := newHostEnv(t)
	env.store.SeedIntegration(state.Integration{Project: "demo", StackID: testStackID, ServerID: "srv-1"})
	env.komodo.override = func(op string, params map[string]any) (int, string) {
		switch op {
		case "ListTerminals":
			return http.StatusOK, `[]`
		case "CreateTerminal":
			return http.StatusOK, `{"ok":true}`
		case "GetStack":
			return http.StatusOK, `{"_id":"` + testStackID + `","name":"cloudif-demo"}`
		case "ListStackServices":
			return http.StatusOK, `[{"service":"db","container":{"name":"cloudif-demo-db-1","state":"running"}},
				{"service":"web","container":{"name":"cloudif-demo-web-1","state":"running"}}]`
		}
		return http.StatusOK, defaultKomodoResponse(op)
	}
	body := `{"project":"demo","public_number":2,"linked_compose":{"stack_id":"` + testStackID + `","stack_name":"cloudif-demo","stage_code":"W3"}}`
	rec := env.do(http.MethodPost, "/komodo/project/preview/terminal", body, pubAuth())
	if rec.Code != http.StatusOK {
		t.Fatalf("linked compose terminal = %d body=%s", rec.Code, rec.Body)
	}
	res := decodeBody(t, rec)
	if res["ok"] != true || res["linkedCompose"] != true || res["service"] != "web" ||
		res["container"] != "cloudif-demo-web-1" || res["terminal"] != "cloudif-preview-web" ||
		res["generation"].(float64) != 3 || res["stageCode"] != "W3" || res["terminalReady"] != true {
		t.Fatalf("linked compose body = %s", rec.Body)
	}

	// Wrong stack id -> identity invalid.
	bad := `{"project":"demo","public_number":2,"linked_compose":{"stack_id":"other","stack_name":"cloudif-demo"}}`
	rec = env.do(http.MethodPost, "/komodo/project/preview/terminal", bad, pubAuth())
	if rec.Code != http.StatusConflict || decodeBody(t, rec)["error"] != "linked_compose_preview_identity_invalid" {
		t.Fatalf("linked compose invalid = %d body=%s", rec.Code, rec.Body)
	}

	// source_link branch: container inspect labels must match project/stage/commit.
	commit := strings.Repeat("a", 40)
	fh.handler = func(name string, args []string, stdin string) hostcmd.Result {
		if name == "docker" && len(args) > 0 && args[0] == "inspect" {
			return okJSON(`[{"State":{"Running":true},"Config":{"Labels":{"org.cloudiff.project":"demo","org.cloudiff.stage":"preview","org.cloudiff.source-commit":"` + commit + `"}}}]`)
		}
		return hostcmd.Result{ExitCode: 1}
	}
	link := `{"project":"demo","public_number":2,"source_link":{"app_container":"cloudif-demo-preview-app","source_commit":"` + commit + `","stage_code":"W2"}}`
	rec = env.do(http.MethodPost, "/komodo/project/preview/terminal", link, pubAuth())
	if rec.Code != http.StatusOK {
		t.Fatalf("source link terminal = %d body=%s", rec.Code, rec.Body)
	}
	res = decodeBody(t, rec)
	if res["ok"] != true || res["sourceLinked"] != true || res["target_mode"] != "container" ||
		res["server_id"] != "srv-1" || res["terminal"] != "sh-cloudif-demo-preview-app" ||
		res["generation"].(float64) != 2 || res["terminalReady"] != true {
		t.Fatalf("source link body = %s", rec.Body)
	}
	// Commit mismatch -> 409.
	linkBad := `{"project":"demo","public_number":2,"source_link":{"app_container":"cloudif-demo-preview-app","source_commit":"` + strings.Repeat("b", 40) + `"}}`
	rec = env.do(http.MethodPost, "/komodo/project/preview/terminal", linkBad, pubAuth())
	if rec.Code != http.StatusConflict || decodeBody(t, rec)["error"] != "source_linked_preview_commit_mismatch" {
		t.Fatalf("source link mismatch = %d body=%s", rec.Code, rec.Body)
	}
}

func TestPreviewTerminalCompositeBranch(t *testing.T) {
	env, fh := newHostEnv(t)
	env.store.SeedIntegration(state.Integration{Project: "demo", StackID: testStackID, ServerID: "srv-1"})
	env.komodo.override = func(op string, params map[string]any) (int, string) {
		if op == "ListTerminals" {
			return http.StatusOK, `[]`
		}
		if op == "CreateTerminal" {
			return http.StatusOK, `{"ok":true}`
		}
		return http.StatusOK, defaultKomodoResponse(op)
	}
	fh.handler = func(name string, args []string, stdin string) hostcmd.Result {
		if name == "docker" && len(args) > 0 && args[0] == "inspect" {
			return okJSON(`[{"State":{"Running":true},"Config":{"Labels":{"org.cloudiff.project":"demo","org.cloudiff.stage":"preview"}}}]`)
		}
		return hostcmd.Result{ExitCode: 1}
	}
	payload := `{"project":"demo","public_number":2,"composite_app":{"stage_code":"W4","container":"cloudif-p2-w4-preview-app"}}`
	rec := env.do(http.MethodPost, "/komodo/project/preview/terminal", payload, pubAuth())
	if rec.Code != http.StatusOK {
		t.Fatalf("composite terminal = %d body=%s", rec.Code, rec.Body)
	}
	body := decodeBody(t, rec)
	if body["ok"] != true || body["compositePreview"] != true || body["service"] != "app" ||
		body["target_mode"] != "container" || body["generation"].(float64) != 4 ||
		body["terminal"] != "sh-cloudif-p2-w4-preview-app" || body["terminalReady"] != true {
		t.Fatalf("composite body = %s", rec.Body)
	}
	bad := `{"project":"demo","public_number":2,"composite_app":{"stage_code":"W4","container":"cloudif-p2-w3-preview-app"}}`
	rec = env.do(http.MethodPost, "/komodo/project/preview/terminal", bad, pubAuth())
	if rec.Code != http.StatusConflict || decodeBody(t, rec)["error"] != "composite_preview_identity_invalid" {
		t.Fatalf("composite invalid = %d body=%s", rec.Code, rec.Body)
	}
}

// --- preview/snapshot -------------------------------------------------------

func snapshotHostHandler(workspace string, failFetch bool) func(string, []string, string) hostcmd.Result {
	head := strings.Repeat("a", 40)
	tree := strings.Repeat("b", 40)
	commit := strings.Repeat("c", 40)
	return func(name string, args []string, stdin string) hostcmd.Result {
		switch name {
		case "docker":
			if len(args) == 0 {
				return hostcmd.Result{ExitCode: 1}
			}
			switch args[0] {
			case "inspect":
				if hasArg(args, "--format") {
					return okJSON("running|healthy\n")
				}
			case "diff":
				return okJSON("C /app/x.js\nC /tmp/y\n")
			}
		case "git":
			switch {
			case hasArg(args, "fetch"):
				if failFetch {
					return hostcmd.Result{ExitCode: 1, Stderr: "offline"}
				}
				return okJSON("")
			case hasArg(args, "--abbrev-ref"):
				return okJSON("main\n")
			case hasArg(args, "rev-parse"):
				return okJSON(head + "\n")
			case hasArg(args, "status"):
				return okJSON("")
			case hasArg(args, "rev-list"):
				return okJSON("0\t0\n")
			case hasArg(args, "diff"):
				return okJSON("3\t1\tapp.js\n-\t-\timage.png\n")
			}
		case "env":
			switch {
			case hasArg(args, "read-tree") || hasArg(args, "add"):
				return okJSON("")
			case hasArg(args, "write-tree"):
				return okJSON(tree + "\n")
			case hasArg(args, "commit-tree"):
				if !strings.Contains(stdin, "CloudIFF homologation H") {
					return hostcmd.Result{ExitCode: 1}
				}
				return okJSON(commit + "\n")
			}
		}
		return hostcmd.Result{ExitCode: 1}
	}
}

func TestPreviewSnapshotSuccess(t *testing.T) {
	env, fh := newHostEnv(t)
	workspace := t.TempDir()
	if err := os.MkdirAll(filepath.Join(workspace, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	env.store.SeedPreviewState(state.ProjectPreviewState{
		Project: "demo", PublicNumber: 3, Generation: 2, Container: "cloudif-p3-w2-preview-web",
		WorkspacePath: workspace, StackID: testStackID,
		StartupJSON: `{"entrypoint":["node"],"cmd":["app.js"]}`,
	})
	ops := dockerops.NewFake(dockerops.DefaultPolicy())
	ops.SeedContainer(dockerops.ContainerInspect{
		Name:  "/cloudif-p3-w2-preview-web",
		State: dockerops.ContainerState{Status: "running", Running: true, Health: &dockerops.HealthState{Status: "healthy"}},
		Config: dockerops.ContainerConfig{
			Labels: map[string]string{"org.cloudiff.project": "demo"},
		},
	})
	env.api.dockerOps = ops
	fh.handler = snapshotHostHandler(workspace, false)

	rec := env.do(http.MethodPost, "/komodo/project/preview/snapshot",
		`{"project":"demo","public_number":3,"candidate_number":4}`, pubAuth())
	if rec.Code != http.StatusOK {
		t.Fatalf("preview snapshot = %d body=%s", rec.Code, rec.Body)
	}
	body := decodeBody(t, rec)
	commit := strings.Repeat("c", 40)
	head := strings.Repeat("a", 40)
	if body["ok"] != true || body["stageCode"] != "H4" || body["previewGeneration"].(float64) != 2 ||
		body["commit"] != commit || body["parentCommit"] != head ||
		body["baseImage"] != "cloudif/project-3:preview-w2-h4-runtime" ||
		body["baseRevision"].(float64) != 2 || body["secretValuesIncluded"] != false {
		t.Fatalf("snapshot body = %s", rec.Body)
	}
	if id, _ := body["baseImageId"].(string); !strings.HasPrefix(id, "sha256:") || len(id) != 71 {
		t.Fatalf("baseImageId = %v", body["baseImageId"])
	}
	diff := body["diff"].(map[string]any)
	if diff["fileCount"].(float64) != 2 || diff["added"].(float64) != 3 || diff["removed"].(float64) != 1 {
		t.Fatalf("diff = %#v", diff)
	}
	files := diff["files"].([]any)
	if len(files) != 2 || files[0].(map[string]any)["path"] != "app.js" ||
		files[1].(map[string]any)["path"] != "image.png" || files[1].(map[string]any)["added"].(float64) != 0 {
		t.Fatalf("diff files = %#v", files)
	}
	runtimeDiff := body["runtimeDiff"].(map[string]any)
	changes := runtimeDiff["changes"].([]any)
	if runtimeDiff["changeCount"].(float64) != 1 || len(changes) != 1 ||
		changes[0].(map[string]any)["kind"] != "C" || changes[0].(map[string]any)["path"] != "/app/x.js" {
		t.Fatalf("runtimeDiff = %#v", runtimeDiff)
	}
	git := body["git"].(map[string]any)
	if git["status"] != "synced" || git["remoteAvailable"] != true || git["branch"] != "main" {
		t.Fatalf("git = %#v", git)
	}
	commitCalls := 0
	for _, call := range ops.Calls() {
		if call.Op == dockerops.OpCommit {
			commitCalls++
			joined := strings.Join(call.Argv, " ")
			if !strings.Contains(joined, "--pause=true") ||
				!strings.Contains(joined, `--change ENTRYPOINT ["node"]`) ||
				!strings.Contains(joined, `--change CMD ["app.js"]`) {
				t.Fatalf("commit argv = %v", call.Argv)
			}
		}
	}
	if commitCalls != 1 {
		t.Fatalf("commit calls = %d", commitCalls)
	}
}

func TestPreviewSnapshotValidationAndFailures(t *testing.T) {
	env, fh := newHostEnv(t)
	rec := env.do(http.MethodPost, "/komodo/project/preview/snapshot", `{"project":"demo"}`, pubAuth())
	if rec.Code != http.StatusBadRequest || decodeBody(t, rec)["error"] != "invalid_candidate_request" {
		t.Fatalf("snapshot invalid = %d body=%s", rec.Code, rec.Body)
	}
	rec = env.do(http.MethodPost, "/komodo/project/preview/snapshot",
		`{"project":"demo","public_number":3,"candidate_number":1}`, pubAuth())
	if rec.Code != http.StatusUnprocessableEntity || decodeBody(t, rec)["error"] != "preview_not_ready" {
		t.Fatalf("snapshot not ready = %d body=%s", rec.Code, rec.Body)
	}

	workspace := t.TempDir()
	if err := os.MkdirAll(filepath.Join(workspace, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	env.store.SeedPreviewState(state.ProjectPreviewState{
		Project: "demo", PublicNumber: 3, Generation: 1, Container: "cloudif-p3-w1-preview-web",
		WorkspacePath: workspace, StartupJSON: `{}`,
	})
	ops := dockerops.NewFake(dockerops.DefaultPolicy())
	ops.SeedContainer(dockerops.ContainerInspect{
		Name:  "/cloudif-p3-w1-preview-web",
		State: dockerops.ContainerState{Status: "running", Running: true, Health: &dockerops.HealthState{Status: "healthy"}},
	})
	env.api.dockerOps = ops
	fh.handler = snapshotHostHandler(workspace, true)
	rec = env.do(http.MethodPost, "/komodo/project/preview/snapshot",
		`{"project":"demo","public_number":3,"candidate_number":1}`, pubAuth())
	if rec.Code != http.StatusServiceUnavailable || decodeBody(t, rec)["error"] != "git_remote_unavailable" {
		t.Fatalf("snapshot git down = %d body=%s", rec.Code, rec.Body)
	}

	// Composite runtime (app container exists) requires a manifest.
	fh.handler = snapshotHostHandler(workspace, false)
	ops.SeedContainer(dockerops.ContainerInspect{Name: "/cloudif-p3-w1-preview-app", State: dockerops.ContainerState{Running: true}})
	rec = env.do(http.MethodPost, "/komodo/project/preview/snapshot",
		`{"project":"demo","public_number":3,"candidate_number":1}`, pubAuth())
	if rec.Code != http.StatusConflict {
		t.Fatalf("snapshot composite = %d body=%s", rec.Code, rec.Body)
	}
	body := decodeBody(t, rec)
	if body["error"] != "preview_composite_runtime_requires_manifest" || body["compositeAppDetected"] != true ||
		body["secretValuesIncluded"] != false {
		t.Fatalf("snapshot composite body = %s", rec.Body)
	}

	// Agent token rejected.
	rec = env.do(http.MethodPost, "/komodo/project/preview/snapshot",
		`{"project":"demo","public_number":3,"candidate_number":1}`, agentAuth())
	if rec.Code != http.StatusForbidden {
		t.Fatalf("agent token snapshot = %d body=%s", rec.Code, rec.Body)
	}
}

// --- stage/terminal ---------------------------------------------------------

func stageHostHandler() func(string, []string, string) hostcmd.Result {
	return func(name string, args []string, stdin string) hostcmd.Result {
		switch name {
		case "docker":
			if len(args) == 0 {
				return hostcmd.Result{ExitCode: 1}
			}
			switch args[0] {
			case "inspect":
				if hasArg(args, "--format") {
					return okJSON("running|healthy\n")
				}
				return okJSON(`[{"State":{"Running":true,"Status":"running"},"Config":{"Labels":{"org.cloudiff.deployment":"dep_` + strings.Repeat("a", 24) + `","org.cloudiff.project":"demo","org.cloudiff.service":"app"}}}]`)
			case "ps":
				return okJSON("")
			}
		}
		return hostcmd.Result{ExitCode: 1}
	}
}

func TestStageTerminalPersistedAndDeploymentBranches(t *testing.T) {
	env, fh := newHostEnv(t)
	fh.handler = stageHostHandler()
	created := 0
	env.komodo.override = func(op string, params map[string]any) (int, string) {
		switch op {
		case "ListTerminals":
			return http.StatusOK, `[]`
		case "CreateTerminal":
			created++
			return http.StatusOK, `{"ok":true}`
		}
		return http.StatusOK, defaultKomodoResponse(op)
	}
	if err := env.store.UpsertPublicationRuntime(t.Context(), state.PublicationRuntime{
		Project: "demo", PublicNumber: 1, DeployNumber: 2, StackID: testStackID, StackName: "cloudif-p1-d2",
		Container: "cloudif-p1-d2-web", Status: "ready",
	}); err != nil {
		t.Fatal(err)
	}
	rec := env.do(http.MethodPost, "/komodo/project/stage/terminal",
		`{"project":"demo","public_number":1,"deploy_number":2,"environment":"homologation","candidate_number":5}`, pubAuth())
	if rec.Code != http.StatusOK {
		t.Fatalf("stage homologation = %d body=%s", rec.Code, rec.Body)
	}
	body := decodeBody(t, rec)
	if body["ok"] != true || body["environment"] != "homologation" || body["stageCode"] != "H5" ||
		body["terminal"] != "cloudif-homologation" || body["target_mode"] != "stack" ||
		body["stack_id"] != testStackID || body["stack_name"] != "cloudif-p1-d2" ||
		body["container"] != "cloudif-p1-d2-web" || body["terminalReady"] != true ||
		body["secretValuesIncluded"] != false || body["secretReferencesIncluded"] != false {
		t.Fatalf("stage homologation body = %s", rec.Body)
	}

	// Production release resolves its runtime row by deploy_number.
	dep := 2
	if err := env.store.UpsertStageProductionRelease(t.Context(), state.StageProductionRelease{
		Project: "demo", PublicNumber: 1, PublicationNumber: 2, DeployNumber: &dep,
		Container: "cloudif-p1-p2-publication-web", Status: "ready", IsActive: 1,
	}); err != nil {
		t.Fatal(err)
	}
	rec = env.do(http.MethodPost, "/komodo/project/stage/terminal",
		`{"project":"demo","public_number":1,"deploy_number":2,"publication_number":2,"candidate_number":5,"environment":"production"}`, pubAuth())
	if rec.Code != http.StatusOK {
		t.Fatalf("stage production = %d body=%s", rec.Code, rec.Body)
	}
	body = decodeBody(t, rec)
	if body["stageCode"] != "P2" || body["terminal"] != "cloudif-production" || body["target_mode"] != "stack" {
		t.Fatalf("stage production body = %s", rec.Body)
	}

	// Deployment-id branch: container terminal by label identity.
	env.store.SeedIntegration(state.Integration{Project: "demo", StackID: testStackID, ServerID: "srv-1"})
	deploymentID := "dep_" + strings.Repeat("a", 24)
	rec = env.do(http.MethodPost, "/komodo/project/stage/terminal",
		`{"project":"demo","public_number":1,"environment":"production","deployment_id":"`+deploymentID+`","container_candidates":["cloudif-p1-d2-app"],"publication_number":2}`, pubAuth())
	if rec.Code != http.StatusOK {
		t.Fatalf("stage deployment = %d body=%s", rec.Code, rec.Body)
	}
	body = decodeBody(t, rec)
	if body["ok"] != true || body["container"] != "cloudif-p1-d2-app" || body["service"] != "app" ||
		body["deployment_id"] != deploymentID || body["server_id"] != "srv-1" ||
		body["terminal"] != "sh-cloudif-p1-d2-app" || body["target_mode"] != "container" ||
		body["sameRuntimeAcrossPromotion"] != true || body["stageCode"] != "P2" {
		t.Fatalf("stage deployment body = %s", rec.Body)
	}
	if created < 3 {
		t.Fatalf("CreateTerminal calls = %d", created)
	}

	// Validation errors.
	rec = env.do(http.MethodPost, "/komodo/project/stage/terminal", `{"project":"demo","public_number":1,"environment":"preview"}`, pubAuth())
	if rec.Code != http.StatusBadRequest || decodeBody(t, rec)["error"] != "invalid_stage_terminal_request" {
		t.Fatalf("stage invalid env = %d body=%s", rec.Code, rec.Body)
	}
	rec = env.do(http.MethodPost, "/komodo/project/stage/terminal", `{"project":"demo","public_number":1,"environment":"production","deployment_id":"bad"}`, pubAuth())
	if rec.Code != http.StatusBadRequest || decodeBody(t, rec)["error"] != "invalid_deployment_terminal_request" {
		t.Fatalf("stage invalid deployment = %d body=%s", rec.Code, rec.Body)
	}
	rec = env.do(http.MethodPost, "/komodo/project/stage/terminal", `{"project":"demo","public_number":1,"environment":"production"}`, agentAuth())
	if rec.Code != http.StatusForbidden {
		t.Fatalf("agent token stage terminal = %d body=%s", rec.Code, rec.Body)
	}
}

func TestStageTerminalLegacyPublicationBranch(t *testing.T) {
	env, fh := newHostEnv(t)
	fh.handler = stageHostHandler()
	env.komodo.override = func(op string, params map[string]any) (int, string) {
		if op == "ListTerminals" {
			return http.StatusOK, `[]`
		}
		if op == "CreateTerminal" {
			return http.StatusOK, `{"ok":true}`
		}
		return http.StatusOK, defaultKomodoResponse(op)
	}
	env.store.SeedIntegration(state.Integration{Project: "demo", StackID: testStackID, ServerID: "srv-1"})
	dep := 2
	env.store.SeedProductionRelease(state.ProductionRelease{
		Project: "demo", PublicNumber: 1, PublicationNumber: 2, DeployNumber: dep,
		Container: "cloudif-p1-p2-publication-web", Status: "ready", IsActive: true,
	})
	payload := `{"project":"demo","public_number":1,"deploy_number":2,"publication_number":2,"environment":"production","legacy":true,"container_candidates":["cloudif-p1-p2-publication-web"]}`
	rec := env.do(http.MethodPost, "/komodo/project/stage/terminal", payload, pubAuth())
	if rec.Code != http.StatusOK {
		t.Fatalf("legacy publication terminal = %d body=%s", rec.Code, rec.Body)
	}
	body := decodeBody(t, rec)
	if body["ok"] != true || body["legacyPublication"] != true || body["legacyBackend"] != false ||
		body["service"] != "web" || body["container"] != "cloudif-p1-p2-publication-web" ||
		body["stageCode"] != "P2" || body["target_mode"] != "container" ||
		body["sameRuntimeAcrossPromotion"] != false || body["terminalReady"] != true {
		t.Fatalf("legacy publication body = %s", rec.Body)
	}
	// Expected bridge missing from candidates -> identity invalid.
	bad := `{"project":"demo","public_number":1,"deploy_number":2,"publication_number":2,"environment":"production","legacy":true,"container_candidates":["other"]}`
	rec = env.do(http.MethodPost, "/komodo/project/stage/terminal", bad, pubAuth())
	if rec.Code != http.StatusConflict || decodeBody(t, rec)["error"] != "legacy_publication_terminal_identity_invalid" {
		t.Fatalf("legacy publication invalid = %d body=%s", rec.Code, rec.Body)
	}
}

// --- terminal/ensure --------------------------------------------------------

func TestProjectTerminalEnsureContainerAndStackTargets(t *testing.T) {
	env, fh := newHostEnv(t)
	env.api.stackRoot = t.TempDir()
	env.api.authzStateDir = t.TempDir()
	env.api.metadataPollDelay = time.Millisecond
	env.store.SeedIntegration(state.Integration{
		Project: "demo", StackID: testStackID, RepoID: testRepoID, ServerID: "srv-1",
	})
	authzStub := hostcmd.Result{ExitCode: 0, Stdout: `{"ok":true,"synced":true}` + "\n"}
	fh.handler = func(name string, args []string, stdin string) hostcmd.Result {
		if strings.HasSuffix(name, "cloudif-komodo-project-authz.py") {
			return authzStub
		}
		if name == "docker" && len(args) > 0 {
			switch args[0] {
			case "ps":
				return okJSON("")
			case "inspect":
				if hasArg(args, "--format") {
					return okJSON("running|healthy\n")
				}
				return okJSON(`[{"State":{"Running":true},"Config":{"Labels":{}}}]`)
			}
		}
		return hostcmd.Result{ExitCode: 1}
	}
	env.komodo.override = func(op string, params map[string]any) (int, string) {
		if op == "ListTerminals" {
			return http.StatusOK, `[]`
		}
		if op == "CreateTerminal" {
			return http.StatusOK, `{"ok":true}`
		}
		return http.StatusOK, defaultKomodoResponse(op)
	}
	payload := `{"project":"demo","actor_username":"Alice","access":{"owner":"Alice","acl":[]}}`
	rec := env.do(http.MethodPost, "/komodo/project/terminal/ensure", payload, pubAuth())
	if rec.Code != http.StatusOK {
		t.Fatalf("terminal ensure = %d body=%s", rec.Code, rec.Body)
	}
	body := decodeBody(t, rec)
	if body["ok"] != true || body["created"] != true || body["terminal"] != "cloudif-demo-alice" ||
		body["actor_username"] != "alice" || body["project_owner"] != "alice" ||
		body["target_mode"] != "container" || body["container_name"] != "cloudif-demo-web-1" ||
		body["server_id"] != "srv-1" ||
		body["url"] != "https://komodoiff.duckdns.org/servers/srv-1/container/cloudif-demo-web-1/terminal/cloudif-demo-alice" {
		t.Fatalf("terminal ensure body = %s", rec.Body)
	}
	if target := body["target"].(map[string]any); target["type"] != "Container" {
		t.Fatalf("terminal ensure target = %#v", target)
	}
	if audit := body["audit"].(map[string]any); audit["ok"] != true || audit["running"] != true {
		t.Fatalf("terminal ensure audit = %#v", audit)
	}
	if body["active_publication"].(map[string]any)["ok"] != false {
		t.Fatalf("active publication = %#v", body["active_publication"])
	}

	// Active publication binding + unified stack metadata -> stack target.
	env2, fh2 := newHostEnv(t)
	env2.api.stackRoot = t.TempDir()
	env2.api.authzStateDir = t.TempDir()
	env2.api.metadataPollDelay = time.Millisecond
	compose := filepath.Join(env2.api.stackRoot, "cloudif-demo", ".cloudif", "docker-compose.yml")
	if err := os.MkdirAll(filepath.Dir(compose), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(compose, []byte("services:\n  web:\n    image: node:22\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	expected := resolveLocalPath(compose)
	env2.store.SeedIntegration(state.Integration{
		Project: "demo", StackID: testStackID, RepoID: testRepoID, ServerID: "srv-1",
		PublicNumber: 2, ActiveDeploy: 4,
	})
	if err := env2.store.UpsertPublicationRuntime(t.Context(), state.PublicationRuntime{
		Project: "demo", PublicNumber: 2, DeployNumber: 4, StackID: testStackID, StackName: "cloudif-p2-d4",
		Container: "cloudif-p2-d4-web", Status: "ready",
	}); err != nil {
		t.Fatal(err)
	}
	fh2.handler = func(name string, args []string, stdin string) hostcmd.Result {
		if strings.HasSuffix(name, "cloudif-komodo-project-authz.py") {
			return authzStub
		}
		if name == "docker" && len(args) > 0 {
			switch args[0] {
			case "ps":
				if hasArg(args, "-aq") {
					return okJSON("cid1\n")
				}
				return okJSON("")
			case "inspect":
				if hasArg(args, "--format") {
					return okJSON("running|healthy\n")
				}
				row, _ := json.Marshal([]map[string]any{{
					"Id": "cid1", "Name": "/cloudif-p2-d4-web",
					"State": map[string]any{"Running": true, "Status": "running"},
					"Config": map[string]any{
						"Image": "cloudif/web",
						"Labels": map[string]string{
							"com.docker.compose.project.config_files": expected,
							"com.docker.compose.service":              "web",
						},
					},
				}})
				return okJSON(string(row))
			}
		}
		return hostcmd.Result{ExitCode: 1}
	}
	env2.komodo.override = func(op string, params map[string]any) (int, string) {
		if op == "ListTerminals" {
			return http.StatusOK, `[]`
		}
		if op == "CreateTerminal" {
			return http.StatusOK, `{"ok":true}`
		}
		return http.StatusOK, defaultKomodoResponse(op)
	}
	rec = env2.do(http.MethodPost, "/komodo/project/terminal/ensure", payload, pubAuth())
	if rec.Code != http.StatusOK {
		t.Fatalf("terminal ensure stack = %d body=%s", rec.Code, rec.Body)
	}
	body = decodeBody(t, rec)
	if body["target_mode"] != "stack" || body["terminal"] != "cloudif-demo-alice" ||
		body["url"] != "https://komodoiff.duckdns.org/stacks/"+testStackID+"/service/web/terminal/cloudif-demo-alice" {
		t.Fatalf("terminal ensure stack body = %s", rec.Body)
	}
	if target := body["target"].(map[string]any); target["type"] != "Stack" {
		t.Fatalf("terminal ensure stack target = %#v", target)
	}
	meta := body["stack_metadata"].(map[string]any)
	if meta["ok"] != true || meta["changed"] != true || meta["public_number"] != "2" || meta["deploy_number"] != "4" {
		t.Fatalf("stack metadata = %#v", meta)
	}
	if active := body["active_publication"].(map[string]any); active["ok"] != true || active["stack_id"] != testStackID {
		t.Fatalf("active publication = %#v", active)
	}
	if len(env2.komodo.paramsFor("UpdateStack")) != 1 {
		t.Fatalf("UpdateStack calls = %d", len(env2.komodo.paramsFor("UpdateStack")))
	}
}

func TestProjectTerminalEnsureAuthorizationAndFailures(t *testing.T) {
	env, fh := newHostEnv(t)
	env.api.stackRoot = t.TempDir()
	env.api.authzStateDir = t.TempDir()
	env.store.SeedIntegration(state.Integration{Project: "demo", StackID: testStackID, ServerID: "srv-1"})
	authzStub := hostcmd.Result{ExitCode: 0, Stdout: `{"ok":true}` + "\n"}
	fh.handler = func(name string, args []string, stdin string) hostcmd.Result {
		if strings.HasSuffix(name, "cloudif-komodo-project-authz.py") {
			return authzStub
		}
		if name == "docker" && len(args) > 0 && args[0] == "ps" {
			return okJSON("")
		}
		return hostcmd.Result{ExitCode: 1}
	}
	env.komodo.override = func(op string, params map[string]any) (int, string) {
		if op == "ListTerminals" {
			return http.StatusOK, `[]`
		}
		if op == "CreateTerminal" {
			return http.StatusInternalServerError, `{"ok":false,"error":"boom"}`
		}
		return http.StatusOK, defaultKomodoResponse(op)
	}
	// Actor not owner and no matching ACL/group -> 403.
	rec := env.do(http.MethodPost, "/komodo/project/terminal/ensure",
		`{"project":"demo","actor_username":"bob","access":{"owner":"alice","acl":[]}}`, pubAuth())
	if rec.Code != http.StatusForbidden {
		t.Fatalf("terminal ensure forbidden = %d body=%s", rec.Code, rec.Body)
	}
	body := decodeBody(t, rec)
	if body["error"] != "actor_not_authorized" || body["actor"] != "bob" || body["project"] != "demo" {
		t.Fatalf("forbidden body = %s", rec.Body)
	}
	// Admin group is accepted even without ownership; CreateTerminal failure -> 502.
	rec = env.do(http.MethodPost, "/komodo/project/terminal/ensure",
		`{"project":"demo","actor_username":"carol","actor_groups":["CloudIF-Professor"],"access":{"owner":"alice","acl":[]}}`, pubAuth())
	if rec.Code != http.StatusBadGateway || decodeBody(t, rec)["error"] != "terminal_create_failed" {
		t.Fatalf("terminal ensure create failure = %d body=%s", rec.Code, rec.Body)
	}

	// Authz helper rejection -> 422 actor_permission_sync_failed.
	authzStub = hostcmd.Result{ExitCode: 0, Stdout: `{"ok":false,"error":"denied"}` + "\n"}
	rec = env.do(http.MethodPost, "/komodo/project/terminal/ensure",
		`{"project":"demo","actor_username":"alice","access":{"owner":"alice","acl":[]}}`, pubAuth())
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("terminal ensure authz failure = %d body=%s", rec.Code, rec.Body)
	}
	body = decodeBody(t, rec)
	if body["error"] != "actor_permission_sync_failed" || body["sync"].(map[string]any)["error"] != "denied" {
		t.Fatalf("authz failure body = %s", rec.Body)
	}
}

// --- membership/reconcile ---------------------------------------------------

func TestProjectMembershipReconcileCreatesPersistsAndRemoves(t *testing.T) {
	env, fh := newHostEnv(t)
	env.api.stackRoot = t.TempDir()
	env.api.authzStateDir = t.TempDir()
	env.store.SeedIntegration(state.Integration{
		Project: "demo", StackID: testStackID, RepoID: testRepoID, ServerID: "srv-1",
	})
	env.store.SeedPreviewState(state.ProjectPreviewState{
		Project: "demo", StackID: testStackID, Container: "cloudif-p3-preview-web",
	})
	if err := env.store.UpsertPublicationRuntime(t.Context(), state.PublicationRuntime{
		Project: "demo", PublicNumber: 1, DeployNumber: 2, StackID: "stack-runtime", StackName: "cloudif-p1-d2",
		Container: "cloudif-p1-d2-web", Status: "ready",
	}); err != nil {
		t.Fatal(err)
	}
	if err := env.store.UpsertProjectMemberTerminal(t.Context(), state.ProjectMemberTerminal{
		Project: "demo", Username: "carol", StackID: "old-stack",
		Terminal: "cloudif-demo-carol", TargetJSON: `{"type":"Stack","params":{"stack":"old-stack","service":"web"}}`,
	}); err != nil {
		t.Fatal(err)
	}
	fh.handler = func(name string, args []string, stdin string) hostcmd.Result {
		if strings.HasSuffix(name, "cloudif-komodo-project-authz.py") {
			return okJSON(`{"ok":true,"synced":true}` + "\n")
		}
		if name == "docker" && len(args) > 0 {
			switch args[0] {
			case "ps":
				return okJSON("")
			case "inspect":
				if hasArg(args, "{{.State.Running}}") || hasArg(args, "{{.State.Running}}\n") {
					return okJSON("true\n")
				}
				// args are ["inspect", container, "--format", "{{.State.Running}}"]
				for _, a := range args {
					if strings.Contains(a, "State.Running") {
						return okJSON("true\n")
					}
				}
			}
		}
		return hostcmd.Result{ExitCode: 1}
	}
	existing := false
	env.komodo.override = func(op string, params map[string]any) (int, string) {
		switch op {
		case "ListTerminals":
			if existing {
				return http.StatusOK, `[{"name":"cloudif-demo-alice","command":"exec sh"},{"name":"cloudif-demo-bob","command":"exec sh"}]`
			}
			return http.StatusOK, `[]`
		case "CreateTerminal":
			return http.StatusOK, `{"ok":true}`
		case "DeleteTerminal":
			return http.StatusNotFound, `{"error":"terminal not found"}`
		}
		return http.StatusOK, defaultKomodoResponse(op)
	}
	payload := `{"project":"demo","access":{"owner":"Alice","acl":[{"type":"user","subject":"Bob"},{"type":"group","subject":"CloudIF-Alunos"}]}}`
	rec := env.do(http.MethodPost, "/komodo/project/membership/reconcile", payload, pubAuth())
	if rec.Code != http.StatusOK {
		t.Fatalf("membership reconcile = %d body=%s", rec.Code, rec.Body)
	}
	body := decodeBody(t, rec)
	if body["ok"] != true || body["owner"] != "alice" || body["runtime_targets"].(float64) != 2 ||
		body["previewIncluded"] != true || body["waiting_for_publication"] != false ||
		body["waiting_for_identity"] != false {
		t.Fatalf("membership body = %s", rec.Body)
	}
	users := body["desired_users"].([]any)
	if len(users) != 2 || users[0] != "alice" || users[1] != "bob" {
		t.Fatalf("desired_users = %#v", users)
	}
	terminals := body["terminals"].(map[string]any)
	if len(terminals["created"].([]any)) != 4 || len(terminals["existing"].([]any)) != 0 ||
		len(terminals["removed"].([]any)) != 1 || len(terminals["errors"].([]any)) != 0 {
		t.Fatalf("terminals = %#v", terminals)
	}
	removed := terminals["removed"].([]any)[0].(map[string]any)
	if removed["username"] != "carol" || removed["stack_id"] != "old-stack" || removed["terminal"] != "cloudif-demo-carol" {
		t.Fatalf("removed descriptor = %#v", removed)
	}
	if len(env.komodo.paramsFor("CreateTerminal")) != 4 {
		t.Fatalf("CreateTerminal calls = %d", len(env.komodo.paramsFor("CreateTerminal")))
	}
	rows, err := env.store.ListProjectMemberTerminals(t.Context(), "demo")
	if err != nil || len(rows) != 4 {
		t.Fatalf("persisted terminals = %+v err=%v", rows, err)
	}
	foundTarget := false
	for _, row := range rows {
		if row.Username == "carol" {
			t.Fatalf("carol row was not removed: %+v", row)
		}
		if row.Terminal == "" || !strings.Contains(row.TargetJSON, `"type":"Stack"`) {
			t.Fatalf("terminal row missing columns: %+v", row)
		}
		if row.Username == "alice" && row.StackID == testStackID && row.Terminal == "cloudif-demo-alice" {
			foundTarget = true
		}
	}
	if !foundTarget {
		t.Fatalf("preview row for alice missing: %+v", rows)
	}

	// Second reconcile sees the terminals already present (no new creates).
	existing = true
	beforeCreates := len(env.komodo.paramsFor("CreateTerminal"))
	rec = env.do(http.MethodPost, "/komodo/project/membership/reconcile",
		`{"project":"demo","access":{"owner":"alice","acl":[{"type":"user","subject":"bob"}]}}`, pubAuth())
	if rec.Code != http.StatusOK {
		t.Fatalf("membership reconcile existing = %d body=%s", rec.Code, rec.Body)
	}
	body = decodeBody(t, rec)
	terminals = body["terminals"].(map[string]any)
	if len(terminals["existing"].([]any)) != 4 || len(terminals["created"].([]any)) != 0 {
		t.Fatalf("existing terminals = %#v", terminals)
	}
	if len(env.komodo.paramsFor("CreateTerminal")) != beforeCreates {
		t.Fatalf("unexpected new CreateTerminal calls")
	}
	// Existing rows must still be present (no duplicate upsert failure).
	if rows, err := env.store.ListProjectMemberTerminals(t.Context(), "demo"); err != nil || len(rows) != 4 {
		t.Fatalf("persisted terminals after re-run = %+v err=%v", rows, err)
	}
}

func TestProjectMembershipReconcileErrorsAndNotIntegrated(t *testing.T) {
	env, fh := newHostEnv(t)
	env.api.stackRoot = t.TempDir()
	env.api.authzStateDir = t.TempDir()
	env.store.SeedIntegration(state.Integration{Project: "demo", StackID: testStackID, ServerID: "srv-1"})
	env.store.SeedPreviewState(state.ProjectPreviewState{Project: "demo", StackID: testStackID, Container: "cloudif-p3-preview-web"})
	fh.handler = func(name string, args []string, stdin string) hostcmd.Result {
		if strings.HasSuffix(name, "cloudif-komodo-project-authz.py") {
			return okJSON(`{"ok":false,"error":"denied"}` + "\n")
		}
		return hostcmd.Result{ExitCode: 1}
	}
	rec := env.do(http.MethodPost, "/komodo/project/membership/reconcile",
		`{"project":"demo","access":{"owner":"alice","acl":[]}}`, pubAuth())
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("membership authz failure = %d body=%s", rec.Code, rec.Body)
	}
	body := decodeBody(t, rec)
	if body["error"] != "authz_sync_failed" || body["authz"].(map[string]any)["error"] != "denied" {
		t.Fatalf("membership authz body = %s", rec.Body)
	}

	// Terminal create failure -> multi-status 207 with per-target errors and no rows.
	fh.handler = func(name string, args []string, stdin string) hostcmd.Result {
		if strings.HasSuffix(name, "cloudif-komodo-project-authz.py") {
			return okJSON(`{"ok":true}` + "\n")
		}
		return hostcmd.Result{ExitCode: 1}
	}
	env.komodo.override = func(op string, params map[string]any) (int, string) {
		if op == "ListTerminals" {
			return http.StatusOK, `[]`
		}
		if op == "CreateTerminal" {
			return http.StatusInternalServerError, `{"ok":false,"error":"boom"}`
		}
		return http.StatusOK, defaultKomodoResponse(op)
	}
	rec = env.do(http.MethodPost, "/komodo/project/membership/reconcile",
		`{"project":"demo","access":{"owner":"alice","acl":[]}}`, pubAuth())
	if rec.Code != http.StatusMultiStatus {
		t.Fatalf("membership create failure = %d body=%s", rec.Code, rec.Body)
	}
	body = decodeBody(t, rec)
	terminals := body["terminals"].(map[string]any)
	if body["ok"] != false || len(terminals["created"].([]any)) != 0 || len(terminals["errors"].([]any)) != 1 ||
		terminals["errors"].([]any)[0].(map[string]any)["stage"] != "create_terminal" {
		t.Fatalf("membership create failure body = %s", rec.Body)
	}
	if rows, _ := env.store.ListProjectMemberTerminals(t.Context(), "demo"); len(rows) != 0 {
		t.Fatalf("failed terminal must not persist rows: %+v", rows)
	}

	// Unknown project -> 404 project_not_integrated; agent token -> 403.
	rec = env.do(http.MethodPost, "/komodo/project/membership/reconcile", `{"project":"nope"}`, pubAuth())
	if rec.Code != http.StatusNotFound || decodeBody(t, rec)["error"] != "project_not_integrated" {
		t.Fatalf("membership not integrated = %d body=%s", rec.Code, rec.Body)
	}
	rec = env.do(http.MethodPost, "/komodo/project/membership/reconcile", `{"project":"demo"}`, agentAuth())
	if rec.Code != http.StatusForbidden {
		t.Fatalf("agent token membership = %d body=%s", rec.Code, rec.Body)
	}
}
