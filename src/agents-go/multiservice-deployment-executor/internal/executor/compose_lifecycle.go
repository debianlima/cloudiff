package executor

import (
	"context"
	"encoding/json"
	"sort"
	"strconv"
	"strings"
	"time"

	"cloudiff.local/agents/multiservice-deployment-executor/internal/contract"
	"cloudiff.local/agents/multiservice-deployment-executor/internal/jsonx"
	"cloudiff.local/agents/multiservice-deployment-executor/internal/state"
)

// ReconfigureComposeDeployment mirrors reconfigure_compose_deployment().
func (e *Executor) ReconfigureComposeDeployment(ctx context.Context, payload map[string]any) (any, error) {
	if payload == nil {
		return nil, contract.BadRequest("invalid_request", "Pedido de reconfiguração inválido.", nil)
	}
	required := []string{"deployment_id", "project_slug", "environment", "values_by_service", "managed_names_by_service", "variables_digest", "runtime_environment_digest", "environment_digest"}
	missing := []string{}
	for _, key := range required {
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
	if !contract.DeploymentPattern.MatchString(deploymentID) || !contract.SlugPattern.MatchString(slug) || !contract.Environments[environment] {
		return nil, contract.BadRequest("invalid_request", "Identidade de reconfiguração inválida.", nil)
	}
	row, ok := e.store.GetDeployment(deploymentID)
	if !ok || row.Status != state.StatusRunning {
		return nil, contract.NotFound("deployment_not_found", "Deployment ativo não encontrado.", nil)
	}
	if row.ProjectSlug != slug || row.Environment != environment {
		return nil, contract.Conflict("deployment_identity_mismatch", "Deployment pertence a outro projeto ou ambiente.", nil)
	}
	if !contract.ComposeSnapshotPat.MatchString(row.SnapshotID) {
		return nil, contract.Conflict("compose_snapshot_required", "Reconfiguração exige deployment baseado em snapshot.", nil)
	}
	services, err := DeploymentServices(row)
	if err != nil {
		return nil, contract.InternalFailure()
	}
	serviceNames := map[string]bool{}
	invalid := false
	for _, service := range services {
		name := contract.PyStr(service["service"])
		if name == "" {
			invalid = true
		}
		serviceNames[name] = true
	}
	if len(serviceNames) == 0 || invalid {
		return nil, contract.Conflict("compose_services_invalid", "Deployment não possui serviços reconfiguráveis.", nil)
	}
	values, err := normalizeReconfigureValues(payload["values_by_service"], serviceNames)
	if err != nil {
		return nil, err
	}
	managed, err := normalizeReconfigureNames(payload["managed_names_by_service"], serviceNames)
	if err != nil {
		return nil, err
	}
	material := map[string]any{
		"managed_names_by_service": managed,
		"values_by_service":        values,
	}
	digest := contract.PyStr(payload["variables_digest"])
	calculated := contract.DigestOf(material)
	if !contract.SHA256Pattern.MatchString(digest) || !matchesDigest(calculated, digest) {
		return nil, contract.Conflict("variables_digest_mismatch", "As variáveis mudaram durante a reconfiguração.", nil)
	}
	runtimeDigest := contract.PyStr(payload["runtime_environment_digest"])
	environmentDigest := contract.PyStr(payload["environment_digest"])
	if !contract.SHA256Pattern.MatchString(runtimeDigest) || !contract.SHA256Pattern.MatchString(environmentDigest) {
		return nil, contract.BadRequest("invalid_digest", "Digest do ambiente é inválido.", nil)
	}
	stateRow, hasState := e.store.GetRuntimeStateByDeployment(deploymentID)
	if row.VariablesDigest == digest && hasState && stateRow.RuntimeEnvironmentDigest == runtimeDigest && stateRow.EnvironmentDigest == environmentDigest {
		e.metrics.IncIdempotent()
		return jsonx.O(
			"ok", true,
			"deploymentId", deploymentID,
			"deployment_id", deploymentID,
			"environment", environment,
			"changedServices", []any{},
			"deploymentIdentityPreserved", true,
			"snapshotPreserved", true,
			"volumesPreserved", true,
			"containersRecreated", false,
			"idempotent", true,
			"secretValuesIncluded", false,
		), nil
	}
	for service := range serviceNames {
		_ = service
		e.recoverReconfigurePair(ctx, deploymentID, service)
	}
	previousNames := map[string][]string{}
	if hasState && stateRow.VariableNamesJSON != "" {
		_ = json.Unmarshal([]byte(stateRow.VariableNamesJSON), &previousNames)
	}
	globalPrevious := map[string]bool{}
	for _, name := range previousNames[""] {
		globalPrevious[name] = true
	}
	globalNew := map[string]bool{}
	for _, name := range managed[""] {
		globalNew[name] = true
	}
	oldInspects := map[string]map[string]any{}
	newEnvironments := map[string]map[string]string{}
	orderedServices := make([]string, 0, len(serviceNames))
	for name := range serviceNames {
		orderedServices = append(orderedServices, name)
	}
	sort.Strings(orderedServices)
	for _, service := range orderedServices {
		name := contract.ContainerName(deploymentID, service)
		inspected, err := e.inspect(ctx, name)
		if err != nil {
			return nil, err
		}
		if len(inspected) == 0 {
			return nil, contract.Conflict("deployment_container_missing", "Container do deployment não foi encontrado.", jsonx.O("service", service))
		}
		old := inspected[0]
		oldInspects[service] = old
		current := map[string]string{}
		for _, raw := range arr(path(old, "Config", "Env")) {
			item := contract.PyStr(raw)
			if index := strings.Index(item, "="); index >= 0 {
				current[item[:index]] = item[index+1:]
			}
		}
		remove := map[string]bool{}
		for key := range globalPrevious {
			remove[key] = true
		}
		for _, key := range previousNames[service] {
			remove[key] = true
		}
		for key := range globalNew {
			remove[key] = true
		}
		for _, key := range managed[service] {
			remove[key] = true
		}
		for key := range remove {
			delete(current, key)
		}
		effective := effectiveReconfigureValues(values, service)
		for key, value := range effective {
			current[key] = value
		}
		newEnvironments[service] = current
	}
	oldNames := map[string]string{}
	backupNames := map[string]string{}
	created := []string{}
	for _, service := range orderedServices {
		oldNames[service] = contract.ContainerName(deploymentID, service)
		backupNames[service] = oldNames[service] + "-envbak"
	}
	restore := func() {
		for _, name := range created {
			e.docker(ctx, 60*time.Second, "rm", "-f", name)
		}
		for _, service := range orderedServices {
			if e.docker(ctx, 20*time.Second, "inspect", backupNames[service]).OK() {
				e.docker(ctx, 30*time.Second, "rename", backupNames[service], oldNames[service])
				e.docker(ctx, 60*time.Second, "start", oldNames[service])
			}
		}
	}
	for _, service := range orderedServices {
		if _, err := e.dockerChecked(ctx, 60*time.Second, "stop", "-t", "30", oldNames[service]); err != nil {
			restore()
			return nil, err
		}
		if _, err := e.dockerChecked(ctx, 30*time.Second, "rename", oldNames[service], backupNames[service]); err != nil {
			restore()
			return nil, err
		}
	}
	newIDs := map[string]string{}
	for _, service := range orderedServices {
		containerID, err := e.createFromInspect(ctx, deploymentID, service, oldInspects[service], newEnvironments[service])
		if err != nil {
			restore()
			return nil, err
		}
		created = append(created, oldNames[service])
		newIDs[service] = containerID
	}
	for _, name := range created {
		if _, err := e.dockerChecked(ctx, 60*time.Second, "start", name); err != nil {
			restore()
			return nil, err
		}
	}
	deadline := e.now().Add(e.cfg.ReconfigureTimeout)
	pending := map[string]bool{}
	for _, name := range created {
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
		restore()
		return nil, contract.Conflict("compose_reconfigure_health_failed", "Um ou mais serviços reconfigurados não ficaram saudáveis.", jsonx.O("pending", names, "status", last))
	}
	now := e.now().Unix()
	updatedServices := make([]jsonx.Object, 0, len(services))
	for _, item := range services {
		service := contract.PyStr(item["service"])
		updated := map[string]any{}
		for key, value := range item {
			updated[key] = value
		}
		updated["container_id"] = newIDs[service]
		names := make([]string, 0, len(newEnvironments[service]))
		for name := range newEnvironments[service] {
			names = append(names, name)
		}
		sort.Strings(names)
		updated["variable_names"] = names
		updatedServices = append(updatedServices, orderedService(updated))
	}
	effectiveNames := map[string][]string{}
	for _, service := range orderedServices {
		names := make([]string, 0, len(newEnvironments[service]))
		for name := range newEnvironments[service] {
			names = append(names, name)
		}
		sort.Strings(names)
		effectiveNames[service] = names
	}
	rawNames, _ := jsonx.Marshal(effectiveNames)
	rawServices, _ := jsonx.Marshal(updatedServices)
	row.VariablesDigest = digest
	row.Services = rawServices
	row.UpdatedAt = now
	if err := e.store.PutDeployment(row); err != nil {
		return nil, contract.InternalFailure()
	}
	if hasState {
		stateRow.ProjectSlug = slug
		stateRow.Environment = environment
		stateRow.DeploymentID = deploymentID
		stateRow.Status = state.StatusRunning
		stateRow.RuntimeEnvironmentDigest = runtimeDigest
		stateRow.EnvironmentDigest = environmentDigest
		stateRow.VariableNamesJSON = string(rawNames)
		stateRow.UpdatedAt = now
		if err := e.store.PutRuntimeState(stateRow); err != nil {
			return nil, contract.InternalFailure()
		}
	}
	for _, service := range orderedServices {
		e.docker(ctx, 60*time.Second, "rm", backupNames[service])
	}
	return jsonx.O(
		"ok", true,
		"deploymentId", deploymentID,
		"deployment_id", deploymentID,
		"environment", environment,
		"changedServices", orderedServices,
		"deploymentIdentityPreserved", true,
		"snapshotPreserved", true,
		"volumesPreserved", true,
		"containersRecreated", true,
		"idempotent", false,
		"secretValuesIncluded", false,
	), nil
}

func normalizeReconfigureValues(raw any, services map[string]bool) (map[string]map[string]string, error) {
	values := map[string]map[string]string{}
	if raw == nil {
		return values, nil
	}
	object, ok := raw.(map[string]any)
	if !ok {
		return nil, contract.BadRequest("invalid_variables", "values inválido.", nil)
	}
	for service, value := range object {
		if service != "" && !services[service] {
			return nil, contract.BadRequest("invalid_service_name", "Serviço de variável não pertence ao deployment.", jsonx.O("service", service))
		}
		items, ok := value.(map[string]any)
		if !ok {
			return nil, contract.BadRequest("invalid_variables", "Valores por serviço inválidos.", jsonx.O("service", service))
		}
		normalized := map[string]string{}
		for name, item := range items {
			if !contract.EnvNamePattern.MatchString(name) {
				return nil, contract.BadRequest("invalid_environment_name", "Nome de variável de ambiente inválido.", jsonx.O("service", service, "name", name))
			}
			switch item.(type) {
			case map[string]any, []any, nil:
				return nil, contract.BadRequest("invalid_variable_value", "Valor de variável inválido.", jsonx.O("service", service, "name", name))
			}
			normalized[name] = contract.PyStr(item)
		}
		values[service] = normalized
	}
	return values, nil
}

func normalizeReconfigureNames(raw any, services map[string]bool) (map[string][]string, error) {
	names := map[string][]string{}
	if raw == nil {
		return names, nil
	}
	object, ok := raw.(map[string]any)
	if !ok {
		return nil, contract.BadRequest("invalid_variables", "names inválido.", nil)
	}
	for service, value := range object {
		if service != "" && !services[service] {
			return nil, contract.BadRequest("invalid_service_name", "Serviço de variável não pertence ao deployment.", jsonx.O("service", service))
		}
		list, ok := value.([]any)
		if !ok {
			return nil, contract.BadRequest("invalid_variables", "Nomes gerenciados por serviço inválidos.", jsonx.O("service", service))
		}
		unique := map[string]bool{}
		for _, item := range list {
			name := contract.PyStr(item)
			if !contract.EnvNamePattern.MatchString(name) {
				return nil, contract.BadRequest("invalid_environment_name", "Nome de variável de ambiente inválido.", jsonx.O("service", service))
			}
			unique[name] = true
		}
		out := make([]string, 0, len(unique))
		for name := range unique {
			out = append(out, name)
		}
		sort.Strings(out)
		names[service] = out
	}
	return names, nil
}

func effectiveReconfigureValues(values map[string]map[string]string, service string) map[string]string {
	merged := map[string]string{}
	for key, value := range values[""] {
		merged[key] = value
	}
	for key, value := range values[service] {
		merged[key] = value
	}
	return merged
}

// createFromInspect mirrors _compose_reconfigure_create_from_inspect().
func (e *Executor) createFromInspect(ctx context.Context, deploymentID, service string, old map[string]any, newEnv map[string]string) (string, error) {
	config := obj(old["Config"])
	host := obj(old["HostConfig"])
	networks := obj(path(old, "NetworkSettings", "Networks"))
	name := contract.ContainerName(deploymentID, service)
	pathToEnv, err := e.envFile(deploymentID, service, newEnv)
	if err != nil {
		return "", err
	}
	command := []string{"create", "--name", name}
	primary := contract.NetworkName(deploymentID)
	if _, ok := networks[primary]; ok {
		command = append(command, "--network", primary, "--network-alias", service)
		aliases := []string{}
		for _, raw := range arr(path(obj(networks[primary]), "Aliases")) {
			aliases = append(aliases, contract.PyStr(raw))
		}
		sort.Strings(aliases)
		for _, alias := range aliases {
			if alias == service || alias == name || alias == deploymentID || !contract.BackendPattern.MatchString(alias) {
				continue
			}
			command = append(command, "--network-alias", alias)
		}
	}
	restart := contract.PyStr(path(host, "RestartPolicy", "Name"))
	if restart == "" {
		restart = "unless-stopped"
	}
	command = append(command, "--restart", restart, "--env-file", pathToEnv)
	labels := labelsOf(old)
	labelKeys := make([]string, 0, len(labels))
	for key := range labels {
		labelKeys = append(labelKeys, key)
	}
	sort.Strings(labelKeys)
	for _, key := range labelKeys {
		if labels[key] != nil {
			command = append(command, "--label", key+"="+contract.PyStr(labels[key]))
		}
	}
	if contract.AsBool(host["ReadonlyRootfs"]) {
		command = append(command, "--read-only")
	}
	if user := contract.PyStr(config["User"]); user != "" {
		command = append(command, "--user", user)
	}
	if workdir := contract.PyStr(config["WorkingDir"]); workdir != "" {
		command = append(command, "--workdir", workdir)
	}
	for _, capability := range sortedStrings(arr(host["CapAdd"])) {
		command = append(command, "--cap-add", capability)
	}
	for _, capability := range sortedStrings(arr(host["CapDrop"])) {
		command = append(command, "--cap-drop", capability)
	}
	for _, option := range sortedStrings(arr(host["SecurityOpt"])) {
		if option != "" {
			command = append(command, "--security-opt", option)
		}
	}
	if pids, ok := contract.AsInt(host["PidsLimit"]); ok && pids != 0 && pids != -1 {
		command = append(command, "--pids-limit", strconv.Itoa(pids))
	}
	if memory := objectIntFromAny(host["Memory"]); memory > 0 {
		command = append(command, "--memory", strconv.Itoa(memory))
	}
	if nano := objectIntFromAny(host["NanoCpus"]); nano > 0 {
		command = append(command, "--cpus", strconv.FormatFloat(float64(nano)/1_000_000_000, 'g', -1, 64))
	}
	if shm := objectIntFromAny(host["ShmSize"]); shm > 0 {
		command = append(command, "--shm-size", strconv.Itoa(shm))
	}
	for key, value := range obj(host["Tmpfs"]) {
		suffix := ""
		if contract.PyStr(value) != "" {
			suffix = ":" + contract.PyStr(value)
		}
		command = append(command, "--tmpfs", key+suffix)
	}
	healthArgs, err := healthOptions(obj(config["Healthcheck"]))
	if err != nil {
		return "", err
	}
	command = append(command, healthArgs...)
	for _, rawMount := range arr(old["Mounts"]) {
		mount := obj(rawMount)
		kind := contract.PyStr(mount["Type"])
		destination := contract.PyStr(mount["Destination"])
		rw := contract.AsBool(mount["RW"])
		readOnly := ",readonly"
		if rw {
			readOnly = ""
		}
		if kind == "volume" {
			source := contract.PyStr(mount["Name"])
			if source != "" && destination != "" {
				command = append(command, "--mount", "type=volume,src="+source+",dst="+destination+readOnly)
			}
		} else if kind == "bind" {
			source := contract.PyStr(mount["Source"])
			if source != "" && destination != "" {
				command = append(command, "--mount", "type=bind,src="+source+",dst="+destination+readOnly)
			}
		}
	}
	entrypoint := sortedStringsOrdered(arr(config["Entrypoint"]))
	cmd := sortedStringsOrdered(arr(config["Cmd"]))
	if len(entrypoint) > 0 {
		command = append(command, "--entrypoint", entrypoint[0])
	}
	image := contract.PyStr(old["Image"])
	if !contract.ImagePattern.MatchString(image) {
		_ = removeIfExists(pathToEnv)
		return "", contract.Conflict("compose_reconfigure_image_invalid", "Imagem do container atual não é imutável.", jsonx.O("service", service))
	}
	command = append(command, image)
	if len(entrypoint) > 1 {
		command = append(command, entrypoint[1:]...)
	}
	command = append(command, cmd...)
	response, err := e.dockerChecked(ctx, 900*time.Second, command...)
	_ = removeIfExists(pathToEnv)
	if err != nil {
		return "", err
	}
	for networkName, rawInfo := range networks {
		if networkName == primary {
			continue
		}
		info := obj(rawInfo)
		aliases := []string{}
		for _, raw := range arr(info["Aliases"]) {
			aliases = append(aliases, contract.PyStr(raw))
		}
		sort.Strings(aliases)
		args := []string{"network", "connect"}
		for _, alias := range aliases {
			if alias == name || alias == deploymentID || !contract.BackendPattern.MatchString(alias) {
				continue
			}
			args = append(args, "--alias", alias)
		}
		args = append(args, networkName, name)
		if _, err := e.dockerChecked(ctx, 30*time.Second, args...); err != nil {
			return "", err
		}
	}
	return strings.TrimSpace(response.Stdout), nil
}

// recoverReconfigurePair mirrors _recover_compose_reconfigure_pair().
func (e *Executor) recoverReconfigurePair(ctx context.Context, deploymentID, service string) {
	final := contract.ContainerName(deploymentID, service)
	backup := final + "-envbak"
	if !e.docker(ctx, 20*time.Second, "inspect", backup).OK() {
		return
	}
	if e.docker(ctx, 20*time.Second, "inspect", final).OK() {
		ready, _ := e.containerReady(ctx, final)
		if ready {
			e.docker(ctx, 60*time.Second, "rm", "-f", backup)
			return
		}
		e.docker(ctx, 60*time.Second, "rm", "-f", final)
	}
	e.docker(ctx, 30*time.Second, "rename", backup, final)
	e.docker(ctx, 60*time.Second, "start", final)
}

// RecoverInterruptedComposeReconfigurations mirrors
// recover_interrupted_compose_reconfigurations().
func (e *Executor) RecoverInterruptedComposeReconfigurations(ctx context.Context) jsonx.Object {
	recovered := []string{}
	cleaned := []string{}
	for _, backup := range splitLines(e.docker(ctx, 30*time.Second, "ps", "-a", "--format", "{{.Names}}").Stdout) {
		if !strings.HasSuffix(backup, "-envbak") {
			continue
		}
		rows, err := e.inspect(ctx, backup)
		if err != nil || len(rows) == 0 {
			continue
		}
		labels := labelsOf(rows[0])
		deploymentID := contract.PyStr(labels["org.cloudiff.deployment"])
		service := contract.PyStr(labels["org.cloudiff.service"])
		if !contract.DeploymentPattern.MatchString(deploymentID) || !contract.ServicePattern.MatchString(service) {
			continue
		}
		final := contract.ContainerName(deploymentID, service)
		if e.docker(ctx, 20*time.Second, "inspect", final).OK() {
			ready, _ := e.containerReady(ctx, final)
			if ready {
				e.docker(ctx, 60*time.Second, "rm", "-f", backup)
				cleaned = append(cleaned, backup)
				continue
			}
			e.docker(ctx, 60*time.Second, "rm", "-f", final)
		}
		e.docker(ctx, 30*time.Second, "rename", backup, final)
		e.docker(ctx, 60*time.Second, "start", final)
		recovered = append(recovered, final)
	}
	sort.Strings(recovered)
	sort.Strings(cleaned)
	return jsonx.O("recovered", recovered, "cleaned", cleaned)
}

// PromoteComposeDeployment mirrors promote_compose_deployment().
func (e *Executor) PromoteComposeDeployment(ctx context.Context, payload map[string]any) (any, error) {
	if err := requireExactKeys(payload, []string{"project_slug", "deployment_id", "snapshot_id", "snapshot_digest"}); err != nil {
		return nil, contract.BadRequest("invalid_promotion_request", "Pedido de promoção Compose inválido.", nil)
	}
	slug := contract.PyStr(payload["project_slug"])
	deploymentID := contract.PyStr(payload["deployment_id"])
	snapshotID := contract.PyStr(payload["snapshot_id"])
	snapshotDigest := contract.PyStr(payload["snapshot_digest"])
	if !contract.SlugPattern.MatchString(slug) || !contract.DeploymentPattern.MatchString(deploymentID) || !contract.ComposeSnapshotPat.MatchString(snapshotID) || !contract.SHA256Pattern.MatchString(snapshotDigest) {
		return nil, contract.BadRequest("invalid_promotion_request", "Identidade da promoção Compose inválida.", nil)
	}
	row, ok := e.store.GetDeployment(deploymentID)
	if !ok {
		return nil, contract.NotFound("deployment_not_found", "Homologação não encontrada.", nil)
	}
	if row.ProjectSlug != slug || row.SnapshotID != snapshotID || !matchesDigest(row.BuildPlanDigest, snapshotDigest) {
		return nil, contract.Conflict("promotion_identity_mismatch", "Homologação não corresponde ao snapshot aprovado.", nil)
	}
	snapshotValue, err := e.ComposeSnapshotStatus(snapshotID)
	if err != nil {
		return nil, err
	}
	snapshot := snapshotValue.(jsonx.Object)
	if !matchesDigest(objectString(snapshot, "snapshot_digest"), snapshotDigest) {
		return nil, contract.Conflict("promotion_snapshot_digest_mismatch", "Digest do snapshot homologado divergiu.", nil)
	}
	if row.Environment == "production" && row.Status == state.StatusRunning {
		digest, err := e.deploymentContainerIdentityDigest(ctx, row)
		if err != nil {
			return nil, err
		}
		e.metrics.IncIdempotent()
		return jsonx.O(
			"ok", true,
			"deployment_id", deploymentID,
			"project_slug", slug,
			"from_environment", "homologation",
			"environment", "production",
			"snapshot_id", snapshotID,
			"snapshot_digest", snapshotDigest,
			"containerIdentityDigest", digest,
			"containerIdsPreserved", true,
			"containersRecreated", false,
			"sameHomologatedDeployment", true,
			"idempotent", true,
			"secretValuesIncluded", false,
		), nil
	}
	if row.Environment != "homologation" || row.Status != state.StatusRunning {
		return nil, contract.Conflict("promotion_requires_running_homologation", "Promoção exige a Homologação original em execução.", jsonx.O("environment", row.Environment, "status", row.Status))
	}
	before, err := e.deploymentContainerIdentityDigest(ctx, row)
	if err != nil {
		return nil, err
	}
	now := e.now().Unix()
	runtimeState, hasRuntime := e.store.GetRuntimeState(slug, "homologation")
	row.Environment = "production"
	row.UpdatedAt = now
	if err := e.store.PutDeployment(row); err != nil {
		return nil, contract.InternalFailure()
	}
	if hasRuntime && runtimeState.DeploymentID == deploymentID {
		runtimeState.Status = "promoted"
		runtimeState.UpdatedAt = now
		if err := e.store.PutRuntimeState(runtimeState); err != nil {
			return nil, contract.InternalFailure()
		}
		promoted := runtimeState
		promoted.Environment = "production"
		promoted.Status = state.StatusRunning
		if err := e.store.PutRuntimeState(promoted); err != nil {
			return nil, contract.InternalFailure()
		}
	}
	if err := e.store.AddPromotion(state.Promotion{
		DeploymentID: deploymentID, ProjectSlug: slug,
		FromEnvironment: "homologation", ToEnvironment: "production",
		SnapshotID: snapshotID, ContainerIdentityDigest: before, PromotedAt: now,
	}); err != nil {
		return nil, contract.InternalFailure()
	}
	updated, _ := e.store.GetDeployment(deploymentID)
	after, err := e.deploymentContainerIdentityDigest(ctx, updated)
	if err != nil {
		return nil, err
	}
	if !matchesDigest(before, after) {
		return nil, contract.BadGateway("promotion_container_identity_changed", "A promoção alterou a identidade dos containers homologados.", nil)
	}
	return jsonx.O(
		"ok", true,
		"deployment_id", deploymentID,
		"project_slug", slug,
		"from_environment", "homologation",
		"environment", "production",
		"snapshot_id", snapshotID,
		"snapshot_digest", snapshotDigest,
		"containerIdentityDigest", after,
		"containerIdsPreserved", true,
		"containersRecreated", false,
		"sameHomologatedDeployment", true,
		"promoted_at", now,
		"idempotent", false,
		"secretValuesIncluded", false,
	), nil
}

func (e *Executor) deploymentContainerIdentityDigest(ctx context.Context, row state.Deployment) (string, error) {
	services, err := DeploymentServices(row)
	if err != nil {
		return "", contract.InternalFailure()
	}
	pairs := [][]string{}
	for _, service := range services {
		name := contract.PyStr(service["container_name"])
		inspected, err := e.inspect(ctx, name)
		if err != nil {
			return "", err
		}
		if len(inspected) == 0 {
			return "", contract.Conflict("deployment_container_missing", "Container do deployment não foi localizado.", jsonx.O("container", name))
		}
		containerState := obj(inspected[0]["State"])
		if !contract.AsBool(containerState["Running"]) {
			return "", contract.Conflict("deployment_container_not_running", "Container do deployment não está em execução.", jsonx.O("container", name, "status", contract.PyStr(containerState["Status"])))
		}
		health := contract.PyStr(path(containerState, "Health", "Status"))
		if health != "" && health != "healthy" {
			return "", contract.Conflict("deployment_container_unhealthy", "Container do deployment não está saudável.", jsonx.O("container", name, "health", health))
		}
		pairs = append(pairs, []string{name, contract.PyStr(inspected[0]["Id"])})
	}
	if len(pairs) == 0 {
		return "", contract.Conflict("deployment_services_missing", "Deployment não possui containers para promoção.", nil)
	}
	sort.SliceStable(pairs, func(i, j int) bool { return pairs[i][0] < pairs[j][0] })
	return contract.DigestOf(pairs), nil
}
