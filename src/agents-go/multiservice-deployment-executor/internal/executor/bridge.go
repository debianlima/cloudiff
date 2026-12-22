package executor

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"cloudiff.local/agents/multiservice-deployment-executor/internal/contract"
	"cloudiff.local/agents/multiservice-deployment-executor/internal/jsonx"
)

// bridgeLocks serialises in-place nginx.conf reconciliation. The reference
// implementation uses fcntl.flock; a single executor process only needs a
// process-local lock, documented in CONTRACT.md (difference D5).
var bridgeLocks sync.Map

func bridgeLock(name string) *sync.Mutex {
	value, _ := bridgeLocks.LoadOrStore(name, &sync.Mutex{})
	return value.(*sync.Mutex)
}

func (e *Executor) bridgeStatus(ctx context.Context, deploymentID string) (contract.PublicationBridgeStatus, map[string]any, error) {
	row, ok := e.store.GetDeployment(deploymentID)
	if !ok {
		return contract.PublicationBridgeStatus{}, nil, contract.NotFound("deployment_not_found", "Deploy não encontrado.", nil)
	}
	services, err := DeploymentServices(row)
	if err != nil {
		return contract.PublicationBridgeStatus{}, nil, contract.InternalFailure()
	}
	status := contract.PublicationBridgeStatus{}
	for _, service := range services {
		port, _ := contract.AsInt(service["port"])
		status.Services = append(status.Services, contract.PublicationBridgeService{
			Service:       contract.PyStr(service["service"]),
			Port:          port,
			ContainerName: contract.PyStr(service["container_name"]),
		})
	}
	for _, raw := range deploymentRoutes(row) {
		route := obj(raw)
		status.Routes = append(status.Routes, contract.Route{
			PathPrefix:  contract.PyStr(route["pathPrefix"]),
			Service:     contract.PyStr(route["service"]),
			StripPrefix: contract.AsBool(route["stripPrefix"]),
		})
	}
	document := map[string]any{
		"project_slug": row.ProjectSlug,
		"environment":  row.Environment,
		"status":       row.Status,
	}
	return status, document, nil
}

// EnsurePublicationBridge mirrors ensure_publication_bridge().
func (e *Executor) EnsurePublicationBridge(ctx context.Context, payload map[string]any) (any, error) {
	allowed := []string{"project_slug", "deployment_id", "public_number", "stage", "number", "runtime_host"}
	for key := range payload {
		found := false
		for _, candidate := range allowed {
			if key == candidate {
				found = true
			}
		}
		if !found {
			return nil, contract.BadRequest("invalid_publication_bridge_request", "Pedido de bridge inválido.", nil)
		}
	}
	for _, key := range allowed[:5] {
		if _, ok := payload[key]; !ok {
			return nil, contract.BadRequest("invalid_publication_bridge_request", "Pedido de bridge inválido.", nil)
		}
	}
	slug := strings.ToLower(strings.TrimSpace(contract.PyStr(payload["project_slug"])))
	deploymentID := contract.PyStr(payload["deployment_id"])
	stage := strings.ToLower(strings.TrimSpace(contract.PyStr(payload["stage"])))
	publicNumber, _ := contract.AsInt(payload["public_number"])
	number, _ := contract.AsInt(payload["number"])
	runtimeHost := strings.ToLower(strings.TrimSpace(contract.PyStr(payload["runtime_host"])))
	if !contract.SlugPattern.MatchString(slug) || !contract.DeploymentPattern.MatchString(deploymentID) {
		return nil, contract.BadRequest("invalid_publication_bridge_request", "Pedido de bridge inválido.", nil)
	}
	if runtimeHost != "" && (stage != "publication" || runtimeHost != strconv.Itoa(publicNumber)+".cloudiff.duckdns.org") {
		return nil, contract.BadRequest("invalid_publication_runtime_host", "Host interno do bridge inválido.", nil)
	}
	status, document, err := e.bridgeStatus(ctx, deploymentID)
	if err != nil {
		return nil, err
	}
	expectedEnvironment := ""
	switch stage {
	case "homologation":
		expectedEnvironment = "homologation"
	case "publication":
		expectedEnvironment = "production"
	}
	if contract.PyStr(document["status"]) != "running" || contract.PyStr(document["project_slug"]) != slug || contract.PyStr(document["environment"]) != expectedEnvironment {
		return nil, contract.Conflict("publication_bridge_deployment_mismatch", "Deploy não corresponde ao estágio de publicação.", nil)
	}
	image, err := e.imageInspect(ctx, PublicationBridgeImageRef)
	if err != nil {
		return nil, err
	}
	if !imageMatchesDigest(image, PublicationBridgeImageID) {
		return nil, contract.Conflict("publication_bridge_image_mismatch", "Imagem do bridge diverge do digest homologado.", nil)
	}
	name, err := publicationBridgeName(publicNumber, stage, number)
	if err != nil {
		return nil, err
	}
	network := contract.NetworkName(deploymentID)
	root := filepath.Join(e.cfg.BridgeRoot, name)
	configPath := filepath.Join(root, "nginx.conf")
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, contract.InternalFailure()
	}
	desired, err := contract.RenderPublicationBridge(status, runtimeHost, slug, deploymentID)
	if err != nil {
		return nil, err
	}
	labels := jsonx.O(
		"org.cloudiff.publication-bridge", "true",
		"org.cloudiff.project", slug,
		"org.cloudiff.deployment", deploymentID,
		"org.cloudiff.public-number", strconv.Itoa(publicNumber),
		"org.cloudiff.stage", stage,
		"org.cloudiff.stage-number", strconv.Itoa(number),
		"org.cloudiff.runtime-host", runtimeHost,
	)
	existing, err := e.inspect(ctx, name)
	if err != nil {
		return nil, err
	}
	if len(existing) > 0 {
		row := existing[0]
		current := labelsOf(row)
		mismatch := false
		for _, field := range labels {
			if contract.PyStr(current[field.Key]) != contract.PyStr(field.Value) {
				mismatch = true
			}
		}
		if mismatch || contract.PyStr(row["Image"]) != contract.PyStr(image["Id"]) {
			return nil, contract.Conflict("publication_bridge_conflict", "Bridge existente diverge do deployment aprovado.", nil)
		}
		running := contract.AsBool(path(row, "State", "Running"))
		if _, err := e.reconcileBridgeConfig(name, configPath, desired, running); err != nil {
			return nil, err
		}
		if !running {
			if _, err := e.dockerChecked(ctx, 30*time.Second, "start", name); err != nil {
				return nil, err
			}
		}
		return jsonx.O(
			"ok", true,
			"bridge", name,
			"deployment_id", deploymentID,
			"public_number", publicNumber,
			"stage", stage,
			"number", number,
			"image_id", PublicationBridgeImageID,
			"published_ports", []any{},
			"read_only", true,
			"user", "101:101",
			"capabilities", []string{"NET_BIND_SERVICE"},
			"idempotent", true,
		), nil
	}
	if err := os.WriteFile(configPath, []byte(desired), 0o644); err != nil {
		return nil, contract.InternalFailure()
	}
	command := []string{"run", "-d", "--name", name, "--user", "101:101", "--read-only",
		"--tmpfs", "/tmp:rw,noexec,nosuid,size=32m,uid=101,gid=101,mode=1777",
		"--cap-drop", "ALL", "--cap-add", "NET_BIND_SERVICE",
		"--security-opt", "no-new-privileges",
		"--pids-limit", "128", "--memory", "128m", "--cpus", "0.25",
		"--restart", "unless-stopped", "--network", network,
	}
	for _, field := range labels {
		command = append(command, "--label", field.Key+"="+contract.PyStr(field.Value))
	}
	command = append(command, "--mount", "type=bind,src="+configPath+",dst=/etc/nginx/nginx.conf,readonly", PublicationBridgeImageRef)
	if _, err := e.dockerChecked(ctx, 60*time.Second, command...); err != nil {
		return nil, err
	}
	if _, err := e.dockerChecked(ctx, 30*time.Second, "network", "connect", "--alias", name, PublicationNetwork, name); err != nil {
		return nil, err
	}
	deadline := e.now().Add(30 * time.Second)
	healthy := false
	for e.now().Before(deadline) {
		probe := e.docker(ctx, 5*time.Second, "exec", name, "wget", "-qO-", "http://127.0.0.1/__cloudif_bridge_health")
		if probe.OK() && strings.Contains(probe.Stdout, `"ok":true`) {
			healthy = true
			break
		}
		e.sleep(500 * time.Millisecond)
	}
	if !healthy {
		e.docker(ctx, 30*time.Second, "rm", "-f", name)
		return nil, contract.Conflict("publication_bridge_health_failed", "Bridge de publicação não ficou saudável.", nil)
	}
	return jsonx.O(
		"ok", true,
		"bridge", name,
		"deployment_id", deploymentID,
		"public_number", publicNumber,
		"stage", stage,
		"number", number,
		"image_id", PublicationBridgeImageID,
		"published_ports", []any{},
		"read_only", true,
		"user", "101:101",
		"capabilities", []string{"NET_BIND_SERVICE"},
		"idempotent", false,
	), nil
}

func publicationBridgeName(publicNumber int, stage string, number int) (string, error) {
	if publicNumber < 1 || publicNumber > 999999999 || number < 1 || number > 999999 {
		return "", contract.BadRequest("invalid_publication_number", "Número de publicação inválido.", nil)
	}
	switch stage {
	case "homologation":
		return "cloudif-p" + strconv.Itoa(publicNumber) + "-d" + strconv.Itoa(number) + "-web", nil
	case "publication":
		return "cloudif-p" + strconv.Itoa(publicNumber) + "-p" + strconv.Itoa(number) + "-publication-web", nil
	default:
		return "", contract.BadRequest("invalid_publication_stage", "Estágio de publicação inválido.", nil)
	}
}

// reconcileBridgeConfig mirrors _reconcile_existing_bridge_config().
func (e *Executor) reconcileBridgeConfig(name, configPath, desired string, running bool) (bool, error) {
	lock := bridgeLock(name)
	lock.Lock()
	defer lock.Unlock()
	info, err := os.Lstat(configPath)
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return false, contract.Conflict("publication_bridge_config_missing", "Configuração existente não comprovada.", nil)
	}
	before, err := os.ReadFile(configPath)
	if err != nil {
		return false, contract.Conflict("publication_bridge_config_missing", "Configuração existente não comprovada.", nil)
	}
	if string(before) == desired {
		return false, nil
	}
	if !running {
		return false, contract.Conflict("publication_bridge_config_offline", "Reconciliação offline exige manutenção autorizada.", nil)
	}
	write := func(content string) error {
		file, err := os.OpenFile(configPath, os.O_WRONLY|os.O_TRUNC, 0o644)
		if err != nil {
			return err
		}
		if _, err := file.WriteString(content); err != nil {
			file.Close()
			return err
		}
		if err := file.Sync(); err != nil {
			file.Close()
			return err
		}
		return file.Close()
	}
	reload := func() error {
		if _, err := e.dockerChecked(context.Background(), 15*time.Second, "exec", name, "nginx", "-t"); err != nil {
			return err
		}
		_, err := e.dockerChecked(context.Background(), 15*time.Second, "exec", name, "nginx", "-s", "reload")
		return err
	}
	if err := write(desired); err != nil {
		return false, contract.InternalFailure()
	}
	if err := reload(); err != nil {
		_ = write(string(before))
		if reloadErr := reload(); reloadErr != nil {
			return false, contract.NewError(503, "publication_bridge_rollback_failed", "Rollback requer intervenção do operador.", nil)
		}
		return false, err
	}
	return true, nil
}

// previewBridgeConfigMount mirrors _preview_bridge_config_mount().
func previewBridgeConfigMount(row map[string]any, root string) (string, error) {
	matches := []map[string]any{}
	for _, raw := range arr(row["Mounts"]) {
		mount := obj(raw)
		if contract.PyStr(mount["Destination"]) == "/etc/nginx/nginx.conf" {
			matches = append(matches, mount)
		}
	}
	if len(matches) != 1 || contract.AsBool(matches[0]["RW"]) || contract.PyStr(matches[0]["Type"]) != "bind" {
		return "", contract.Conflict("source_preview_bridge_mount_invalid", "Mount da bridge não comprovado.", nil)
	}
	path := resolvePath(contract.PyStr(matches[0]["Source"]))
	parent := filepath.Dir(path)
	if parent != resolvePath(root) {
		return "", contract.Conflict("source_preview_bridge_mount_invalid", "Arquivo da bridge fora da raiz esperada.", nil)
	}
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return "", contract.Conflict("source_preview_bridge_mount_invalid", "Arquivo da bridge fora da raiz esperada.", nil)
	}
	return path, nil
}

// EnsureSourcePreviewBridge mirrors ensure_source_preview_bridge().
func (e *Executor) EnsureSourcePreviewBridge(ctx context.Context, payload map[string]any) (any, error) {
	if err := requireExactKeys(payload, []string{"project_slug", "public_number", "generation"}); err != nil {
		return nil, contract.BadRequest("invalid_source_preview_bridge_request", "Pedido de bridge W1 inválido.", nil)
	}
	slug := strings.ToLower(strings.TrimSpace(contract.PyStr(payload["project_slug"])))
	publicNumber, _ := contract.AsInt(payload["public_number"])
	generation, _ := contract.AsInt(payload["generation"])
	if !contract.SlugPattern.MatchString(slug) || publicNumber < 1 || publicNumber > 999999999 || generation < 1 || generation > 999999 {
		return nil, contract.BadRequest("invalid_source_preview_bridge_request", "Pedido de bridge W1 inválido.", nil)
	}
	sourceValue, err := e.ComposeSourceState(ctx, slug)
	if err != nil {
		return nil, err
	}
	source := sourceValue.(jsonx.Object)
	project, _, _, rows, err := e.composeSourceRows(ctx, slug)
	if err != nil {
		return nil, err
	}
	edgeService := objectString(source, "edge_service")
	edgePort := objectInt(source, "edge_port")
	var edgeRow map[string]any
	for _, row := range rows {
		if row.Service == edgeService {
			edgeRow = row.Row
			break
		}
	}
	if edgeRow == nil {
		return nil, contract.Conflict("compose_public_edge_missing", "Serviço público do Compose não foi localizado.", nil)
	}
	networks := obj(path(edgeRow, "NetworkSettings", "Networks"))
	projectNetworks := []string{}
	nonPublic := []string{}
	names := make([]string, 0, len(networks))
	for name := range networks {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if name == PublicationNetwork {
			continue
		}
		nonPublic = append(nonPublic, name)
		internalRows, err := e.jsonRows(e.docker(ctx, 30*time.Second, "network", "inspect", name))
		if err != nil {
			return nil, err
		}
		labels := map[string]any{}
		if len(internalRows) > 0 {
			labels = obj(internalRows[0]["Labels"])
		}
		if contract.PyStr(labels["com.docker.compose.project"]) == project {
			projectNetworks = append(projectNetworks, name)
		}
	}
	var sourceNetwork string
	switch {
	case len(projectNetworks) == 1:
		sourceNetwork = projectNetworks[0]
	case len(projectNetworks) == 0 && len(nonPublic) == 1:
		sourceNetwork = nonPublic[0]
	case len(nonPublic) == 0 && networks[PublicationNetwork] != nil:
		sourceNetwork = PublicationNetwork
	default:
		return nil, contract.Conflict("compose_source_network_ambiguous", "Não foi possível determinar uma única rede privada para o serviço web do Compose.", jsonx.O("networks", names))
	}
	image, err := e.imageInspect(ctx, PublicationBridgeImageRef)
	if err != nil {
		return nil, err
	}
	if !imageMatchesDigest(image, PublicationBridgeImageID) {
		return nil, contract.Conflict("publication_bridge_image_mismatch", "Imagem do bridge diverge do digest homologado.", nil)
	}
	name := "cloudif-p" + strconv.Itoa(publicNumber) + "-w" + strconv.Itoa(generation) + "-preview-web"
	root := filepath.Join(e.cfg.BridgeRoot, name)
	configPath := filepath.Join(root, "nginx.conf")
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, contract.InternalFailure()
	}
	edgeName := strings.TrimPrefix(contract.PyStr(edgeRow["Name"]), "/")
	desired, err := contract.RenderPublicationBridge(contract.PublicationBridgeStatus{
		Services: []contract.PublicationBridgeService{{Service: edgeService, Port: edgePort, ContainerName: edgeName}},
		Routes:   []contract.Route{{PathPrefix: "/", Service: edgeService}},
	}, "", "", "")
	if err != nil {
		return nil, err
	}
	labels := jsonx.O(
		"org.cloudiff.source-preview-bridge", "true",
		"org.cloudiff.project", slug,
		"org.cloudiff.public-number", strconv.Itoa(publicNumber),
		"org.cloudiff.stage", "preview",
		"org.cloudiff.stage-number", strconv.Itoa(generation),
		"org.cloudiff.source-digest", objectString(source, "source_digest"),
	)
	existing, err := e.inspect(ctx, name)
	if err != nil {
		return nil, err
	}
	legacy := false
	if len(existing) > 0 {
		row := existing[0]
		current := labelsOf(row)
		sameBridge := contract.PyStr(current["org.cloudiff.source-preview-bridge"]) == "true" && contract.PyStr(current["org.cloudiff.project"]) == slug
		legacy = contract.PyStr(current["cloudif.project"]) == slug &&
			contract.PyStr(current["cloudif.public-number"]) == strconv.Itoa(publicNumber) &&
			contract.PyStr(current["cloudif.stage"]) == "preview" &&
			contract.PyStr(current["cloudif.stage-number"]) == strconv.Itoa(generation)
		if sameBridge {
			matches := true
			for _, field := range labels {
				if contract.PyStr(current[field.Key]) != contract.PyStr(field.Value) {
					matches = false
				}
			}
			if matches && contract.AsBool(path(row, "State", "Running")) {
				mounted, err := previewBridgeConfigMount(row, root)
				if err != nil {
					return nil, err
				}
				if _, err := e.reconcileBridgeConfig(name, mounted, desired, true); err != nil {
					return nil, err
				}
				return jsonx.O(
					"ok", true,
					"bridge", name,
					"project_slug", slug,
					"public_number", publicNumber,
					"generation", generation,
					"source_digest", objectString(source, "source_digest"),
					"edge_service", edgeService,
					"edge_port", edgePort,
					"source_network", sourceNetwork,
					"idempotent", true,
					"migratedLegacyPreview", false,
					"secretValuesIncluded", false,
				), nil
			}
		}
		if !sameBridge && !legacy {
			return nil, contract.Conflict("source_preview_bridge_conflict", "O alias W1 já pertence a outro runtime.", nil)
		}
	}
	if err := os.WriteFile(configPath, []byte(desired), 0o644); err != nil {
		return nil, contract.InternalFailure()
	}
	candidate := name + "-candidate-" + firstEight(objectString(source, "source_digest"))
	e.docker(ctx, 30*time.Second, "rm", "-f", candidate)
	command := []string{"run", "-d", "--name", candidate, "--user", "101:101", "--read-only",
		"--tmpfs", "/tmp:rw,noexec,nosuid,size=32m,uid=101,gid=101,mode=1777",
		"--cap-drop", "ALL", "--cap-add", "NET_BIND_SERVICE",
		"--security-opt", "no-new-privileges",
		"--pids-limit", "128", "--memory", "128m", "--cpus", "0.25",
		"--restart", "unless-stopped", "--network", sourceNetwork,
	}
	for _, field := range labels {
		command = append(command, "--label", field.Key+"="+contract.PyStr(field.Value))
	}
	command = append(command, "--mount", "type=bind,src="+configPath+",dst=/etc/nginx/nginx.conf,readonly", PublicationBridgeImageRef)
	if _, err := e.dockerChecked(ctx, 60*time.Second, command...); err != nil {
		return nil, err
	}
	deadline := e.now().Add(45 * time.Second)
	healthy := false
	for e.now().Before(deadline) {
		health := e.docker(ctx, 5*time.Second, "exec", candidate, "wget", "-qO-", "http://127.0.0.1/__cloudif_bridge_health")
		upstream := e.docker(ctx, 8*time.Second, "exec", candidate, "wget", "-qO-", "--timeout=5", "http://"+edgeName+":"+strconv.Itoa(edgePort)+"/")
		if health.OK() && strings.Contains(health.Stdout, `"ok":true`) && upstream.OK() {
			healthy = true
			break
		}
		e.sleep(500 * time.Millisecond)
	}
	if !healthy {
		e.docker(ctx, 30*time.Second, "rm", "-f", candidate)
		return nil, contract.Conflict("source_preview_bridge_health_failed", "Bridge W1 não conseguiu alcançar o serviço web do Compose.", nil)
	}
	backup := ""
	migrated := len(existing) > 0
	if migrated {
		backup = name + "-rollback-" + randomHex(4)
		e.docker(ctx, 30*time.Second, "stop", name)
		if _, err := e.dockerChecked(ctx, 30*time.Second, "rename", name, backup); err != nil {
			return nil, err
		}
	}
	if _, err := e.dockerChecked(ctx, 30*time.Second, "rename", candidate, name); err != nil {
		return nil, err
	}
	if sourceNetwork == PublicationNetwork {
		e.docker(ctx, 30*time.Second, "network", "disconnect", "-f", PublicationNetwork, name)
	}
	if _, err := e.dockerChecked(ctx, 30*time.Second, "network", "connect", "--alias", name, PublicationNetwork, name); err != nil {
		if backup != "" {
			e.docker(ctx, 30*time.Second, "rm", "-f", name)
			e.docker(ctx, 30*time.Second, "rename", backup, name)
			e.docker(ctx, 30*time.Second, "start", name)
		}
		return nil, err
	}
	health := e.docker(ctx, 8*time.Second, "exec", name, "wget", "-qO-", "http://127.0.0.1/__cloudif_bridge_health")
	if !health.OK() || !strings.Contains(health.Stdout, `"ok":true`) {
		e.docker(ctx, 30*time.Second, "rm", "-f", name)
		e.docker(ctx, 30*time.Second, "rm", "-f", candidate)
		if backup != "" {
			e.docker(ctx, 30*time.Second, "rename", backup, name)
			e.docker(ctx, 30*time.Second, "start", name)
		}
		return nil, contract.Conflict("source_preview_bridge_health_failed", "Bridge W1 não ficou saudável após ativação.", nil)
	}
	if backup != "" {
		e.docker(ctx, 30*time.Second, "rm", "-f", backup)
	}
	return jsonx.O(
		"ok", true,
		"bridge", name,
		"project_slug", slug,
		"public_number", publicNumber,
		"generation", generation,
		"source_digest", objectString(source, "source_digest"),
		"edge_service", edgeService,
		"edge_port", edgePort,
		"source_network", sourceNetwork,
		"idempotent", false,
		"migratedLegacyPreview", legacy,
		"replacedPreviousBridge", migrated && !legacy,
		"secretValuesIncluded", false,
	), nil
}

// ActivatePublicationBridge mirrors activate_publication_bridge().
func (e *Executor) ActivatePublicationBridge(ctx context.Context, payload map[string]any) (any, error) {
	if err := requireExactKeys(payload, []string{"project_slug", "public_number", "publication_number"}); err != nil {
		return nil, contract.BadRequest("invalid_publication_activation_request", "Pedido de ativação inválido.", nil)
	}
	slug := strings.ToLower(strings.TrimSpace(contract.PyStr(payload["project_slug"])))
	publicNumber, _ := contract.AsInt(payload["public_number"])
	number, _ := contract.AsInt(payload["publication_number"])
	target, err := publicationBridgeName(publicNumber, "publication", number)
	if err != nil {
		return nil, err
	}
	alias := "cloudif-p" + strconv.Itoa(publicNumber) + "-active-web"
	if !contract.SlugPattern.MatchString(slug) {
		return nil, contract.BadRequest("invalid_project_slug", "Projeto inválido.", nil)
	}
	rows, err := e.inspect(ctx, target)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, contract.NotFound("publication_bridge_not_found", "Bridge de publicação não encontrado.", nil)
	}
	labels := labelsOf(rows[0])
	if contract.PyStr(labels["org.cloudiff.publication-bridge"]) != "true" || contract.PyStr(labels["org.cloudiff.project"]) != slug {
		return nil, contract.Conflict("publication_bridge_mismatch", "Bridge não pertence ao projeto.", nil)
	}
	holderNames := func() []string {
		networkRows, err := e.jsonRows(e.docker(ctx, 30*time.Second, "network", "inspect", PublicationNetwork))
		if err != nil || len(networkRows) == 0 {
			return nil
		}
		members := obj(networkRows[0]["Containers"])
		names := []string{}
		for _, raw := range members {
			name := contract.PyStr(obj(raw)["Name"])
			if name != "" {
				names = append(names, name)
			}
		}
		sort.Strings(names)
		return names
	}
	holders := []string{}
	for _, name := range holderNames() {
		inspected, err := e.inspect(ctx, name)
		if err != nil || len(inspected) == 0 {
			continue
		}
		networks := obj(path(inspected[0], "NetworkSettings", "Networks"))
		entry := obj(networks[PublicationNetwork])
		aliases := []string{}
		for _, raw := range arr(entry["Aliases"]) {
			aliases = append(aliases, contract.PyStr(raw))
		}
		hasAlias := false
		for _, value := range aliases {
			if value == alias {
				hasAlias = true
			}
		}
		if !hasAlias && name != target {
			continue
		}
		holders = append(holders, name)
		preserved := []string{}
		for _, value := range aliases {
			if value == alias {
				continue
			}
			if ok, _ := regexp.MatchString(`^[a-f0-9]{12,64}$`, value); ok {
				continue
			}
			found := false
			for _, existing := range preserved {
				if existing == value {
					found = true
				}
			}
			if !found {
				preserved = append(preserved, value)
			}
		}
		hasName := false
		for _, value := range preserved {
			if value == name {
				hasName = true
			}
		}
		if !hasName {
			preserved = append([]string{name}, preserved...)
		}
		e.docker(ctx, 30*time.Second, "network", "disconnect", "-f", PublicationNetwork, name)
		args := []string{"network", "connect"}
		for _, value := range preserved {
			args = append(args, "--alias", value)
		}
		if name == target {
			args = append(args, "--alias", alias)
		}
		args = append(args, PublicationNetwork, name)
		if _, err := e.dockerChecked(ctx, 30*time.Second, args...); err != nil {
			return nil, err
		}
	}
	inspectedTarget, err := e.inspect(ctx, target)
	if err != nil || len(inspectedTarget) == 0 {
		return nil, contract.BadGateway("publication_activation_alias_missing", "Alias estável não foi aplicado ao bridge canônico.", nil)
	}
	targetAliases := []string{}
	for _, raw := range arr(path(inspectedTarget[0], "NetworkSettings", "Networks", PublicationNetwork, "Aliases")) {
		targetAliases = append(targetAliases, contract.PyStr(raw))
	}
	hasAlias := false
	for _, value := range targetAliases {
		if value == alias {
			hasAlias = true
		}
	}
	if !hasAlias {
		return nil, contract.BadGateway("publication_activation_alias_missing", "Alias estável não foi aplicado ao bridge canônico.", nil)
	}
	duplicates := []string{}
	for _, name := range holderNames() {
		inspected, err := e.inspect(ctx, name)
		if err != nil || len(inspected) == 0 {
			continue
		}
		entry := obj(path(inspected[0], "NetworkSettings", "Networks", PublicationNetwork))
		for _, raw := range arr(entry["Aliases"]) {
			if contract.PyStr(raw) == alias {
				duplicates = append(duplicates, name)
				break
			}
		}
	}
	sort.Strings(duplicates)
	if len(duplicates) != 1 || duplicates[0] != target {
		return nil, contract.BadGateway("publication_activation_alias_conflict", "Alias estável permaneceu associado a mais de um runtime.", jsonx.O("holders", duplicates))
	}
	previous := []string{}
	for _, name := range holders {
		if name != target {
			previous = append(previous, name)
		}
	}
	return jsonx.O(
		"ok", true,
		"project_slug", slug,
		"public_number", publicNumber,
		"publication_number", number,
		"bridge", target,
		"active_alias", alias,
		"previous_alias_holders", previous,
		"secretValuesIncluded", false,
	), nil
}

// DeactivatePublicationBridges mirrors deactivate_publication_bridges().
func (e *Executor) DeactivatePublicationBridges(ctx context.Context, payload map[string]any) (any, error) {
	if err := requireExactKeys(payload, []string{"project_slug", "deployment_id", "stage"}); err != nil {
		return nil, contract.BadRequest("invalid_bridge_deactivation_request", "Pedido de desativação de bridge inválido.", nil)
	}
	slug := contract.PyStr(payload["project_slug"])
	deploymentID := contract.PyStr(payload["deployment_id"])
	stage := contract.PyStr(payload["stage"])
	if !contract.SlugPattern.MatchString(slug) || !contract.DeploymentPattern.MatchString(deploymentID) || (stage != "homologation" && stage != "publication") {
		return nil, contract.BadRequest("invalid_bridge_deactivation_request", "Identidade do bridge inválida.", nil)
	}
	names := splitLines(e.docker(ctx, 60*time.Second, "ps", "-a",
		"--filter", "label=org.cloudiff.publication-bridge=true",
		"--filter", "label=org.cloudiff.project="+slug,
		"--filter", "label=org.cloudiff.deployment="+deploymentID,
		"--filter", "label=org.cloudiff.stage="+stage,
		"--format", "{{.Names}}").Stdout)
	stopped := []string{}
	for _, name := range names {
		if e.docker(ctx, 30*time.Second, "stop", name).OK() {
			stopped = append(stopped, name)
		}
	}
	sort.Strings(stopped)
	return jsonx.O(
		"ok", true,
		"project_slug", slug,
		"deployment_id", deploymentID,
		"stage", stage,
		"bridgesStopped", stopped,
		"containersRecreated", false,
		"secretValuesIncluded", false,
	), nil
}

func firstEight(value string) string {
	if len(value) <= 8 {
		return value
	}
	return value[:8]
}
