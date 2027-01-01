package executor

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"cloudiff.local/agents/multiservice-deployment-executor/internal/contract"
	"cloudiff.local/agents/multiservice-deployment-executor/internal/jsonx"
	"cloudiff.local/agents/multiservice-deployment-executor/internal/state"
)

var deployComposeRequired = []string{
	"deployment_id", "project_slug", "environment", "deployment_plan_digest",
	"config_revision", "config_digest", "toolchain_digest", "routes",
	"variables", "variables_digest",
}

// DeployComposeSnapshot mirrors deploy_compose_snapshot().
func (e *Executor) DeployComposeSnapshot(ctx context.Context, payload map[string]any) (result any, err error) {
	if err := e.acquire(ctx); err != nil {
		return nil, err
	}
	defer e.release()
	e.metrics.IncProcess("compose_deploy")
	if payload == nil {
		return nil, contract.BadRequest("invalid_request", "Pedido Compose inválido.", nil)
	}
	missing := []string{}
	for _, key := range deployComposeRequired {
		if _, ok := payload[key]; !ok {
			missing = append(missing, key)
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return nil, contract.BadRequest("required_field_missing", "Campos obrigatórios estão ausentes.", jsonx.O("missing", missing))
	}
	deploymentID := contract.PyStr(payload["deployment_id"])
	slug := contract.PyStr(payload["project_slug"])
	environment := contract.PyStr(payload["environment"])
	plan := strings.ToLower(contract.PyStr(payload["deployment_plan_digest"]))
	snapshotID := contract.PyStr(payload["snapshot_id"])
	sourceDigest := contract.PyStr(payload["source_digest"])
	sourceCommit := contract.PyStr(payload["source_commit"])
	if !contract.DeploymentPattern.MatchString(deploymentID) || !contract.SlugPattern.MatchString(slug) || !contract.Environments[environment] || !contract.SHA256Pattern.MatchString(plan) {
		return nil, contract.BadRequest("invalid_request", "Identidade do deploy Compose inválida.", nil)
	}
	if environment == "production" {
		return nil, contract.Conflict("compose_production_requires_homologation_promotion", "Produção exige promoção da própria Homologação; o snapshot não pode ser recriado.", nil)
	}
	configRevision, _ := contract.AsInt(payload["config_revision"])
	configDigest := contract.PyStr(payload["config_digest"])
	toolchainDigest := contract.PyStr(payload["toolchain_digest"])
	if configRevision < 1 || !contract.SHA256Pattern.MatchString(configDigest) || !contract.SHA256Pattern.MatchString(toolchainDigest) {
		return nil, contract.BadRequest("invalid_digest", "Configuração do deploy Compose inválida.", nil)
	}
	variables, ok := payload["variables"].(map[string]any)
	if !ok {
		return nil, contract.BadRequest("invalid_variables", "Variáveis inválidas.", nil)
	}
	variablesDigest := contract.PyStr(payload["variables_digest"])
	calculated, calcErr := contract.SHA256Hex(variables)
	if calcErr != nil {
		return nil, contract.InternalFailure()
	}
	if !contract.SHA256Pattern.MatchString(variablesDigest) || !matchesDigest(calculated, variablesDigest) {
		return nil, contract.Conflict("variables_digest_mismatch", "As variáveis mudaram após o plano.", nil)
	}
	stagePublicNumber := 0
	stageNumber := 0
	stageName := ""
	if rawStage, present := payload["stage_identity"]; present && rawStage != nil {
		stageIdentity, isObject := rawStage.(map[string]any)
		if !isObject {
			// The reference only inspects stage_identity when it is an object.
			stageIdentity = nil
		}
		if stageIdentity != nil {
			if err := requireExactKeys(stageIdentity, []string{"public_number", "stage", "number"}); err != nil {
				return nil, contract.BadRequest("invalid_stage_identity", "Identidade pública do estágio inválida.", nil)
			}
			stagePublicNumber, _ = contract.AsInt(stageIdentity["public_number"])
			stageNumber, _ = contract.AsInt(stageIdentity["number"])
			stageName = strings.ToLower(strings.TrimSpace(contract.PyStr(stageIdentity["stage"])))
			if stagePublicNumber < 1 || stagePublicNumber > 999999999 || stageNumber < 1 || stageNumber > 999999 || stageName != "homologation" || environment != "homologation" {
				return nil, contract.BadRequest("invalid_stage_identity", "Identidade pública do estágio inválida.", nil)
			}
		}
	}
	if existing, found := e.store.GetDeployment(deploymentID); found {
		if existing.PlanDigest == plan && existing.Status == state.StatusRunning {
			status, err := e.StatusDeployment(ctx, deploymentID)
			if err != nil {
				return nil, err
			}
			e.metrics.IncIdempotent()
			return status.Set("idempotent", true), nil
		}
		return nil, contract.Conflict("deployment_id_conflict", "deployment_id já foi usado por outro plano.", nil)
	}
	var snapshot jsonx.Object
	if snapshotID != "" {
		value, err := e.ComposeSnapshotStatus(snapshotID)
		if err != nil {
			return nil, err
		}
		snapshot = value.(jsonx.Object)
		if objectString(snapshot, "project_slug") != slug {
			return nil, contract.Conflict("compose_snapshot_project_mismatch", "Snapshot pertence a outro projeto.", nil)
		}
	} else {
		if environment != "homologation" {
			return nil, contract.Conflict("compose_snapshot_required", "Produção exige snapshot homologado existente.", nil)
		}
		snapshot, err = e.CreateComposeSnapshot(ctx, slug, sourceDigest, deploymentID, sourceCommit)
		if err != nil {
			return nil, err
		}
		snapshotID = objectString(snapshot, "snapshot_id")
	}
	root := filepath.Join(e.cfg.SnapshotRoot, snapshotID)
	privatePath := filepath.Join(root, "private-spec.json")
	manifestRaw, readErr := os.ReadFile(filepath.Join(root, "manifest.json"))
	if readErr != nil {
		return nil, contract.Conflict("compose_snapshot_private_spec_invalid", "Snapshot privado não confere.", nil)
	}
	var manifest map[string]any
	if err := json.Unmarshal(manifestRaw, &manifest); err != nil {
		return nil, contract.Conflict("compose_snapshot_private_spec_invalid", "Snapshot privado não confere.", nil)
	}
	privateDigest, err := shaFile(privatePath)
	if err != nil || privateDigest != contract.PyStr(manifest["private_spec_sha256"]) {
		return nil, contract.Conflict("compose_snapshot_private_spec_invalid", "Snapshot privado não confere.", nil)
	}
	privateRaw, err := os.ReadFile(privatePath)
	if err != nil {
		return nil, contract.Conflict("compose_snapshot_private_spec_invalid", "Snapshot privado não confere.", nil)
	}
	var private map[string]any
	if err := json.Unmarshal(privateRaw, &private); err != nil {
		return nil, contract.Conflict("compose_snapshot_private_spec_invalid", "Snapshot privado não confere.", nil)
	}
	network := contract.NetworkName(deploymentID)
	runtimeRoot := filepath.Join(e.cfg.RuntimeRoot, deploymentID)
	if err := os.MkdirAll(runtimeRoot, 0o700); err != nil {
		return nil, contract.InternalFailure()
	}
	_ = os.Chmod(runtimeRoot, 0o700)
	if _, err := e.dockerChecked(ctx, 30*time.Second, "network", "create", "--internal",
		"--label", "org.cloudiff.deployment="+deploymentID,
		"--label", "org.cloudiff.environment="+environment,
		"--label", "org.cloudiff.project="+slug,
		network); err != nil {
		return nil, err
	}
	privateServices := arr(private["services"])
	needsEgress := false
	for _, raw := range privateServices {
		if contract.AsBool(obj(raw)["requires_egress"]) {
			needsEgress = true
			break
		}
	}
	egress := contract.EgressNetworkName(deploymentID)
	if needsEgress {
		if _, err := e.dockerChecked(ctx, 30*time.Second, "network", "create",
			"--label", "org.cloudiff.deployment="+deploymentID,
			"--label", "org.cloudiff.environment="+environment,
			"--label", "org.cloudiff.project="+slug,
			egress); err != nil {
			return nil, err
		}
	}
	services := []jsonx.Object{}
	created := []string{}
	success := false
	defer func() {
		if success {
			return
		}
		if err == nil {
			return
		}
		e.cleanupResources(ctx, deploymentID, nil)
		detail := errorDetail(err)
		rawDetail, _ := jsonx.Marshal(detail)
		rawRoutes, _ := jsonx.Marshal(payload["routes"])
		if payload["routes"] == nil {
			rawRoutes = []byte("[]")
		}
		now := e.now().Unix()
		snapshotDigest := "0"
		if objectString(snapshot, "snapshot_digest") != "" {
			snapshotDigest = objectString(snapshot, "snapshot_digest")
		}
		_ = e.store.PutDeployment(state.Deployment{
			DeploymentID: deploymentID, ProjectSlug: slug, Environment: environment,
			BuildJobID: snapshotID, PlanDigest: plan, BuildPlanDigest: snapshotDigest,
			ConfigRevision: configRevision, ConfigDigest: configDigest, ToolchainDigest: toolchainDigest,
			ArchiveSHA256: snapshotDigest, VariablesDigest: variablesDigest,
			Status: state.StatusFailed, Services: json.RawMessage("[]"),
			Routes: json.RawMessage(rawRoutes), Error: json.RawMessage(rawDetail),
			SnapshotID: snapshotID, CreatedAt: now, UpdatedAt: now,
		})
	}()

	for _, rawService := range privateServices {
		spec := obj(rawService)
		service := contract.PyStr(spec["service"])
		name := contract.ContainerName(deploymentID, service)
		runtimeService := filepath.Join(runtimeRoot, service)
		if err := os.MkdirAll(runtimeService, 0o700); err != nil {
			return nil, contract.InternalFailure()
		}
		mountArgs := []string{}
		for index, rawMount := range arr(spec["mounts"]) {
			mount := obj(rawMount)
			archive := filepath.Join(root, filepath.FromSlash(contract.PyStr(mount["archive"])))
			destination := contract.PyStr(mount["destination"])
			rw := contract.AsBool(mount["rw"])
			kind := contract.PyStr(mount["type"])
			readOnlySuffix := ",readonly"
			if rw {
				readOnlySuffix = ""
			}
			if kind == "volume" {
				volume := fmt.Sprintf("cloudif-vol-%s-%s-%d", strings.TrimPrefix(deploymentID, "dep_"), service, index)
				if _, err := e.dockerChecked(ctx, 30*time.Second, "volume", "create",
					"--label", "org.cloudiff.deployment="+deploymentID,
					"--label", "org.cloudiff.project="+slug,
					"--label", "org.cloudiff.snapshot="+snapshotID,
					volume); err != nil {
					return nil, err
				}
				if err := e.restoreVolumeArchive(ctx, archive, volume); err != nil {
					return nil, err
				}
				mountArgs = append(mountArgs, "--mount", "type=volume,src="+volume+",dst="+destination+readOnlySuffix)
			} else if kind == "bind" {
				target := filepath.Join(runtimeService, fmt.Sprintf("bind-%d", index))
				if err := e.extractTar(ctx, archive, target); err != nil {
					return nil, err
				}
				source := filepath.Join(target, contract.PyStr(mount["source_name"]))
				if _, err := os.Stat(source); err != nil {
					return nil, contract.BadGateway("compose_snapshot_restore_failed", "Bind restaurado não existe.", jsonx.O("service", service, "destination", destination))
				}
				mountArgs = append(mountArgs, "--mount", "type=bind,src="+source+",dst="+destination+readOnlySuffix)
			}
		}
		rootfs := obj(spec["rootfs"])
		rootfsArchive := filepath.Join(root, filepath.FromSlash(contract.PyStr(rootfs["archive"])))
		snapshotImageID, snapshotImageRef, err := e.snapshotRootfsImage(ctx, snapshotID, service, rootfsArchive, contract.PyStr(rootfs["sha256"]))
		if err != nil {
			return nil, err
		}
		environmentValues := map[string]string{}
		for _, raw := range arr(spec["environment"]) {
			item := contract.PyStr(raw)
			if index := strings.Index(item, "="); index >= 0 {
				environmentValues[item[:index]] = item[index+1:]
			}
		}
		approved := map[string]string{}
		for key, value := range obj(variables[""]) {
			approved[key] = contract.PyStr(value)
		}
		for key, value := range obj(variables[service]) {
			approved[key] = contract.PyStr(value)
		}
		for key, value := range approved {
			environmentValues[key] = value
		}
		if slug == "paperclip" && environment == "homologation" && stagePublicNumber > 0 && stageNumber > 0 {
			host := fmt.Sprintf("%d-h%d-homologation.cloudiff.duckdns.org", stagePublicNumber, stageNumber)
			stable := fmt.Sprintf("%d.cloudiff.duckdns.org", stagePublicNumber)
			delete(environmentValues, "PAPERCLIP_PUBLIC_URL")
			environmentValues["PAPERCLIP_AUTH_BASE_URL_MODE"] = "auto"
			environmentValues["PAPERCLIP_ALLOWED_HOSTNAMES"] = host + "," + stable
		}
		environmentValues["CLOUDIF_PROJECT_SLUG"] = slug
		environmentValues["CLOUDIF_ENVIRONMENT"] = environment
		environmentValues["CLOUDIF_DEPLOYMENT_ID"] = deploymentID
		environmentValues["CLOUDIF_SERVICE"] = service
		environmentValues["CLOUDIF_COMPOSE_SNAPSHOT_ID"] = snapshotID
		envPath, err := e.envFile(deploymentID, service, environmentValues)
		if err != nil {
			return nil, err
		}
		command := []string{"create", "--name", name, "--network", network, "--network-alias", service}
		aliases := sortedStrings(arr(spec["network_aliases"]))
		for _, alias := range aliases {
			if alias != "" && alias != service && contract.BackendPattern.MatchString(alias) {
				command = append(command, "--network-alias", alias)
			}
		}
		command = append(command, "--restart", "unless-stopped", "--env-file", envPath,
			"--label", "org.cloudiff.deployment="+deploymentID,
			"--label", "org.cloudiff.environment="+environment,
			"--label", "org.cloudiff.project="+slug,
			"--label", "org.cloudiff.service="+service,
			"--label", "org.cloudiff.snapshot="+snapshotID,
		)
		if contract.AsBool(spec["read_only"]) {
			command = append(command, "--read-only")
		}
		if user := contract.PyStr(spec["user"]); user != "" {
			command = append(command, "--user", user)
		}
		if workdir := contract.PyStr(spec["working_dir"]); workdir != "" {
			command = append(command, "--workdir", workdir)
		}
		for _, capability := range sortedStrings(arr(spec["cap_add"])) {
			command = append(command, "--cap-add", capability)
		}
		for _, capability := range sortedStrings(arr(spec["cap_drop"])) {
			command = append(command, "--cap-drop", capability)
		}
		for _, option := range sortedStrings(arr(spec["security_opt"])) {
			if option != "" {
				command = append(command, "--security-opt", option)
			}
		}
		if pids, ok := contract.AsInt(spec["pids_limit"]); ok && pids != 0 && pids != -1 {
			command = append(command, "--pids-limit", strconv.Itoa(pids))
		}
		if memory := objectIntFromAny(spec["memory"]); memory > 0 {
			command = append(command, "--memory", strconv.Itoa(memory))
		}
		if nano := objectIntFromAny(spec["nano_cpus"]); nano > 0 {
			command = append(command, "--cpus", strconv.FormatFloat(float64(nano)/1_000_000_000, 'g', -1, 64))
		}
		if shm := objectIntFromAny(spec["shm_size"]); shm > 0 {
			command = append(command, "--shm-size", strconv.Itoa(shm))
		}
		for key, value := range obj(spec["tmpfs"]) {
			suffix := ""
			if contract.PyStr(value) != "" {
				suffix = ":" + contract.PyStr(value)
			}
			command = append(command, "--tmpfs", key+suffix)
		}
		healthArgs, err := healthOptions(obj(spec["healthcheck"]))
		if err != nil {
			return nil, err
		}
		command = append(command, healthArgs...)
		command = append(command, mountArgs...)
		entrypoint := sortedStringsOrdered(arr(spec["entrypoint"]))
		cmd := sortedStringsOrdered(arr(spec["cmd"]))
		if len(entrypoint) > 0 {
			command = append(command, "--entrypoint", entrypoint[0])
		}
		command = append(command, snapshotImageRef)
		if len(entrypoint) > 1 {
			command = append(command, entrypoint[1:]...)
		}
		command = append(command, cmd...)
		response, err := e.dockerChecked(ctx, 900*time.Second, command...)
		_ = removeIfExists(envPath)
		if err != nil {
			return nil, err
		}
		containerID := strings.TrimSpace(response.Stdout)
		if contract.AsBool(spec["requires_egress"]) {
			if _, err := e.dockerChecked(ctx, 30*time.Second, "network", "connect", "--alias", service, egress, name); err != nil {
				return nil, err
			}
		}
		created = append(created, name)
		ports := []int{}
		for _, raw := range arr(spec["ports"]) {
			if value, ok := contract.AsInt(raw); ok && value > 0 {
				ports = append(ports, value)
			}
		}
		port := 0
		if service == objectString(snapshot, "edge_service") {
			port = objectInt(snapshot, "edge_port")
		} else if len(ports) > 0 {
			port = ports[0]
		}
		names := make([]string, 0, len(environmentValues))
		for key := range environmentValues {
			names = append(names, key)
		}
		sort.Strings(names)
		services = append(services, jsonx.O(
			"service", service,
			"container_name", name,
			"container_id", containerID,
			"image_id", snapshotImageID,
			"source_image_id", contract.PyStr(spec["image_id"]),
			"snapshot_id", snapshotID,
			"port", port,
			"healthcheck", "/",
			"requires_egress", contract.AsBool(spec["requires_egress"]),
			"variable_names", names,
		))
	}
	for _, name := range created {
		if _, err := e.dockerChecked(ctx, 60*time.Second, "start", name); err != nil {
			return nil, err
		}
	}
	if err := e.waitComposeHealth(ctx, created); err != nil {
		return nil, err
	}
	routes := payload["routes"]
	if routes == nil {
		routes = []any{map[string]any{"pathPrefix": "/", "service": objectString(snapshot, "edge_service"), "stripPrefix": false}}
	}
	now := e.now().Unix()
	safeServices := []jsonx.Object{}
	for _, service := range services {
		trimmed := jsonx.Object{}
		for _, field := range service {
			if field.Key == "container_id" {
				continue
			}
			trimmed = append(trimmed, field)
		}
		safeServices = append(safeServices, trimmed)
	}
	servicesRaw, _ := jsonx.Marshal(services)
	routesRaw, _ := jsonx.Marshal(routes)
	snapshotDigest := objectString(snapshot, "snapshot_digest")
	row := state.Deployment{
		DeploymentID: deploymentID, ProjectSlug: slug, Environment: environment,
		BuildJobID: snapshotID, PlanDigest: plan, BuildPlanDigest: snapshotDigest,
		ConfigRevision: configRevision, ConfigDigest: configDigest, ToolchainDigest: toolchainDigest,
		ArchiveSHA256: snapshotDigest, VariablesDigest: variablesDigest,
		Status: state.StatusRunning, Services: servicesRaw, Routes: routesRaw,
		Error: json.RawMessage("{}"), SnapshotID: snapshotID, CreatedAt: now, UpdatedAt: now,
	}
	if err := e.store.PutDeployment(row); err != nil {
		return nil, contract.InternalFailure()
	}
	effectiveVariables := map[string]map[string]string{}
	for _, raw := range privateServices {
		service := contract.PyStr(obj(raw)["service"])
		if service == "" {
			continue
		}
		values := map[string]string{}
		for key, value := range obj(variables[""]) {
			values[key] = contract.PyStr(value)
		}
		for key, value := range obj(variables[service]) {
			values[key] = contract.PyStr(value)
		}
		effectiveVariables[service] = values
	}
	runtimeConfiguration := runtimeConfiguration{
		BuildEnvironmentDigest:   "",
		RuntimeEnvironmentDigest: contract.PyStrDefault(payload["runtime_environment_digest"], variablesDigest),
		EnvironmentDigest:        contract.PyStrDefault(payload["environment_digest"], variablesDigest),
		BuildJobID:               snapshotID,
	}
	if err := e.recordRuntimeState(runtimeStateRequest{
		ProjectSlug: slug, Environment: environment, DeploymentID: deploymentID,
		ConfigRevision: configRevision, ConfigDigest: configDigest, ToolchainDigest: toolchainDigest,
		BuildJobID: snapshotID, VariablesDigest: variablesDigest, Variables: effectiveVariables,
	}, runtimeConfiguration, state.StatusRunning); err != nil {
		return nil, contract.InternalFailure()
	}
	success = true
	return jsonx.O(
		"ok", true,
		"deployment_id", deploymentID,
		"project_slug", slug,
		"environment", environment,
		"source_kind", contract.PyStrDefault(objectValue(snapshot, "source_kind"), "linked-compose"),
		"snapshot_id", snapshotID,
		"snapshot_digest", snapshotDigest,
		"artifact_image_id", "sha256:"+snapshotDigest,
		"source_commit", objectString(snapshot, "source_commit"),
		"status", "running",
		"services", safeServices,
		"routes", routes,
		"edge_service", objectString(snapshot, "edge_service"),
		"edge_port", objectInt(snapshot, "edge_port"),
		"snapshotBacked", true,
		"sameSnapshotReusable", true,
		"secretValuesIncluded", false,
		"secretValuesPersistedRootOnly", true,
		"idempotent", false,
	), nil
}

func sortedStringsOrdered(values []any) []string {
	out := make([]string, 0, len(values))
	for _, value := range values {
		out = append(out, contract.PyStr(value))
	}
	return out
}

func (e *Executor) waitComposeHealth(ctx context.Context, names []string) error {
	deadline := e.now().Add(e.cfg.HealthTimeout)
	pending := map[string]bool{}
	for _, name := range names {
		pending[name] = true
	}
	last := map[string]string{}
	for len(pending) > 0 && e.now().Before(deadline) {
		for name := range pending {
			ready, status := e.containerReady(ctx, name)
			last[name] = status
			if ready {
				delete(pending, name)
			}
		}
		if len(pending) > 0 {
			e.sleep(e.cfg.HealthPollInterval)
		}
	}
	if len(pending) > 0 {
		names := make([]string, 0, len(pending))
		for name := range pending {
			names = append(names, name)
		}
		sort.Strings(names)
		return contract.Conflict("compose_snapshot_health_failed", "Um ou mais serviços do snapshot não ficaram saudáveis.", jsonx.O("pending", names, "status", last))
	}
	return nil
}

func (e *Executor) restoreVolumeArchive(ctx context.Context, archive, volume string) error {
	image, err := e.imageInspect(ctx, PublicationBridgeImageRef)
	if err != nil {
		return err
	}
	if !imageMatchesDigest(image, PublicationBridgeImageID) {
		return contract.Conflict("snapshot_helper_image_mismatch", "Imagem auxiliar de restauração diverge do digest homologado.", nil)
	}
	_, err = e.dockerChecked(ctx, 900*time.Second, "run", "--rm", "--network", "none", "--user", "0:0",
		"--mount", "type=volume,src="+volume+",dst=/restore",
		"--mount", "type=bind,src="+archive+",dst=/snapshot.tar,readonly",
		"--entrypoint", "/bin/sh", PublicationBridgeImageRef, "-c", "cd /restore && tar -xpf /snapshot.tar")
	return err
}

func (e *Executor) extractTar(ctx context.Context, archive, target string) error {
	if _, err := os.Stat(archive); err != nil {
		return contract.BadGateway("compose_snapshot_restore_failed", "Arquivo do snapshot não existe.", jsonx.O("archive", filepath.Base(archive)))
	}
	image, err := e.imageInspect(ctx, PublicationBridgeImageRef)
	if err != nil {
		return err
	}
	if !imageMatchesDigest(image, PublicationBridgeImageID) {
		return contract.Conflict("snapshot_helper_image_mismatch", "Imagem auxiliar de restauração diverge do digest homologado.", nil)
	}
	if err := os.MkdirAll(target, 0o700); err != nil {
		return contract.InternalFailure()
	}
	_, err = e.dockerChecked(ctx, 900*time.Second, "run", "--rm", "--network", "none", "--user", "0:0", "--read-only",
		"--cap-drop", "ALL", "--cap-add", "CHOWN", "--cap-add", "DAC_OVERRIDE", "--cap-add", "FOWNER",
		"--security-opt", "no-new-privileges",
		"--mount", "type=bind,src="+resolvePath(target)+",dst=/restore",
		"--mount", "type=bind,src="+resolvePath(archive)+",dst=/snapshot.tar,readonly",
		"--entrypoint", "/bin/sh", PublicationBridgeImageRef, "-c", "cd /restore && tar --numeric-owner -xpf /snapshot.tar")
	return err
}

// snapshotRootfsImage mirrors _snapshot_rootfs_image().
func (e *Executor) snapshotRootfsImage(ctx context.Context, snapshotID, service, archive, expectedDigest string) (string, string, error) {
	if !contract.ComposeSnapshotPat.MatchString(snapshotID) || !contract.ServicePattern.MatchString(service) || !contract.SHA256Pattern.MatchString(expectedDigest) {
		return "", "", contract.Conflict("compose_snapshot_image_identity_invalid", "Identidade do rootfs do snapshot é inválida.", nil)
	}
	actual, err := shaFile(archive)
	if err != nil || !matchesDigest(actual, expectedDigest) {
		return "", "", contract.Conflict("compose_snapshot_rootfs_digest_mismatch", "Root filesystem do snapshot não confere.", jsonx.O("service", service))
	}
	tag := "cloudif/compose-snapshot:" + snapshotID + "-" + service
	inspected, err := e.jsonRows(e.docker(ctx, 30*time.Second, "image", "inspect", tag))
	if err == nil && len(inspected) > 0 {
		row := inspected[0]
		labels := labelsOf(row)
		if contract.PyStr(labels["org.cloudiff.snapshot"]) != snapshotID || contract.PyStr(labels["org.cloudiff.rootfs-sha256"]) != expectedDigest {
			return "", "", contract.Conflict("compose_snapshot_image_conflict", "Imagem local do snapshot diverge do artefato congelado.", jsonx.O("service", service))
		}
		return contract.PyStr(row["Id"]), tag, nil
	}
	_, err = e.dockerChecked(ctx, 1200*time.Second, "import",
		"--change", "LABEL org.cloudiff.snapshot="+snapshotID,
		"--change", "LABEL org.cloudiff.rootfs-sha256="+expectedDigest,
		"--change", "LABEL org.cloudiff.service="+service,
		archive, tag)
	if err != nil {
		if ctx.Err() != nil {
			return "", "", contract.GatewayTimeout("compose_snapshot_image_import_timeout", "Tempo excedido ao importar root filesystem congelado.", jsonx.O("service", service))
		}
		return "", "", contract.BadGateway("compose_snapshot_image_import_failed", "Root filesystem congelado não gerou imagem válida.", jsonx.O("service", service))
	}
	inspected, err = e.jsonRows(e.docker(ctx, 30*time.Second, "image", "inspect", tag))
	if err != nil || len(inspected) == 0 {
		return "", "", contract.BadGateway("compose_snapshot_image_import_failed", "Root filesystem congelado não gerou imagem válida.", jsonx.O("service", service))
	}
	row := inspected[0]
	labels := labelsOf(row)
	if contract.PyStr(labels["org.cloudiff.snapshot"]) != snapshotID || contract.PyStr(labels["org.cloudiff.rootfs-sha256"]) != expectedDigest || contract.PyStr(labels["org.cloudiff.service"]) != service {
		return "", "", contract.Conflict("compose_snapshot_image_conflict", "Imagem local do snapshot diverge do artefato congelado.", jsonx.O("service", service))
	}
	if !contract.ImagePattern.MatchString(contract.PyStr(row["Id"])) {
		return "", "", contract.BadGateway("compose_snapshot_image_import_failed", "Root filesystem congelado não gerou imagem válida.", jsonx.O("service", service))
	}
	return contract.PyStr(row["Id"]), tag, nil
}

func objectValue(object jsonx.Object, key string) any {
	value, _ := object.Get(key)
	return value
}
