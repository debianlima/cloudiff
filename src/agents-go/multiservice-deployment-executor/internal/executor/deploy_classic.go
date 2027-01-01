package executor

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"cloudiff.local/agents/multiservice-deployment-executor/internal/contract"
	"cloudiff.local/agents/multiservice-deployment-executor/internal/jsonx"
	"cloudiff.local/agents/multiservice-deployment-executor/internal/state"
)

// validatedRuntimeConfiguration mirrors _validated_runtime_configuration().
//
// The reference implementation raises ValueError for these failures and the
// HTTP layer turns them into the generic 500 (deployment_executor_failed). The
// Go port keeps that behaviour: these are plain errors, not *contract.Error.
func validatedRuntimeConfiguration(payload map[string]any) (validatedRuntime, error) {
	rawConfiguration, present := payload["runtimeConfiguration"]
	legacy := !present || rawConfiguration == nil
	var configuration map[string]any
	if legacy {
		public := obj(payload["variables"])
		digest := contract.PyStr(payload["variables_digest"])
		configuration = map[string]any{
			"project_slug":             contract.PyStr(payload["project_slug"]),
			"environment":              contract.PyStr(payload["environment"]),
			"job_id":                   contract.PyStr(payload["build_job_id"]),
			"publicRuntimeEnvironment": public,
			"secretRuntimeReferences":  map[string]any{},
			"runtimeEnvironmentDigest": digest,
			"environmentDigest":        digest,
			"secretValuesIncluded":     false,
		}
	} else {
		configuration = obj(rawConfiguration)
	}
	if value, present := configuration["secretValuesIncluded"]; !present || value != false {
		return validatedRuntime{}, fmt.Errorf("runtime_secret_contract_invalid")
	}
	project := contract.PyStr(payload["project_slug"])
	if project == "" {
		project = contract.PyStr(payload["projectSlug"])
	}
	environment := contract.PyStr(payload["environment"])
	buildJob := contract.PyStr(payload["build_job_id"])
	configurationProject := contract.PyStr(configuration["project_slug"])
	if configurationProject == "" {
		configurationProject = contract.PyStr(configuration["projectSlug"])
	}
	if configurationProject != project {
		return validatedRuntime{}, fmt.Errorf("runtime_project_binding_mismatch")
	}
	if contract.PyStr(configuration["environment"]) != environment {
		return validatedRuntime{}, fmt.Errorf("runtime_environment_binding_mismatch")
	}
	configurationJob := contract.PyStr(configuration["job_id"])
	if configurationJob == "" {
		configurationJob = contract.PyStr(configuration["buildJobId"])
	}
	if configurationJob != "" && configurationJob != buildJob {
		return validatedRuntime{}, fmt.Errorf("runtime_build_binding_mismatch")
	}
	public := obj(configuration["publicRuntimeEnvironment"])
	secret := obj(configuration["secretRuntimeReferences"])
	for _, values := range secret {
		if contract.AsBool(values) {
			return validatedRuntime{}, fmt.Errorf("secret_resolution_unavailable")
		}
	}
	normalized := map[string]map[string]string{}
	for service, rawValues := range public {
		values, ok := rawValues.(map[string]any)
		if !ok {
			return validatedRuntime{}, fmt.Errorf("invalid_public_runtime_environment")
		}
		normalized[service] = map[string]string{}
		for name, value := range values {
			if !contract.RuntimeEnvNamePattern.MatchString(name) {
				return validatedRuntime{}, fmt.Errorf("invalid_runtime_environment_name")
			}
			scalar, err := runtimeScalar(value)
			if err != nil {
				return validatedRuntime{}, err
			}
			normalized[service][name] = scalar
		}
	}
	runtimeDigest := contract.PyStr(configuration["runtimeEnvironmentDigest"])
	environmentDigest := contract.PyStr(configuration["environmentDigest"])
	buildEnvironmentDigest := contract.PyStr(configuration["buildEnvironmentDigest"])
	if !contract.SHA256Pattern.MatchString(runtimeDigest) || !contract.SHA256Pattern.MatchString(environmentDigest) {
		return validatedRuntime{}, fmt.Errorf("runtime_environment_digest_invalid")
	}
	if buildEnvironmentDigest != "" && !contract.SHA256Pattern.MatchString(buildEnvironmentDigest) {
		return validatedRuntime{}, fmt.Errorf("build_environment_digest_invalid")
	}
	if configurationJob == "" {
		configurationJob = buildJob
	}
	return validatedRuntime{
		Public:                 normalized,
		BuildEnvironmentDigest: buildEnvironmentDigest,
		RuntimeEnvironment:     runtimeDigest,
		EnvironmentDigest:      environmentDigest,
		BuildJobID:             configurationJob,
		Legacy:                 legacy,
	}, nil
}

type validatedRuntime struct {
	Public                 map[string]map[string]string
	BuildEnvironmentDigest string
	RuntimeEnvironment     string
	EnvironmentDigest      string
	BuildJobID             string
	Legacy                 bool
}

func runtimeScalar(value any) (string, error) {
	switch typed := value.(type) {
	case nil:
		return "", nil
	case bool:
		if typed {
			return "true", nil
		}
		return "false", nil
	case string:
		return typed, nil
	case json.Number:
		return string(typed), nil
	case float64:
		return strconv.FormatFloat(typed, 'g', -1, 64), nil
	default:
		return "", fmt.Errorf("runtime_environment_value_not_scalar")
	}
}

// applyRuntimeConfiguration mirrors _apply_runtime_configuration(): public
// runtime values are merged into services/variables and the digest recomputed.
func applyRuntimeConfiguration(payload map[string]any, configuration validatedRuntime) error {
	public := configuration.Public
	applications := arr(payload["applications"])
	applicationNames := map[string]bool{}
	for _, raw := range applications {
		if item, ok := raw.(map[string]any); ok {
			applicationNames[contract.PyStr(item["service"])] = true
		}
	}
	rawServices, hasServices := payload["services"]
	serviceNames := map[string]bool{}
	if hasServices && rawServices != nil {
		services, ok := rawServices.([]any)
		if !ok {
			if _, isNil := rawServices.(map[string]any); !isNil {
				return fmt.Errorf("invalid_deployment_services")
			}
			services = nil
		}
		for _, raw := range services {
			service, ok := raw.(map[string]any)
			if !ok {
				return fmt.Errorf("invalid_deployment_service")
			}
			name := contract.PyStr(service["name"])
			if name == "" {
				name = contract.PyStr(service["service"])
			}
			if name == "" {
				return fmt.Errorf("deployment_service_name_missing")
			}
			serviceNames[name] = true
			existing := obj(service["environment"])
			merged := map[string]string{}
			for key, value := range existing {
				scalar, err := runtimeScalar(value)
				if err != nil {
					return err
				}
				merged[key] = scalar
			}
			for key, value := range public[name] {
				merged[key] = value
			}
			environment := map[string]any{}
			for key, value := range merged {
				environment[key] = value
			}
			service["environment"] = environment
			labels := obj(service["labels"])
			labels["cloudiff.environment"] = contract.PyStr(payload["environment"])
			labels["cloudiff.environment.digest"] = configuration.EnvironmentDigest
			labels["cloudiff.runtime-environment.digest"] = configuration.RuntimeEnvironment
			labels["cloudiff.build.job"] = configuration.BuildJobID
			service["labels"] = labels
		}
	}
	known := map[string]bool{}
	for name := range serviceNames {
		known[name] = true
	}
	if len(known) == 0 {
		for name := range applicationNames {
			known[name] = true
		}
	}
	unknown := []string{}
	for name := range public {
		if !known[name] {
			unknown = append(unknown, name)
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		return fmt.Errorf("runtime_environment_unknown_service")
	}
	variables := obj(payload["variables"])
	for name := range known {
		existing := obj(variables[name])
		merged := map[string]string{}
		for key, value := range existing {
			scalar, err := runtimeScalar(value)
			if err != nil {
				return err
			}
			merged[key] = scalar
		}
		for key, value := range public[name] {
			merged[key] = value
		}
		next := map[string]any{}
		for key, value := range merged {
			next[key] = value
		}
		variables[name] = next
	}
	payload["variables"] = variables
	digest, err := contract.SHA256Hex(variables)
	if err != nil {
		return err
	}
	payload["variables_digest"] = digest
	return nil
}

// validateImageLabels mirrors validate_image_labels().
func (e *Executor) validateImageLabels(ctx context.Context, request contract.Request, app contract.Application) (jsonx.Object, error) {
	data, err := e.imageInspect(ctx, app.ImageID)
	if err != nil {
		return nil, err
	}
	config := obj(data["Config"])
	labels := obj(config["Labels"])
	expected := jsonx.O(
		"org.cloudiff.kind", "application",
		"org.cloudiff.project", request.ProjectSlug,
		"org.cloudiff.service", app.Service,
		"org.cloudiff.config-revision", strconv.Itoa(request.ConfigRevision),
		"org.cloudiff.config-digest", request.ConfigDigest,
		"org.cloudiff.toolchain-digest", request.ToolchainDigest,
		"org.cloudiff.archive-sha256", request.ArchiveSHA256,
		"org.cloudiff.application-digest", app.ApplicationDigest,
	)
	mismatch := jsonx.Object{}
	for _, field := range expected {
		actual := contract.PyStr(labels[field.Key])
		if actual != contract.PyStr(field.Value) {
			mismatch = append(mismatch, jsonx.Field{Key: field.Key, Value: jsonx.O(
				"expected", contract.PyStr(field.Value),
				"actual", actual,
			)})
		}
	}
	if len(mismatch) > 0 {
		return nil, contract.Conflict("image_label_mismatch", "A imagem não corresponde ao projeto, revisão ou archive aprovados.", jsonx.O(
			"service", app.Service,
			"mismatch", mismatch,
		))
	}
	user := contract.PyStr(config["User"])
	if user == "" || user == "0" || user == "root" || user == "0:0" {
		return nil, contract.Conflict("image_user_policy_failed", "A imagem não pode executar como root.", jsonx.O("service", app.Service, "user", user))
	}
	return jsonx.O("image_id", contract.PyStr(data["Id"]), "user", user, "labels", expected), nil
}

// ------------------------------------------------------- managed MongoDB ---

func managedDependencyContainerName(project, environment, name string) string {
	return "cloudif-managed-" + project + "-" + environment + "-" + name
}

func managedDependencyVolumeName(project, environment, name string) string {
	return "cloudif-data-" + project + "-" + environment + "-" + name
}

func randomToken(bytesCount int) string {
	buffer := make([]byte, bytesCount)
	if _, err := rand.Read(buffer); err != nil {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(buffer)
}

func (e *Executor) waitMongoDB(ctx context.Context, container string, timeout time.Duration) error {
	deadline := e.now().Add(timeout)
	last := "not-ready"
	for e.now().Before(deadline) {
		response := e.docker(ctx, 10*time.Second, "exec", container, "/usr/bin/mongo", "--quiet", "--host", "127.0.0.1", "--port", "27017", "--eval", "db.runCommand({ping:1}).ok")
		if response.OK() && strings.Contains(response.Stdout, "1") {
			return nil
		}
		output := response.Stderr
		if strings.TrimSpace(output) == "" {
			output = response.Stdout
		}
		if len(output) > 200 {
			output = output[len(output)-200:]
		}
		last = output
		e.sleep(e.cfg.HealthPollInterval)
	}
	return contract.Conflict("dependency_healthcheck_failed", "MongoDB gerenciado não ficou pronto.", jsonx.O("kind", "mongodb", "status", last))
}

func (e *Executor) mongoAuth(ctx context.Context, container, database, username, password string) error {
	script := "const d=db.getSiblingDB(_getEnv('CLOUDIF_MONGO_DATABASE'));if(!d.auth(_getEnv('CLOUDIF_MONGO_USER'),_getEnv('CLOUDIF_MONGO_PASSWORD')))throw new Error('application auth failed');if(d.runCommand({ping:1}).ok!==1)throw new Error('ping failed');"
	response := e.dockerEnv(ctx, map[string]string{
		"CLOUDIF_MONGO_DATABASE": database,
		"CLOUDIF_MONGO_USER":     username,
		"CLOUDIF_MONGO_PASSWORD": password,
	}, 30*time.Second, "exec", "--env", "CLOUDIF_MONGO_DATABASE", "--env", "CLOUDIF_MONGO_USER", "--env", "CLOUDIF_MONGO_PASSWORD", container, "/usr/bin/mongo", "--quiet", "--host", "127.0.0.1", "--port", "27017", "--eval", script)
	if !response.OK() {
		return contract.Conflict("dependency_credentials_mismatch", "A credencial aprovada não autentica no MongoDB persistente.", jsonx.O("kind", "mongodb", "database", database, "username", username))
	}
	return nil
}

func (e *Executor) ensureMongoDBDependency(ctx context.Context, request contract.Request, network string, dependency contract.Dependency) (jsonx.Object, map[string]string, error) {
	data, err := e.imageInspect(ctx, MongoDBImageRef)
	if err != nil {
		return nil, nil, err
	}
	config := obj(data["Config"])
	if !imageMatchesDigest(data, MongoDBImageID) || contract.PyStr(config["User"]) != "65532" {
		return nil, nil, contract.Conflict("dependency_image_validation_failed", "MongoDB gerenciado diverge da imagem homologada.", nil)
	}
	container := managedDependencyContainerName(request.ProjectSlug, request.Environment, dependency.Name)
	volume := managedDependencyVolumeName(request.ProjectSlug, request.Environment, dependency.Name)
	expectedLabels := jsonx.O(
		"org.cloudiff.managed-dependency", "mongodb",
		"org.cloudiff.project", request.ProjectSlug,
		"org.cloudiff.environment", request.Environment,
		"org.cloudiff.dependency", dependency.Name,
		"org.cloudiff.database", dependency.Database,
		"org.cloudiff.username", dependency.Username,
	)
	volumeInspect := e.docker(ctx, 30*time.Second, "volume", "inspect", volume)
	createdVolume := !volumeInspect.OK()
	if createdVolume {
		args := []string{"volume", "create"}
		for _, field := range expectedLabels {
			args = append(args, "--label", field.Key+"="+contract.PyStr(field.Value))
		}
		args = append(args, volume)
		if _, err := e.dockerChecked(ctx, 30*time.Second, args...); err != nil {
			return nil, nil, err
		}
	} else {
		rows, err := e.jsonRows(volumeInspect)
		if err != nil {
			return nil, nil, err
		}
		current := map[string]any{}
		if len(rows) > 0 {
			current = obj(rows[0]["Labels"])
		}
		mismatch := jsonx.Object{}
		for _, field := range expectedLabels {
			if contract.PyStr(current[field.Key]) != contract.PyStr(field.Value) {
				mismatch = append(mismatch, jsonx.Field{Key: field.Key, Value: jsonx.O("expected", contract.PyStr(field.Value), "actual", contract.PyStr(current[field.Key]))})
			}
		}
		if len(mismatch) > 0 {
			return nil, nil, contract.Conflict("dependency_volume_mismatch", "Volume persistente não corresponde ao projeto/ambiente aprovados.", jsonx.O("name", dependency.Name, "mismatch", mismatch))
		}
	}
	inspectRows, err := e.inspect(ctx, container)
	if err != nil {
		return nil, nil, err
	}
	createdContainer := len(inspectRows) == 0
	var containerID string
	if createdContainer {
		command := []string{
			"run", "-d", "--name", container,
			"--user", "65532:65532",
			"--network", network, "--network-alias", dependency.Name,
			"--restart", "unless-stopped",
			"--read-only",
			"--tmpfs", "/tmp:rw,noexec,nosuid,size=32m,uid=65532,gid=65532,mode=1777",
			"--mount", "type=volume,src=" + volume + ",dst=/data/db",
			"--cap-drop", "ALL",
			"--security-opt", "no-new-privileges",
			"--pids-limit", "256",
			"--memory", MongoDBMemoryLimit,
			"--cpus", "0.5",
		}
		for _, field := range expectedLabels {
			command = append(command, "--label", field.Key+"="+contract.PyStr(field.Value))
		}
		command = append(command, MongoDBImageRef, "--auth", "--bind_ip_all", "--port", "27017", "--dbpath", "/data/db", "--quiet")
		response, err := e.dockerChecked(ctx, 120*time.Second, command...)
		if err != nil {
			return nil, nil, err
		}
		containerID = strings.TrimSpace(response.Stdout)
	} else {
		row := inspectRows[0]
		current := labelsOf(row)
		mismatch := jsonx.Object{}
		for _, field := range expectedLabels {
			if contract.PyStr(current[field.Key]) != contract.PyStr(field.Value) {
				mismatch = append(mismatch, jsonx.Field{Key: field.Key, Value: jsonx.O("expected", contract.PyStr(field.Value), "actual", contract.PyStr(current[field.Key]))})
			}
		}
		volumeMatches := false
		for _, rawMount := range arr(row["Mounts"]) {
			mount := obj(rawMount)
			if contract.PyStr(mount["Type"]) == "volume" && contract.PyStr(mount["Name"]) == volume && contract.PyStr(mount["Destination"]) == "/data/db" {
				volumeMatches = true
			}
		}
		if contract.PyStr(row["Image"]) != contract.PyStr(data["Id"]) || len(mismatch) > 0 || !volumeMatches {
			return nil, nil, contract.Conflict("dependency_container_mismatch", "Container MongoDB persistente diverge do contrato aprovado.", jsonx.O("name", dependency.Name, "labelsMismatch", mismatch, "volumeMatch", volumeMatches))
		}
		containerID = contract.PyStr(row["Id"])
		if !contract.AsBool(path(row, "State", "Running")) {
			if _, err := e.dockerChecked(ctx, 60*time.Second, "start", container); err != nil {
				return nil, nil, err
			}
		}
		if _, present := obj(path(row, "NetworkSettings", "Networks"))[network]; !present {
			if _, err := e.dockerChecked(ctx, 30*time.Second, "network", "connect", "--alias", dependency.Name, network, container); err != nil {
				return nil, nil, err
			}
		}
	}
	if err := e.waitMongoDB(ctx, container, 60*time.Second); err != nil {
		return nil, nil, err
	}
	passwordName := dependency.VariableMap["password"]
	password := request.Variables[dependency.Service][passwordName]
	if createdVolume {
		adminPassword := randomToken(48)
		createAdmin := "db.getSiblingDB('admin').createUser({user:'cloudif_admin',pwd:_getEnv('CLOUDIF_MONGO_ADMIN_PASSWORD'),roles:[{role:'userAdminAnyDatabase',db:'admin'}]});"
		if _, err := e.dockerEnvChecked(ctx, map[string]string{"CLOUDIF_MONGO_ADMIN_PASSWORD": adminPassword}, 30*time.Second,
			"exec", "--env", "CLOUDIF_MONGO_ADMIN_PASSWORD", container, "/usr/bin/mongo", "--quiet", "--host", "127.0.0.1", "--port", "27017", "--eval", createAdmin); err != nil {
			return nil, nil, err
		}
		createUser := "const a=db.getSiblingDB('admin');if(!a.auth('cloudif_admin',_getEnv('CLOUDIF_MONGO_ADMIN_PASSWORD')))throw new Error('admin auth failed');db.getSiblingDB(_getEnv('CLOUDIF_MONGO_DATABASE')).createUser({user:_getEnv('CLOUDIF_MONGO_USER'),pwd:_getEnv('CLOUDIF_MONGO_PASSWORD'),roles:[{role:'readWrite',db:_getEnv('CLOUDIF_MONGO_DATABASE')}]});"
		if _, err := e.dockerEnvChecked(ctx, map[string]string{
			"CLOUDIF_MONGO_ADMIN_PASSWORD": adminPassword,
			"CLOUDIF_MONGO_DATABASE":       dependency.Database,
			"CLOUDIF_MONGO_USER":           dependency.Username,
			"CLOUDIF_MONGO_PASSWORD":       password,
		}, 30*time.Second, "exec", "--env", "CLOUDIF_MONGO_ADMIN_PASSWORD", "--env", "CLOUDIF_MONGO_DATABASE", "--env", "CLOUDIF_MONGO_USER", "--env", "CLOUDIF_MONGO_PASSWORD", container, "/usr/bin/mongo", "--quiet", "--host", "127.0.0.1", "--port", "27017", "--eval", createUser); err != nil {
			return nil, nil, err
		}
	}
	if err := e.mongoAuth(ctx, container, dependency.Database, dependency.Username, password); err != nil {
		return nil, nil, err
	}
	mapping := dependency.VariableMap
	bindings := map[string]string{
		mapping["host"]:     dependency.Name,
		mapping["port"]:     "27017",
		mapping["database"]: dependency.Database,
		mapping["username"]: dependency.Username,
	}
	names := []string{mapping["host"], mapping["port"], mapping["database"], mapping["username"], mapping["password"]}
	sort.Strings(names)
	safe := jsonx.O(
		"kind", "mongodb",
		"name", dependency.Name,
		"service", dependency.Service,
		"database", dependency.Database,
		"username", dependency.Username,
		"image_id", MongoDBImageID,
		"container_name", container,
		"container_id", containerID,
		"volume_name", volume,
		"user", "65532",
		"port", 27017,
		"published_ports", []any{},
		"persistent", true,
		"variable_names", names,
		"created_container", createdContainer,
		"created_volume", createdVolume,
	)
	return safe, bindings, nil
}

// ---------------------------------------------------------------- deploy ---

// CreateDeployment mirrors create_deployment() (POST /v1/deployments).
func (e *Executor) CreateDeployment(ctx context.Context, payload map[string]any) (result any, err error) {
	if err := e.acquire(ctx); err != nil {
		return nil, err
	}
	defer e.release()
	e.metrics.IncProcess("deployment")

	configuration, err := validatedRuntimeConfiguration(payload)
	if err != nil {
		return nil, err
	}
	if err := applyRuntimeConfiguration(payload, configuration); err != nil {
		return nil, err
	}
	request, err := contract.NormalizePayload(payload)
	if err != nil {
		return nil, err
	}
	now := e.now().Unix()
	if existing, ok := e.store.GetDeployment(request.DeploymentID); ok {
		if existing.PlanDigest == request.DeploymentPlanDigest && existing.VariablesDigest == request.VariablesDigest && existing.Status == state.StatusRunning {
			e.metrics.IncIdempotent()
			result, err := e.StatusDeployment(ctx, request.DeploymentID)
			if err != nil {
				return nil, err
			}
			return result.Set("idempotent", true), nil
		}
		return nil, contract.Conflict("deployment_id_conflict", "deployment_id já foi usado por outro plano.", nil)
	}

	validations := map[string]jsonx.Object{}
	for _, app := range request.Applications {
		validation, err := e.validateImageLabels(ctx, request, app)
		if err != nil {
			return nil, err
		}
		validations[app.Service] = validation
	}
	network := contract.NetworkName(request.DeploymentID)
	if _, err := e.dockerChecked(ctx, 30*time.Second, "network", "create",
		"--label", "org.cloudiff.deployment="+request.DeploymentID,
		"--label", "org.cloudiff.environment="+request.Environment,
		network); err != nil {
		return nil, err
	}

	services := []jsonx.Object{}
	safeDependencies := []jsonx.Object{}
	// Mirrors the try/except around create_deployment: any failure after the
	// network exists cleans orphan resources and persists the failed record.
	defer func() {
		if err == nil {
			return
		}
		e.cleanupResources(ctx, request.DeploymentID, dependencyContainers(safeDependencies))
		e.persistFailedDeployment(request, "[]", errorDetail(err), now)
	}()

	for _, dependency := range request.Dependencies {
		safe, bindings, err := e.ensureMongoDBDependency(ctx, request, network, dependency)
		if err != nil {
			return nil, err
		}
		safeDependencies = append(safeDependencies, safe)
		target := dependency.Service
		collisions := []string{}
		for name := range bindings {
			if _, exists := request.Variables[target][name]; exists {
				collisions = append(collisions, name)
			}
		}
		if len(collisions) > 0 {
			sort.Strings(collisions)
			return nil, contract.Conflict("dependency_variable_collision", "Bindings gerados colidem com variáveis do serviço.", jsonx.O("name", dependency.Name, "variables", collisions))
		}
		for name, value := range bindings {
			request.Variables[target][name] = value
		}
	}

	for _, app := range request.Applications {
		service := app.Service
		name := contract.ContainerName(request.DeploymentID, service)
		variables := map[string]string{}
		for key, value := range request.Variables[service] {
			variables[key] = value
		}
		for key, value := range map[string]string{
			"CLOUDIF_PROJECT_SLUG":    request.ProjectSlug,
			"CLOUDIF_ENVIRONMENT":     request.Environment,
			"CLOUDIF_CONFIG_REVISION": strconv.Itoa(request.ConfigRevision),
			"CLOUDIF_BUILD_JOB_ID":    request.BuildJobID,
			"CLOUDIF_DEPLOYMENT_ID":   request.DeploymentID,
			"CLOUDIF_SERVICE":         service,
		} {
			variables[key] = value
		}
		envPath, err := e.envFile(request.DeploymentID, service, variables)
		if err != nil {
			return nil, err
		}
		command := []string{
			"run", "-d", "--name", name,
			"--network", network, "--network-alias", service,
			"--restart", "unless-stopped",
			"--read-only",
			"--tmpfs", "/tmp:rw,noexec,nosuid,size=64m",
			"--cap-drop", "ALL",
			"--security-opt", "no-new-privileges",
			"--pids-limit", "256",
			"--memory", "512m",
			"--cpus", "1.0",
			"-p", fmt.Sprintf("127.0.0.1::%d", app.Port),
			"--env-file", envPath,
			"--label", "org.cloudiff.deployment=" + request.DeploymentID,
			"--label", "org.cloudiff.environment=" + request.Environment,
			"--label", "org.cloudiff.project=" + request.ProjectSlug,
			"--label", "org.cloudiff.service=" + service,
			app.ImageID,
		}
		response, err := e.dockerChecked(ctx, 120*time.Second, command...)
		_ = removeIfExists(envPath)
		if err != nil {
			return nil, err
		}
		hostPort, err := e.assignedPort(ctx, name, app.Port)
		if err != nil {
			return nil, err
		}
		dependencyNames := []string{}
		for _, safe := range safeDependencies {
			if value, _ := safe.Get("service"); contract.PyStr(value) == service {
				container, _ := safe.Get("container_name")
				dependencyNames = append(dependencyNames, contract.PyStr(container))
			}
		}
		names := make([]string, 0, len(variables))
		for key := range variables {
			names = append(names, key)
		}
		sort.Strings(names)
		record := jsonx.O(
			"service", app.Service,
			"image_id", app.ImageID,
			"application_digest", app.ApplicationDigest,
			"port", app.Port,
			"healthcheck", app.Healthcheck,
			"container_name", name,
			"container_id", strings.TrimSpace(response.Stdout),
			"host_port", hostPort,
			"image_validation", validations[service],
			"variable_names", names,
			"dependency_containers", dependencyNames,
		)
		services = append(services, record)
	}

	health := jsonx.Object{}
	failed := jsonx.Object{}
	for _, service := range services {
		name, _ := service.Get("container_name")
		port, _ := service.Get("host_port")
		healthPath, _ := service.Get("healthcheck")
		portValue, _ := contract.AsInt(port)
		probeResult := e.probe(ctx, portValue, contract.PyStr(healthPath), 90*time.Second)
		health = append(health, jsonx.Field{Key: contract.PyStr(name), Value: probeResult})
		if ok, _ := probeResult.Get("ok"); !contract.AsBool(ok) {
			failed = append(failed, jsonx.Field{Key: contract.PyStr(name), Value: probeResult})
		}
	}
	if len(failed) > 0 {
		return nil, contract.Conflict("deployment_healthcheck_failed", "Um ou mais serviços não ficaram prontos.", failed)
	}

	safeServices := []jsonx.Object{}
	for _, service := range services {
		safe := jsonx.Object{}
		for _, field := range service {
			if field.Key == "host_port" || field.Key == "image_validation" {
				continue
			}
			safe = append(safe, field)
		}
		safeServices = append(safeServices, safe)
	}
	servicesRaw, err := jsonx.Marshal(services)
	if err != nil {
		return nil, contract.InternalFailure()
	}
	routesRaw, err := jsonx.Marshal(request.Routes)
	if err != nil {
		return nil, contract.InternalFailure()
	}
	record := state.Deployment{
		DeploymentID:    request.DeploymentID,
		ProjectSlug:     request.ProjectSlug,
		Environment:     request.Environment,
		BuildJobID:      request.BuildJobID,
		PlanDigest:      request.DeploymentPlanDigest,
		BuildPlanDigest: request.BuildPlanDigest,
		ConfigRevision:  request.ConfigRevision,
		ConfigDigest:    request.ConfigDigest,
		ToolchainDigest: request.ToolchainDigest,
		ArchiveSHA256:   request.ArchiveSHA256,
		VariablesDigest: request.VariablesDigest,
		Status:          state.StatusRunning,
		Services:        servicesRaw,
		Routes:          routesRaw,
		Error:           json.RawMessage("{}"),
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	if err := e.store.PutDeployment(record); err != nil {
		return nil, contract.InternalFailure()
	}
	if err := e.recordRuntimeState(runtimeStateRequest{
		ProjectSlug: request.ProjectSlug, Environment: request.Environment,
		DeploymentID: request.DeploymentID, ConfigRevision: request.ConfigRevision,
		ConfigDigest: request.ConfigDigest, ToolchainDigest: request.ToolchainDigest,
		BuildJobID: request.BuildJobID, VariablesDigest: request.VariablesDigest,
		Variables: request.Variables,
	}, runtimeConfiguration{
		BuildEnvironmentDigest:   configuration.BuildEnvironmentDigest,
		RuntimeEnvironmentDigest: configuration.RuntimeEnvironment,
		EnvironmentDigest:        configuration.EnvironmentDigest,
		BuildJobID:               configuration.BuildJobID,
	}, state.StatusRunning); err != nil {
		return nil, contract.InternalFailure()
	}
	dependencies := []jsonx.Object{}
	for _, safe := range safeDependencies {
		trimmed := jsonx.Object{}
		for _, field := range safe {
			if field.Key == "container_id" || field.Key == "created_container" || field.Key == "created_volume" {
				continue
			}
			trimmed = append(trimmed, field)
		}
		dependencies = append(dependencies, trimmed)
	}
	return jsonx.O(
		"ok", true,
		"deployment_id", request.DeploymentID,
		"project_slug", request.ProjectSlug,
		"environment", request.Environment,
		"build_job_id", request.BuildJobID,
		"status", "running",
		"services", safeServices,
		"dependencies", dependencies,
		"routes", request.Routes,
		"health", health,
		"created_at", now,
		"network_internal", false,
		"ports_loopback_only", true,
		"dependency_ports_published", false,
		"persistent_dependencies", len(safeDependencies) > 0,
		"read_only", true,
		"capabilities_dropped", true,
		"variables_digest", request.VariablesDigest,
		"variable_values_returned", false,
		"secrets_persisted", false,
		"idempotent", false,
	), nil
}

func dependencyContainers(dependencies []jsonx.Object) []string {
	names := []string{}
	for _, dependency := range dependencies {
		if value, ok := dependency.Get("container_name"); ok {
			names = append(names, contract.PyStr(value))
		}
	}
	return names
}

func removeIfExists(path string) error {
	if path == "" {
		return nil
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func (e *Executor) persistFailedDeployment(request contract.Request, services string, detail jsonx.Object, now int64) {
	rawDetail, err := jsonx.Marshal(detail)
	if err != nil {
		rawDetail = []byte(`{"code":"deployment_create_failed"}`)
	}
	rawRoutes, err := jsonx.Marshal(request.Routes)
	if err != nil {
		rawRoutes = []byte("[]")
	}
	_ = e.store.PutDeployment(state.Deployment{
		DeploymentID:    request.DeploymentID,
		ProjectSlug:     request.ProjectSlug,
		Environment:     request.Environment,
		BuildJobID:      request.BuildJobID,
		PlanDigest:      request.DeploymentPlanDigest,
		BuildPlanDigest: request.BuildPlanDigest,
		ConfigRevision:  request.ConfigRevision,
		ConfigDigest:    request.ConfigDigest,
		ToolchainDigest: request.ToolchainDigest,
		ArchiveSHA256:   request.ArchiveSHA256,
		VariablesDigest: request.VariablesDigest,
		Status:          state.StatusFailed,
		Services:        json.RawMessage(services),
		Routes:          json.RawMessage(rawRoutes),
		Error:           json.RawMessage(rawDetail),
		CreatedAt:       now,
		UpdatedAt:       now,
	})
}
