package preview

// Public workspace bridge (POST /v1/workspace-bridges), ported from the u47
// host release: ensure_workspace_bridge, _workspace_bridge_config,
// _write_workspace_bridge_config and workspace_bridge_name.
//
// A bridge is a fixed nginx container that publishes nothing, joins the
// publications network and the preview internal network and proxies the stored
// preview routes from a rendered nginx.conf. The image digest is pinned and the
// container flags, labels and hardening are the u47 ones, so a bridge created
// by this build is indistinguishable from one created by the Python executor.
// Replaying the call rewrites the config and reloads nginx instead of
// recreating the container.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"cloudiff.local/agents/multiservice-preview-executor/internal/contract"
	"cloudiff.local/agents/multiservice-preview-executor/internal/engine"
	"cloudiff.local/agents/multiservice-preview-executor/internal/state"
)

const (
	// WorkspaceBridgeImageDigest is the approved bridge image ID.
	WorkspaceBridgeImageDigest = "sha256:65645c7bb6a0661892a8b03b89d0743208a18dd2f3f17a54ef4b76fb8e2f2a10"
	// WorkspaceBridgeImageRef is the approved bridge image reference.
	WorkspaceBridgeImageRef = "nginx@" + WorkspaceBridgeImageDigest
	// PublicationNetwork is the public ingress network shared by the bridges.
	PublicationNetwork = "cloudif-publications"

	// DefaultWorkspaceBridgeRoot is the legacy bridge root on the host
	// (CLOUDIF_PREVIEW_WORKSPACE_BRIDGE_DIR).
	DefaultWorkspaceBridgeRoot = "/var/lib/cloudif/multiservice-preview-executor/workspace-bridges"

	workspaceBridgeUser        = "101:101"
	workspaceBridgeHealthPath  = "/__cloudif_bridge_health"
	workspaceBridgeConfigName  = "nginx.conf"
	workspaceBridgeMappingName = "preview.json"

	workspaceBridgePidsLimit   = 128
	workspaceBridgeMemoryBytes = 128 << 20
	workspaceBridgeNanoCPUs    = 250_000_000
	workspaceBridgeRestart     = "unless-stopped"

	bridgeRunTimeout    = 60 * time.Second
	bridgeExecTimeout   = 15 * time.Second
	bridgeHealthExec    = 5 * time.Second
	maxPublicNumber     = 999999999
	maxWorkspaceNumber  = 999999
	defaultBridgeHealth = 30 * time.Second
	defaultBridgePoll   = 500 * time.Millisecond
)

// errWorkspaceBridgeUnhealthy means the bridge container started but nginx did
// not answer the internal health endpoint before the deadline.
var errWorkspaceBridgeUnhealthy = errors.New("preview: workspace bridge unhealthy")

// workspaceBridgeFields is the exact payload key set of the route. The u47
// handler compares the payload keys with set equality, so an extra key is a
// refusal, never an ignored field.
var workspaceBridgeFields = []string{"preview_id", "project_slug", "public_number", "workspace_number"}

// WorkspaceBridgeRequest is a normalized POST /v1/workspace-bridges payload.
type WorkspaceBridgeRequest struct {
	ProjectSlug     string
	PreviewID       string
	PublicNumber    int
	WorkspaceNumber int
}

// NormalizeWorkspaceBridgeRequest validates the bridge payload. Numbers accept
// JSON integers and numeric strings; the slug is trimmed and lowercased the way
// Python's str(...).strip().lower() did. A non-numeric number is the documented
// 400 here, where the reference raised an uncaught ValueError (500).
func NormalizeWorkspaceBridgeRequest(payload any) (*WorkspaceBridgeRequest, *contract.Error) {
	object, ok := payload.(map[string]any)
	invalid := contract.BadRequest("invalid_workspace_bridge_request", "Pedido de bridge de Preview inválido.")
	if !ok || len(object) != len(workspaceBridgeFields) {
		return nil, invalid
	}
	for _, field := range workspaceBridgeFields {
		if _, present := object[field]; !present {
			return nil, invalid
		}
	}
	slug := strings.ToLower(strings.TrimSpace(stringField(object, "project_slug")))
	previewID := stringField(object, "preview_id")
	if !contract.ProjectSlug.MatchString(slug) || !contract.PreviewID.MatchString(previewID) {
		return nil, invalid
	}
	publicNumber, publicOK := intField(object, "public_number")
	workspaceNumber, workspaceOK := intField(object, "workspace_number")
	if !publicOK || !workspaceOK {
		return nil, invalid
	}
	if _, contractErr := WorkspaceBridgeName(publicNumber, workspaceNumber); contractErr != nil {
		return nil, contractErr
	}
	return &WorkspaceBridgeRequest{
		ProjectSlug:     slug,
		PreviewID:       previewID,
		PublicNumber:    publicNumber,
		WorkspaceNumber: workspaceNumber,
	}, nil
}

// WorkspaceBridgeName is the deterministic container name of a public bridge.
func WorkspaceBridgeName(publicNumber, workspaceNumber int) (string, *contract.Error) {
	if publicNumber < 1 || publicNumber > maxPublicNumber || workspaceNumber < 1 || workspaceNumber > maxWorkspaceNumber {
		return "", contract.BadRequest("invalid_workspace_bridge_number", "Número público ou workspace inválido.")
	}
	return fmt.Sprintf("cloudif-p%d-w%d-preview-web", publicNumber, workspaceNumber), nil
}

// RenderWorkspaceBridgeConfig renders the nginx.conf of one bridge. It is the
// literal port of _workspace_bridge_config for the routes this contract can
// store: pathPrefix, service and stripPrefix. The u47 upstreamPrefix branch is
// unreachable because the frozen preview contract (CONTRACT.md §3.2) does not
// persist upstreamPrefix; add it here when that changes.
func RenderWorkspaceBridgeConfig(services []state.Service, routes []state.Route) (string, *contract.Error) {
	if len(services) == 0 || len(routes) == 0 {
		return "", contract.Conflict("workspace_bridge_contract_invalid", "Preview sem serviços ou rotas para o bridge.", nil)
	}
	byName := make(map[string]state.Service, len(services))
	for _, service := range services {
		byName[service.Service] = service
	}
	lines := []string{
		"pid /tmp/nginx.pid;",
		"worker_processes 1;",
		"events { worker_connections 256; }",
		"http {",
		"  access_log off;",
		"  error_log /dev/stderr warn;",
		"  client_body_temp_path /tmp/client_temp;",
		"  proxy_temp_path /tmp/proxy_temp;",
		"  fastcgi_temp_path /tmp/fastcgi_temp;",
		"  uwsgi_temp_path /tmp/uwsgi_temp;",
		"  scgi_temp_path /tmp/scgi_temp;",
		"  client_max_body_size 16m;",
		"  server {",
		"    listen 80;",
		`    location = /__cloudif_bridge_health { default_type application/json; return 200 '{"ok":true,"service":"cloudif-preview-workspace-bridge"}'; }`,
	}
	common := []string{
		"      proxy_http_version 1.1;",
		"      proxy_set_header Host $host;",
		"      proxy_set_header X-Real-IP $remote_addr;",
		"      proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;",
		"      proxy_set_header X-Forwarded-Proto $http_x_forwarded_proto;",
		"      proxy_set_header Upgrade $http_upgrade;",
		`      proxy_set_header Connection "upgrade";`,
	}
	ordered := append([]state.Route(nil), routes...)
	sort.SliceStable(ordered, func(i, j int) bool {
		return len(ordered[i].PathPrefix) > len(ordered[j].PathPrefix)
	})
	for _, route := range ordered {
		prefix := route.PathPrefix
		service, known := byName[route.Service]
		container := service.ContainerName
		port := service.Port
		if !strings.HasPrefix(prefix, "/") || !known || container == "" || port < 1 {
			return "", contract.Conflict("workspace_bridge_route_invalid", "Rota de Preview inválida para o bridge.", nil)
		}
		target := fmt.Sprintf("http://%s:%d", container, port)
		if prefix == "/" {
			lines = append(lines, "    location / {")
			lines = append(lines, common...)
			lines = append(lines, "      proxy_pass "+target+";")
			lines = append(lines, "    }")
			continue
		}
		exact := strings.TrimRight(prefix, "/")
		proxyPass := target
		if route.StripPrefix {
			proxyPass = target + "/"
		}
		lines = append(lines, "    location = "+exact+" {")
		lines = append(lines, common...)
		lines = append(lines, "      proxy_pass "+proxyPass+";")
		lines = append(lines, "    }")
		lines = append(lines, "    location ^~ "+exact+"/ {")
		lines = append(lines, common...)
		lines = append(lines, "      proxy_pass "+proxyPass+";")
		lines = append(lines, "    }")
	}
	lines = append(lines, "  }", "}")
	return strings.Join(lines, "\n") + "\n", nil
}

// EnsureWorkspaceBridge creates or updates the public bridge of a running
// preview. It answers the 201 body of the u47 route on both paths; idempotent is
// true only when the stored preview.json already pointed at this preview.
func (s *Service) EnsureWorkspaceBridge(ctx context.Context, payload any) (map[string]any, error) {
	request, contractErr := NormalizeWorkspaceBridgeRequest(payload)
	if contractErr != nil {
		return nil, contractErr
	}
	row, err := s.statusRow(ctx, request.PreviewID)
	if err != nil {
		return nil, err
	}
	if row.Status != statusRunning || row.ProjectSlug != request.ProjectSlug {
		return nil, contract.Conflict("workspace_bridge_preview_mismatch", "O Preview não corresponde ao projeto ou não está ativo.", nil)
	}

	imageCtx, cancelImage := context.WithTimeout(ctx, imageInspectTimeout)
	image, err := s.engine.InspectImage(imageCtx, WorkspaceBridgeImageRef)
	cancelImage()
	if err != nil {
		// u47 `docker image inspect` fails with docker_operation_failed (502),
		// so a missing bridge image is a 502 here too. The 404 image_not_found
		// code belongs to the build-image contract of POST /v1/previews.
		return nil, s.dockerFailure([]string{"image", "inspect", WorkspaceBridgeImageRef}, err)
	}
	if !workspaceBridgeImageApproved(image) {
		return nil, contract.Conflict("workspace_bridge_image_mismatch", "Imagem do bridge diverge do digest homologado.", nil)
	}

	name, contractErr := WorkspaceBridgeName(request.PublicNumber, request.WorkspaceNumber)
	if contractErr != nil {
		return nil, contractErr
	}
	config, contractErr := RenderWorkspaceBridgeConfig(row.Services, row.Routes)
	if contractErr != nil {
		return nil, contractErr
	}

	network := NetworkName(request.PreviewID)
	root := filepath.Join(s.bridgeRoot, name)
	configPath := filepath.Join(root, workspaceBridgeConfigName)
	mappingPath := filepath.Join(root, workspaceBridgeMappingName)
	labels := map[string]string{
		"org.cloudiff.preview-workspace-bridge": "true",
		"org.cloudiff.project":                  request.ProjectSlug,
		"org.cloudiff.public-number":            strconv.Itoa(request.PublicNumber),
		"org.cloudiff.workspace-number":         strconv.Itoa(request.WorkspaceNumber),
	}

	inspectCtx, cancelInspect := context.WithTimeout(ctx, containerInspectTimeout)
	existing, inspectErr := s.engine.InspectContainerState(inspectCtx, name)
	cancelInspect()
	switch {
	case inspectErr == nil:
		return s.updateWorkspaceBridge(ctx, request, name, network, configPath, mappingPath, config, labels, existing)
	case errors.Is(inspectErr, engine.ErrNotFound):
		return s.createWorkspaceBridge(ctx, request, name, network, configPath, mappingPath, config, labels)
	default:
		return nil, s.dockerFailure([]string{"inspect", name}, inspectErr)
	}
}

func (s *Service) updateWorkspaceBridge(ctx context.Context, request *WorkspaceBridgeRequest, name, network, configPath, mappingPath, config string, labels map[string]string, existing engine.ContainerInfo) (map[string]any, error) {
	conflict := contract.Conflict("workspace_bridge_conflict", "O nome W já pertence a runtime incompatível.", nil)
	if existing.Image != WorkspaceBridgeImageDigest {
		return nil, conflict
	}
	for key, want := range labels {
		if existing.Labels[key] != want {
			return nil, conflict
		}
	}
	previous := readWorkspaceBridgeMapping(mappingPath)
	connected := containsString(existing.Networks, network)
	if !connected {
		connectCtx, cancelConnect := context.WithTimeout(ctx, containerInspectTimeout)
		err := s.engine.ConnectNetwork(connectCtx, network, name)
		cancelConnect()
		if err != nil {
			return nil, s.dockerFailure([]string{"network", "connect", network}, err)
		}
	}
	oldConfig, readErr := os.ReadFile(configPath)
	if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
		s.rollbackWorkspaceBridgeConnect(ctx, name, network, connected)
		return nil, fmt.Errorf("preview: read workspace bridge config: %w", readErr)
	}
	if err := writeWorkspaceBridgeFile(configPath, config); err != nil {
		s.rollbackWorkspaceBridgeConnect(ctx, name, network, connected)
		return nil, fmt.Errorf("preview: write workspace bridge config: %w", err)
	}
	reloadCtx, cancelReload := context.WithTimeout(ctx, bridgeExecTimeout)
	reload, reloadErr := s.engine.ExecContainer(reloadCtx, name, []string{"nginx", "-s", "reload"})
	cancelReload()
	if reloadErr != nil || reload.ExitCode != 0 {
		// Restore the previous config before reporting, so a refused reload
		// leaves the W serving what it served before the call. u47 used
		// `docker exec` with check=False and mapped every non-zero result —
		// daemon error or nginx refusal alike — to workspace_bridge_reload_failed.
		s.restoreWorkspaceBridgeConfig(ctx, name, configPath, string(oldConfig))
		s.rollbackWorkspaceBridgeConnect(ctx, name, network, connected)
		if reloadErr != nil {
			s.logger.Warn("workspace bridge reload exec failed", "bridge", name, "error", reloadErr)
		}
		return nil, contract.Conflict("workspace_bridge_reload_failed", "O bridge W não aceitou a nova configuração.", nil)
	}
	for _, attached := range existing.Networks {
		if attached == PublicationNetwork || attached == network || !strings.HasPrefix(attached, "cloudif-pv-") {
			continue
		}
		disconnectCtx, cancelDisconnect := context.WithTimeout(ctx, containerInspectTimeout)
		err := s.engine.DisconnectNetwork(disconnectCtx, attached, name)
		cancelDisconnect()
		if err != nil {
			s.logger.Warn("workspace bridge stale network disconnect failed", "bridge", name, "network", attached, "error", err)
		}
	}
	if err := writeWorkspaceBridgeMapping(mappingPath, request.PreviewID); err != nil {
		return nil, fmt.Errorf("preview: write workspace bridge mapping: %w", err)
	}
	return workspaceBridgeResponse(name, request, previous, previous == request.PreviewID), nil
}

func (s *Service) createWorkspaceBridge(ctx context.Context, request *WorkspaceBridgeRequest, name, network, configPath, mappingPath, config string, labels map[string]string) (map[string]any, error) {
	if err := writeWorkspaceBridgeFile(configPath, config); err != nil {
		return nil, fmt.Errorf("preview: write workspace bridge config: %w", err)
	}
	spec := engine.BridgeContainerSpec{
		Name:         name,
		ImageRef:     WorkspaceBridgeImageRef,
		User:         workspaceBridgeUser,
		Network:      PublicationNetwork,
		NetworkAlias: name,
		Labels:       labels,
		Mounts: []engine.VolumeMount{{
			Source:   configPath,
			Target:   "/etc/nginx/nginx.conf",
			ReadOnly: true,
		}},
		Tmpfs: map[string]string{
			"/tmp": "rw,noexec,nosuid,size=32m,uid=101,gid=101,mode=1777",
		},
		CapDrop:       []string{"ALL"},
		CapAdd:        []string{"NET_BIND_SERVICE"},
		PidsLimit:     workspaceBridgePidsLimit,
		MemoryBytes:   workspaceBridgeMemoryBytes,
		NanoCPUs:      workspaceBridgeNanoCPUs,
		RestartPolicy: workspaceBridgeRestart,
	}
	runCtx, cancelRun := context.WithTimeout(ctx, bridgeRunTimeout)
	_, err := s.engine.RunBridgeContainer(runCtx, spec)
	cancelRun()
	if err != nil {
		return nil, s.dockerFailure([]string{"run", "-d", "--name"}, err)
	}
	connectCtx, cancelConnect := context.WithTimeout(ctx, containerInspectTimeout)
	err = s.engine.ConnectNetwork(connectCtx, network, name)
	cancelConnect()
	if err != nil {
		s.removeWorkspaceBridge(ctx, name)
		return nil, s.dockerFailure([]string{"network", "connect", network}, err)
	}
	if err := s.waitWorkspaceBridgeHealthy(ctx, name); err != nil {
		s.removeWorkspaceBridge(ctx, name)
		if errors.Is(err, errWorkspaceBridgeUnhealthy) {
			return nil, contract.Conflict("workspace_bridge_health_failed", "Bridge W não ficou saudável.", nil)
		}
		return nil, fmt.Errorf("preview: workspace bridge health: %w", err)
	}
	if err := writeWorkspaceBridgeMapping(mappingPath, request.PreviewID); err != nil {
		return nil, fmt.Errorf("preview: write workspace bridge mapping: %w", err)
	}
	return workspaceBridgeResponse(name, request, "", false), nil
}

func (s *Service) waitWorkspaceBridgeHealthy(ctx context.Context, name string) error {
	deadline := time.Now().Add(s.bridgeHealthTimeout)
	for {
		execCtx, cancelExec := context.WithTimeout(ctx, bridgeHealthExec)
		result, err := s.engine.ExecContainer(execCtx, name, []string{"wget", "-qO-", "http://127.0.0.1" + workspaceBridgeHealthPath})
		cancelExec()
		if err == nil && result.ExitCode == 0 && strings.Contains(result.Stdout, `"ok":true`) {
			return nil
		}
		if !time.Now().Before(deadline) {
			return errWorkspaceBridgeUnhealthy
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(s.bridgeHealthInterval):
		}
	}
}

func (s *Service) restoreWorkspaceBridgeConfig(ctx context.Context, name, configPath, previous string) {
	if previous == "" {
		return
	}
	if err := writeWorkspaceBridgeFile(configPath, previous); err != nil {
		s.logger.Error("workspace bridge config rollback failed", "bridge", name, "error", err)
		return
	}
	reloadCtx, cancelReload := context.WithTimeout(context.WithoutCancel(ctx), bridgeExecTimeout)
	defer cancelReload()
	if _, err := s.engine.ExecContainer(reloadCtx, name, []string{"nginx", "-s", "reload"}); err != nil {
		s.logger.Warn("workspace bridge rollback reload failed", "bridge", name, "error", err)
	}
}

// rollbackWorkspaceBridgeConnect detaches the preview network only when this
// call attached it; an already attached bridge keeps its network on failure.
func (s *Service) rollbackWorkspaceBridgeConnect(ctx context.Context, name, network string, wasConnected bool) {
	if wasConnected {
		return
	}
	disconnectCtx, cancelDisconnect := context.WithTimeout(context.WithoutCancel(ctx), containerInspectTimeout)
	defer cancelDisconnect()
	if err := s.engine.DisconnectNetwork(disconnectCtx, network, name); err != nil {
		s.logger.Warn("workspace bridge network rollback failed", "bridge", name, "network", network, "error", err)
	}
}

// removeWorkspaceBridge is the u47 `docker rm -f` of the failure path.
func (s *Service) removeWorkspaceBridge(ctx context.Context, name string) {
	removeCtx, cancelRemove := context.WithTimeout(context.WithoutCancel(ctx), removeTimeout)
	defer cancelRemove()
	if err := s.engine.RemoveContainer(removeCtx, name); err != nil {
		s.logger.Warn("workspace bridge cleanup failed", "bridge", name, "error", err)
	}
}

func workspaceBridgeResponse(name string, request *WorkspaceBridgeRequest, previous string, idempotent bool) map[string]any {
	return map[string]any{
		"ok":                   true,
		"bridge":               name,
		"preview_id":           request.PreviewID,
		"previous_preview_id":  previous,
		"project_slug":         request.ProjectSlug,
		"public_number":        request.PublicNumber,
		"workspace_number":     request.WorkspaceNumber,
		"published_ports":      []any{},
		"read_only":            true,
		"user":                 workspaceBridgeUser,
		"capabilities":         []string{"NET_BIND_SERVICE"},
		"idempotent":           idempotent,
		"secretValuesIncluded": false,
	}
}

// workspaceBridgeImageApproved accepts the approved digest either as the local
// image ID (a pulled digest reference) or through RepoDigests (an image that
// was retagged or rebuilt locally keeps another ID but the same repo digest).
func workspaceBridgeImageApproved(info engine.ImageInfo) bool {
	if info.ID == WorkspaceBridgeImageDigest {
		return true
	}
	for _, digest := range info.RepoDigests {
		if digest == WorkspaceBridgeImageRef || digest == WorkspaceBridgeImageDigest {
			return true
		}
		if index := strings.LastIndex(digest, "@"); index >= 0 && digest[index+1:] == WorkspaceBridgeImageDigest {
			return true
		}
	}
	return false
}

// writeWorkspaceBridgeFile mirrors _write_workspace_bridge_config: an existing
// file is rewritten in place, a new one is written to <name>.tmp (mode 0644) and
// renamed into place.
func writeWorkspaceBridgeFile(path, content string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if _, err := os.Stat(path); err == nil {
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			return err
		}
		return os.Chmod(path, 0o644)
	}
	tmp := strings.TrimSuffix(path, filepath.Ext(path)) + ".tmp"
	if err := os.WriteFile(tmp, []byte(content), 0o644); err != nil {
		return err
	}
	if err := os.Chmod(tmp, 0o644); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func writeWorkspaceBridgeMapping(path, previewID string) error {
	raw, err := json.Marshal(struct {
		PreviewID string `json:"preview_id"`
	}{PreviewID: previewID})
	if err != nil {
		return err
	}
	return writeWorkspaceBridgeFile(path, string(raw)+"\n")
}

// readWorkspaceBridgeMapping returns the previous preview_id, or "" when the
// mapping is missing or unreadable (the u47 handler swallowed every error).
func readWorkspaceBridgeMapping(path string) string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	var payload struct {
		PreviewID string `json:"preview_id"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return ""
	}
	return payload.PreviewID
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}
