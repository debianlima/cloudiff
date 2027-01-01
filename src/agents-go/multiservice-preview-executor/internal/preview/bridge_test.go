package preview_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"cloudiff.local/agents/multiservice-preview-executor/internal/engine"
	"cloudiff.local/agents/multiservice-preview-executor/internal/engine/enginetest"
	"cloudiff.local/agents/multiservice-preview-executor/internal/preview"
	"cloudiff.local/agents/multiservice-preview-executor/internal/state"
)

const bridgeTestName = "cloudif-p1026-w1-preview-web"

func newBridgeHarness(t *testing.T) (*preview.Service, *enginetest.Fake, *state.Memory, string) {
	t.Helper()
	fake := enginetest.New()
	fake.HostPorts["web"] = 18101
	fake.HostPorts["api"] = 18102
	store := state.NewMemory()
	root := t.TempDir()
	service := preview.New(fake, store, preview.Options{
		ProbeTimeout:         50 * time.Millisecond,
		Probe:                okProbe,
		Clock:                func() time.Time { return time.Unix(1_760_000_000, 0) },
		Logger:               slog.New(slog.NewTextHandler(io.Discard, nil)),
		BridgeRoot:           root,
		BridgeHealthTimeout:  20 * time.Millisecond,
		BridgeHealthInterval: time.Millisecond,
	})
	return service, fake, store, root
}

func registerBridgeImage(fake *enginetest.Fake) {
	fake.RegisterImageInfo(preview.WorkspaceBridgeImageRef, engine.ImageInfo{
		ID:          preview.WorkspaceBridgeImageDigest,
		RepoDigests: []string{preview.WorkspaceBridgeImageRef},
	})
}

func createBridgePreview(t *testing.T, service *preview.Service, fake *enginetest.Fake, payload map[string]any) string {
	t.Helper()
	registerValidImages(fake, payload)
	if _, err := service.Create(context.Background(), payload); err != nil {
		t.Fatalf("create preview: %v", err)
	}
	return payloadPreviewID(payload)
}

func bridgeRequest(previewID, slug string) map[string]any {
	return map[string]any{
		"preview_id":       previewID,
		"project_slug":     slug,
		"public_number":    1026,
		"workspace_number": 1,
	}
}

func TestNormalizeWorkspaceBridgeRequest(t *testing.T) {
	cases := []struct {
		name     string
		payload  any
		wantSlug string
		code     string
		wantErr  bool
	}{
		{name: "valid", payload: map[string]any{"preview_id": "pv_" + repeat("1", 24), "project_slug": "project-a", "public_number": 1026, "workspace_number": 1}, wantSlug: "project-a"},
		{name: "slug is trimmed and lowercased", payload: map[string]any{"preview_id": "pv_" + repeat("1", 24), "project_slug": " Project-A ", "public_number": 1, "workspace_number": 2}, wantSlug: "project-a"},
		{name: "numeric strings", payload: map[string]any{"preview_id": "pv_" + repeat("1", 24), "project_slug": "project-a", "public_number": "1026", "workspace_number": "7"}, wantSlug: "project-a"},
		{name: "json numbers", payload: map[string]any{"preview_id": "pv_" + repeat("1", 24), "project_slug": "project-a", "public_number": json.Number("1026"), "workspace_number": json.Number("1")}, wantSlug: "project-a"},
		{name: "not an object", payload: []any{}, code: "invalid_workspace_bridge_request", wantErr: true},
		{name: "nil", payload: nil, code: "invalid_workspace_bridge_request", wantErr: true},
		{name: "missing field", payload: map[string]any{"preview_id": "pv_" + repeat("1", 24), "project_slug": "project-a", "public_number": 1}, code: "invalid_workspace_bridge_request", wantErr: true},
		{name: "extra field", payload: map[string]any{"preview_id": "pv_" + repeat("1", 24), "project_slug": "project-a", "public_number": 1, "workspace_number": 1, "force": true}, code: "invalid_workspace_bridge_request", wantErr: true},
		{name: "invalid slug", payload: map[string]any{"preview_id": "pv_" + repeat("1", 24), "project_slug": "-bad", "public_number": 1, "workspace_number": 1}, code: "invalid_workspace_bridge_request", wantErr: true},
		{name: "invalid preview id", payload: map[string]any{"preview_id": "pv_xyz", "project_slug": "project-a", "public_number": 1, "workspace_number": 1}, code: "invalid_workspace_bridge_request", wantErr: true},
		{name: "public number zero", payload: map[string]any{"preview_id": "pv_" + repeat("1", 24), "project_slug": "project-a", "public_number": 0, "workspace_number": 1}, code: "invalid_workspace_bridge_number", wantErr: true},
		{name: "public number above range", payload: map[string]any{"preview_id": "pv_" + repeat("1", 24), "project_slug": "project-a", "public_number": 1_000_000_000, "workspace_number": 1}, code: "invalid_workspace_bridge_number", wantErr: true},
		{name: "workspace number zero", payload: map[string]any{"preview_id": "pv_" + repeat("1", 24), "project_slug": "project-a", "public_number": 1, "workspace_number": 0}, code: "invalid_workspace_bridge_number", wantErr: true},
		{name: "workspace number above range", payload: map[string]any{"preview_id": "pv_" + repeat("1", 24), "project_slug": "project-a", "public_number": 1, "workspace_number": 1_000_000}, code: "invalid_workspace_bridge_number", wantErr: true},
		{name: "non numeric number", payload: map[string]any{"preview_id": "pv_" + repeat("1", 24), "project_slug": "project-a", "public_number": "abc", "workspace_number": 1}, code: "invalid_workspace_bridge_request", wantErr: true},
		{name: "fractional number", payload: map[string]any{"preview_id": "pv_" + repeat("1", 24), "project_slug": "project-a", "public_number": 1.5, "workspace_number": 1}, code: "invalid_workspace_bridge_request", wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			request, err := preview.NormalizeWorkspaceBridgeRequest(tc.payload)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected %s, got request %+v", tc.code, request)
				}
				if err.Code != tc.code {
					t.Fatalf("code = %q, want %q", err.Code, tc.code)
				}
				if err.Status != 400 {
					t.Fatalf("status = %d, want 400", err.Status)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if request.ProjectSlug != tc.wantSlug {
				t.Fatalf("slug = %q, want %q", request.ProjectSlug, tc.wantSlug)
			}
			if request.PublicNumber < 1 || request.WorkspaceNumber < 1 {
				t.Fatalf("numbers were not normalized: %+v", request)
			}
			if request.PreviewID != "pv_"+repeat("1", 24) {
				t.Fatalf("preview id = %q", request.PreviewID)
			}
		})
	}
}

func TestWorkspaceBridgeName(t *testing.T) {
	name, err := preview.WorkspaceBridgeName(1026, 1)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if name != bridgeTestName {
		t.Fatalf("name = %q, want %q", name, bridgeTestName)
	}
	if _, err := preview.WorkspaceBridgeName(0, 1); err == nil || err.Code != "invalid_workspace_bridge_number" {
		t.Fatalf("zero public number: %v", err)
	}
	if _, err := preview.WorkspaceBridgeName(1, 1_000_000); err == nil || err.Code != "invalid_workspace_bridge_number" {
		t.Fatalf("workspace number above range: %v", err)
	}
}

func TestRenderWorkspaceBridgeConfig(t *testing.T) {
	services := []state.Service{
		{Service: "web", ContainerName: "cloudif-pv-000000000000000000000001-web", Port: 8080},
		{Service: "api", ContainerName: "cloudif-pv-000000000000000000000001-api", Port: 3000},
	}
	routes := []state.Route{
		{PathPrefix: "/", Service: "web"},
		{PathPrefix: "/api", Service: "api", StripPrefix: true},
	}
	config, err := preview.RenderWorkspaceBridgeConfig(services, routes)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	for _, want := range []string{
		"pid /tmp/nginx.pid;\n",
		"    listen 80;\n",
		`    location = /__cloudif_bridge_health { default_type application/json; return 200 '{"ok":true,"service":"cloudif-preview-workspace-bridge"}'; }`,
		"    location = /api {\n",
		"    location ^~ /api/ {\n",
		"      proxy_pass http://cloudif-pv-000000000000000000000001-api:3000/;\n",
		"    location / {\n",
		"      proxy_pass http://cloudif-pv-000000000000000000000001-web:8080;\n",
		"      proxy_set_header Host $host;\n",
		`      proxy_set_header Connection "upgrade";`,
	} {
		if !strings.Contains(config, want) {
			t.Fatalf("config missing %q:\n%s", want, config)
		}
	}
	if !strings.HasSuffix(config, "  }\n}\n") {
		t.Fatalf("config must end with the closed server/http blocks:\n%s", config)
	}
	// Longest prefix first, exactly like the reference sort.
	if strings.Index(config, "location = /api") > strings.Index(config, "location / {") {
		t.Fatalf("routes are not rendered longest-prefix-first:\n%s", config)
	}
	if strings.Contains(config, "proxy_pass http://cloudif-pv-000000000000000000000001-api:3000;\n    }\n    location / {") {
		t.Fatalf("stripPrefix route must proxy with a trailing slash:\n%s", config)
	}

	if _, err := preview.RenderWorkspaceBridgeConfig(nil, routes); err == nil || err.Code != "workspace_bridge_contract_invalid" {
		t.Fatalf("empty services: %v", err)
	}
	ghost := []state.Route{{PathPrefix: "/x", Service: "ghost"}}
	if _, err := preview.RenderWorkspaceBridgeConfig(services, ghost); err == nil || err.Code != "workspace_bridge_route_invalid" {
		t.Fatalf("unknown route service: %v", err)
	}
}

func TestEnsureWorkspaceBridgeCreatesHardenedContainer(t *testing.T) {
	service, fake, _, root := newBridgeHarness(t)
	registerBridgeImage(fake)
	payload := validPayload()
	previewID := createBridgePreview(t, service, fake, payload)

	result, err := service.EnsureWorkspaceBridge(context.Background(), bridgeRequest(previewID, "project-a"))
	if err != nil {
		t.Fatalf("ensure: %v", err)
	}
	if result["ok"] != true || result["bridge"] != bridgeTestName || result["preview_id"] != previewID {
		t.Fatalf("unexpected response: %#v", result)
	}
	if result["previous_preview_id"] != "" || result["idempotent"] != false {
		t.Fatalf("first call must not be idempotent: %#v", result)
	}
	if result["project_slug"] != "project-a" || result["public_number"] != 1026 || result["workspace_number"] != 1 {
		t.Fatalf("unexpected identification: %#v", result)
	}
	if result["user"] != "101:101" || result["read_only"] != true || result["secretValuesIncluded"] != false {
		t.Fatalf("unexpected hardening flags: %#v", result)
	}
	published, ok := result["published_ports"].([]any)
	if !ok || len(published) != 0 {
		t.Fatalf("published_ports must be an empty array: %#v", result["published_ports"])
	}
	capabilities, ok := result["capabilities"].([]string)
	if !ok || len(capabilities) != 1 || capabilities[0] != "NET_BIND_SERVICE" {
		t.Fatalf("unexpected capabilities: %#v", result["capabilities"])
	}

	specs := fake.BridgeSpecs()
	if len(specs) != 1 {
		t.Fatalf("expected one bridge container, got %d", len(specs))
	}
	spec := specs[0]
	if spec.Name != bridgeTestName || spec.ImageRef != preview.WorkspaceBridgeImageRef {
		t.Fatalf("unexpected spec identity: %+v", spec)
	}
	if spec.User != "101:101" || spec.Network != preview.PublicationNetwork || spec.NetworkAlias != bridgeTestName {
		t.Fatalf("unexpected runtime identity: %+v", spec)
	}
	if spec.PidsLimit != 128 || spec.MemoryBytes != 128<<20 || spec.NanoCPUs != 250_000_000 || spec.RestartPolicy != "unless-stopped" {
		t.Fatalf("unexpected limits: %+v", spec)
	}
	if strings.Join(spec.CapDrop, ",") != "ALL" || strings.Join(spec.CapAdd, ",") != "NET_BIND_SERVICE" {
		t.Fatalf("unexpected capabilities: drop=%v add=%v", spec.CapDrop, spec.CapAdd)
	}
	if tmpfs := spec.Tmpfs["/tmp"]; !strings.Contains(tmpfs, "uid=101") || !strings.Contains(tmpfs, "noexec") {
		t.Fatalf("unexpected tmpfs: %q", tmpfs)
	}
	configPath := filepath.Join(root, bridgeTestName, "nginx.conf")
	if len(spec.Mounts) != 1 || spec.Mounts[0].Source != configPath || spec.Mounts[0].Target != "/etc/nginx/nginx.conf" || !spec.Mounts[0].ReadOnly {
		t.Fatalf("unexpected mount: %+v", spec.Mounts)
	}
	wantLabels := map[string]string{
		"org.cloudiff.preview-workspace-bridge": "true",
		"org.cloudiff.project":                  "project-a",
		"org.cloudiff.public-number":            "1026",
		"org.cloudiff.workspace-number":         "1",
	}
	if len(spec.Labels) != len(wantLabels) {
		t.Fatalf("unexpected labels: %#v", spec.Labels)
	}
	for key, want := range wantLabels {
		if spec.Labels[key] != want {
			t.Fatalf("label %s = %q, want %q", key, spec.Labels[key], want)
		}
	}

	config, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatalf("read rendered config: %v", err)
	}
	if !strings.Contains(string(config), preview.ContainerName(previewID, "web")+":8080") {
		t.Fatalf("rendered config does not target the preview web container:\n%s", config)
	}
	mapping, err := os.ReadFile(filepath.Join(root, bridgeTestName, "preview.json"))
	if err != nil {
		t.Fatalf("read mapping: %v", err)
	}
	if string(mapping) != `{"preview_id":"`+previewID+`"}`+"\n" {
		t.Fatalf("unexpected mapping: %q", mapping)
	}

	container, found := fake.Container(bridgeTestName)
	if !found {
		t.Fatal("bridge container missing")
	}
	for _, network := range []string{preview.PublicationNetwork, preview.NetworkName(previewID)} {
		if !contains(container.Networks, network) {
			t.Fatalf("bridge is not attached to %s: %v", network, container.Networks)
		}
	}
	if fake.ConnectCalls() != 1 {
		t.Fatalf("expected one network connect, got %d", fake.ConnectCalls())
	}
	calls := fake.ExecCalls()
	if len(calls) != 1 || calls[0].Container != bridgeTestName || strings.Join(calls[0].Argv, " ") != "wget -qO- http://127.0.0.1/__cloudif_bridge_health" {
		t.Fatalf("unexpected exec calls: %+v", calls)
	}
}

func TestEnsureWorkspaceBridgeIsIdempotent(t *testing.T) {
	service, fake, _, _ := newBridgeHarness(t)
	registerBridgeImage(fake)
	payload := validPayload()
	previewID := createBridgePreview(t, service, fake, payload)
	request := bridgeRequest(previewID, "project-a")

	if _, err := service.EnsureWorkspaceBridge(context.Background(), request); err != nil {
		t.Fatalf("first ensure: %v", err)
	}
	replay, err := service.EnsureWorkspaceBridge(context.Background(), request)
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	if replay["idempotent"] != true || replay["previous_preview_id"] != previewID {
		t.Fatalf("replay must be idempotent for the same preview: %#v", replay)
	}
	if len(fake.BridgeSpecs()) != 1 {
		t.Fatalf("replay recreated the bridge container: %d specs", len(fake.BridgeSpecs()))
	}
	if fake.ConnectCalls() != 1 {
		t.Fatalf("replay reconnected the network: %d connects", fake.ConnectCalls())
	}
	calls := fake.ExecCalls()
	if len(calls) != 2 {
		t.Fatalf("expected health + reload after replay, got %+v", calls)
	}
	if strings.Join(calls[1].Argv, " ") != "nginx -s reload" {
		t.Fatalf("replay must reload nginx, got %+v", calls[1])
	}
}

func TestEnsureWorkspaceBridgeSwitchesPreviewAndDropsOldNetwork(t *testing.T) {
	service, fake, _, _ := newBridgeHarness(t)
	registerBridgeImage(fake)
	payloadA := validPayload()
	previewA := createBridgePreview(t, service, fake, payloadA)
	payloadB := validPayload()
	payloadB["preview_id"] = "pv_" + repeat("9", 24)
	previewB := createBridgePreview(t, service, fake, payloadB)

	if _, err := service.EnsureWorkspaceBridge(context.Background(), bridgeRequest(previewA, "project-a")); err != nil {
		t.Fatalf("ensure A: %v", err)
	}
	result, err := service.EnsureWorkspaceBridge(context.Background(), bridgeRequest(previewB, "project-a"))
	if err != nil {
		t.Fatalf("ensure B: %v", err)
	}
	if result["previous_preview_id"] != previewA || result["idempotent"] != false {
		t.Fatalf("switch must report the previous preview: %#v", result)
	}
	container, found := fake.Container(bridgeTestName)
	if !found {
		t.Fatal("bridge container missing")
	}
	if !contains(container.Networks, preview.NetworkName(previewB)) {
		t.Fatalf("bridge is not attached to the new preview network: %v", container.Networks)
	}
	if contains(container.Networks, preview.NetworkName(previewA)) {
		t.Fatalf("bridge kept the old preview network: %v", container.Networks)
	}
	if !contains(container.Networks, preview.PublicationNetwork) {
		t.Fatalf("bridge left the publications network: %v", container.Networks)
	}
	if fake.DisconnectCalls() != 1 {
		t.Fatalf("expected one stale network disconnect, got %d", fake.DisconnectCalls())
	}
}

func TestEnsureWorkspaceBridgeRejectsIncompatibleRuntime(t *testing.T) {
	service, fake, _, _ := newBridgeHarness(t)
	registerBridgeImage(fake)
	payload := validPayload()
	previewID := createBridgePreview(t, service, fake, payload)

	goodLabels := map[string]string{
		"org.cloudiff.preview-workspace-bridge": "true",
		"org.cloudiff.project":                  "project-a",
		"org.cloudiff.public-number":            "1026",
		"org.cloudiff.workspace-number":         "1",
	}
	fake.SeedBridgeContainer(bridgeTestName, preview.WorkspaceBridgeImageDigest, map[string]string{
		"org.cloudiff.preview-workspace-bridge": "true",
		"org.cloudiff.project":                  "other-project",
		"org.cloudiff.public-number":            "1026",
		"org.cloudiff.workspace-number":         "1",
	}, []string{preview.PublicationNetwork})
	_, err := service.EnsureWorkspaceBridge(context.Background(), bridgeRequest(previewID, "project-a"))
	requireContractError(t, err, "workspace_bridge_conflict", 409)
	if len(fake.BridgeSpecs()) != 0 {
		t.Fatal("conflicting name was recreated")
	}

	fake.SeedBridgeContainer(bridgeTestName, "sha256:"+repeat("a", 64), goodLabels, []string{preview.PublicationNetwork})
	_, err = service.EnsureWorkspaceBridge(context.Background(), bridgeRequest(previewID, "project-a"))
	requireContractError(t, err, "workspace_bridge_conflict", 409)
}

func TestEnsureWorkspaceBridgeImageApproval(t *testing.T) {
	service, fake, _, _ := newBridgeHarness(t)
	payload := validPayload()
	previewID := createBridgePreview(t, service, fake, payload)
	request := bridgeRequest(previewID, "project-a")

	// An image retagged locally keeps another local ID but the approved repo
	// digest, which is enough for the bridge.
	fake.RegisterImageInfo(preview.WorkspaceBridgeImageRef, engine.ImageInfo{
		ID:          "sha256:" + repeat("b", 64),
		RepoDigests: []string{preview.WorkspaceBridgeImageRef},
	})
	if _, err := service.EnsureWorkspaceBridge(context.Background(), request); err != nil {
		t.Fatalf("repo digest must be accepted: %v", err)
	}
	fake.RemoveContainer(context.Background(), bridgeTestName)

	// A digest anywhere else is a mismatch.
	fake.RegisterImageInfo(preview.WorkspaceBridgeImageRef, engine.ImageInfo{
		ID:          "sha256:" + repeat("c", 64),
		RepoDigests: []string{"nginx@sha256:" + repeat("d", 64)},
	})
	_, err := service.EnsureWorkspaceBridge(context.Background(), request)
	requireContractError(t, err, "workspace_bridge_image_mismatch", 409)
	if len(fake.BridgeSpecs()) != 1 {
		t.Fatal("mismatched image created a bridge")
	}

	// A missing bridge image is the u47 docker_operation_failed (502), not the
	// 404 image_not_found of the build-image contract.
	delete(fake.Images, preview.WorkspaceBridgeImageRef)
	_, err = service.EnsureWorkspaceBridge(context.Background(), request)
	contractErr := requireContractError(t, err, "docker_operation_failed", 502)
	detail, ok := contractErr.Detail.(map[string]any)
	if !ok {
		t.Fatalf("unexpected detail: %#v", contractErr.Detail)
	}
	if _, ok := detail["operation"]; !ok {
		t.Fatalf("docker failure without operation: %#v", detail)
	}
}

func TestEnsureWorkspaceBridgeRejectsPreviewMismatch(t *testing.T) {
	service, fake, store, _ := newBridgeHarness(t)
	registerBridgeImage(fake)
	payload := validPayload()
	previewID := createBridgePreview(t, service, fake, payload)

	_, err := service.EnsureWorkspaceBridge(context.Background(), bridgeRequest(previewID, "other-project"))
	requireContractError(t, err, "workspace_bridge_preview_mismatch", 409)

	_, err = service.EnsureWorkspaceBridge(context.Background(), bridgeRequest("pv_"+repeat("2", 24), "project-a"))
	requireContractError(t, err, "preview_not_found", 404)

	row, found, err := store.Get(context.Background(), previewID)
	if err != nil || !found {
		t.Fatalf("state read: found=%v err=%v", found, err)
	}
	row.Status = "failed"
	if err := store.Put(context.Background(), row); err != nil {
		t.Fatalf("state put: %v", err)
	}
	_, err = service.EnsureWorkspaceBridge(context.Background(), bridgeRequest(previewID, "project-a"))
	requireContractError(t, err, "workspace_bridge_preview_mismatch", 409)
	if len(fake.BridgeSpecs()) != 0 {
		t.Fatal("mismatched preview created a bridge")
	}
}

func TestPreviewDeleteDetachesBridgeFromPreviewNetwork(t *testing.T) {
	service, fake, _, _ := newBridgeHarness(t)
	registerBridgeImage(fake)
	payload := validPayload()
	previewID := createBridgePreview(t, service, fake, payload)
	if _, err := service.EnsureWorkspaceBridge(context.Background(), bridgeRequest(previewID, "project-a")); err != nil {
		t.Fatalf("ensure bridge: %v", err)
	}
	if _, err := service.Delete(context.Background(), previewID, "deleted"); err != nil {
		t.Fatalf("delete preview: %v", err)
	}
	container, found := fake.Container(bridgeTestName)
	if !found {
		t.Fatal("preview delete must not remove the bridge container")
	}
	if contains(container.Networks, preview.NetworkName(previewID)) {
		t.Fatalf("bridge kept the removed preview network: %v", container.Networks)
	}
	if !contains(container.Networks, preview.PublicationNetwork) {
		t.Fatalf("bridge lost the publications network: %v", container.Networks)
	}
}

func TestEnsureWorkspaceBridgeReloadExecErrorIsConflict(t *testing.T) {
	service, fake, _, _ := newBridgeHarness(t)
	registerBridgeImage(fake)
	payload := validPayload()
	previewID := createBridgePreview(t, service, fake, payload)
	if _, err := service.EnsureWorkspaceBridge(context.Background(), bridgeRequest(previewID, "project-a")); err != nil {
		t.Fatalf("ensure: %v", err)
	}
	fake.ExecFunc = func(_ string, argv []string) (engine.ExecResult, error) {
		if len(argv) > 0 && argv[0] == "nginx" {
			return engine.ExecResult{}, errors.New("container is not running")
		}
		return engine.ExecResult{ExitCode: 0}, nil
	}
	_, err := service.EnsureWorkspaceBridge(context.Background(), bridgeRequest(previewID, "project-a"))
	requireContractError(t, err, "workspace_bridge_reload_failed", 409)
}

func TestEnsureWorkspaceBridgeRejectsPreviewWithoutRoutes(t *testing.T) {
	service, fake, store, _ := newBridgeHarness(t)
	registerBridgeImage(fake)
	payload := validPayload()
	previewID := createBridgePreview(t, service, fake, payload)

	row, found, err := store.Get(context.Background(), previewID)
	if err != nil || !found {
		t.Fatalf("state read: found=%v err=%v", found, err)
	}
	row.Routes = append(row.Routes, state.Route{PathPrefix: "/ghost", Service: "ghost"})
	if err := store.Put(context.Background(), row); err != nil {
		t.Fatalf("state put: %v", err)
	}
	_, err = service.EnsureWorkspaceBridge(context.Background(), bridgeRequest(previewID, "project-a"))
	requireContractError(t, err, "workspace_bridge_route_invalid", 409)

	row.Routes = []state.Route{{PathPrefix: "/", Service: "web"}}
	row.Services = nil
	if err := store.Put(context.Background(), row); err != nil {
		t.Fatalf("state put: %v", err)
	}
	_, err = service.EnsureWorkspaceBridge(context.Background(), bridgeRequest(previewID, "project-a"))
	requireContractError(t, err, "workspace_bridge_contract_invalid", 409)
	if len(fake.BridgeSpecs()) != 0 {
		t.Fatal("invalid contract created a bridge")
	}
}

func TestEnsureWorkspaceBridgeRemovesContainerWhenUnhealthy(t *testing.T) {
	service, fake, _, root := newBridgeHarness(t)
	registerBridgeImage(fake)
	payload := validPayload()
	previewID := createBridgePreview(t, service, fake, payload)
	fake.ExecFunc = func(string, []string) (engine.ExecResult, error) {
		return engine.ExecResult{ExitCode: 1, Stderr: "connection refused"}, nil
	}

	_, err := service.EnsureWorkspaceBridge(context.Background(), bridgeRequest(previewID, "project-a"))
	requireContractError(t, err, "workspace_bridge_health_failed", 409)
	if _, found := fake.Container(bridgeTestName); found {
		t.Fatal("unhealthy bridge container was left behind")
	}
	if !contains(fake.Removed(), bridgeTestName) {
		t.Fatalf("unhealthy bridge was not removed: %v", fake.Removed())
	}
	if _, err := os.Stat(filepath.Join(root, bridgeTestName, "nginx.conf")); err != nil {
		t.Fatalf("rendered config must survive a failed start: %v", err)
	}
}

func TestEnsureWorkspaceBridgeRollsBackConfigWhenReloadFails(t *testing.T) {
	service, fake, store, root := newBridgeHarness(t)
	registerBridgeImage(fake)
	payload := validPayload()
	previewID := createBridgePreview(t, service, fake, payload)
	if _, err := service.EnsureWorkspaceBridge(context.Background(), bridgeRequest(previewID, "project-a")); err != nil {
		t.Fatalf("ensure: %v", err)
	}
	configPath := filepath.Join(root, bridgeTestName, "nginx.conf")
	before, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatalf("read config: %v", err)
	}

	row, found, err := store.Get(context.Background(), previewID)
	if err != nil || !found {
		t.Fatalf("state read: found=%v err=%v", found, err)
	}
	row.Routes = append(row.Routes, state.Route{PathPrefix: "/metrics", Service: "api"})
	if err := store.Put(context.Background(), row); err != nil {
		t.Fatalf("state put: %v", err)
	}

	fake.ExecFunc = func(_ string, argv []string) (engine.ExecResult, error) {
		if len(argv) > 0 && argv[0] == "nginx" {
			return engine.ExecResult{ExitCode: 1, Stderr: "nginx: [emerg] invalid"}, nil
		}
		return engine.ExecResult{ExitCode: 0, Stdout: `{"ok":true}`}, nil
	}
	_, err = service.EnsureWorkspaceBridge(context.Background(), bridgeRequest(previewID, "project-a"))
	requireContractError(t, err, "workspace_bridge_reload_failed", 409)

	after, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatalf("read config after rollback: %v", err)
	}
	if string(after) != string(before) {
		t.Fatalf("config was not rolled back:\nbefore:\n%s\nafter:\n%s", before, after)
	}
	mapping, err := os.ReadFile(filepath.Join(root, bridgeTestName, "preview.json"))
	if err != nil {
		t.Fatalf("read mapping: %v", err)
	}
	if !strings.Contains(string(mapping), previewID) {
		t.Fatalf("mapping lost the last good preview: %q", mapping)
	}

	// A later successful call persists the new routes.
	fake.ExecFunc = nil
	result, err := service.EnsureWorkspaceBridge(context.Background(), bridgeRequest(previewID, "project-a"))
	if err != nil {
		t.Fatalf("retry: %v", err)
	}
	if result["idempotent"] != true {
		t.Fatalf("retry after rollback must replay the same preview: %#v", result)
	}
	updated, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatalf("read updated config: %v", err)
	}
	if !strings.Contains(string(updated), "location = /metrics") {
		t.Fatalf("new routes were not rendered:\n%s", updated)
	}
}

func contains(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}
