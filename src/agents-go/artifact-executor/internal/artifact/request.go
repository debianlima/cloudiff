package artifact

import (
	"context"
	"fmt"
	"sort"
	"strings"
)

// Hook is one toolchain hook step.
type Hook struct {
	Phase string
	Path  string
}

// Service is a normalized build service.
type Service struct {
	Name         string
	Path         string
	Runtime      string
	Version      *string
	Install      []string
	Build        []string
	Start        []string
	Publish      *string
	Port         *int
	Healthcheck  *string
	Hooks        []Hook
	ExcludePaths []string
	Policy       map[string]any
}

func (s Service) json() map[string]any {
	hooks := make([]any, 0, len(s.Hooks))
	for _, hook := range s.Hooks {
		hooks = append(hooks, map[string]any{"phase": hook.Phase, "path": hook.Path})
	}
	excluded := make([]any, 0, len(s.ExcludePaths))
	for _, item := range s.ExcludePaths {
		excluded = append(excluded, item)
	}
	var install, build, start any
	if s.Install != nil {
		install = toAnyList(s.Install)
	}
	if s.Build != nil {
		build = toAnyList(s.Build)
	}
	if s.Start != nil {
		start = toAnyList(s.Start)
	}
	var port any
	if s.Port != nil {
		port = *s.Port
	}
	return map[string]any{
		"name":         s.Name,
		"path":         s.Path,
		"runtime":      s.Runtime,
		"version":      optString(s.Version),
		"install":      install,
		"build":        build,
		"start":        start,
		"publish":      optString(s.Publish),
		"port":         port,
		"healthcheck":  optString(s.Healthcheck),
		"hookSteps":    hooks,
		"excludePaths": excluded,
		"policy":       s.Policy,
	}
}

// Request is the normalized multiservice build request.
type Request struct {
	JobID                 string
	ProjectSlug           string
	Ref                   string
	ArchiveSHA256         string
	ConfigRevision        int
	ConfigDigest          string
	ToolchainDigest       string
	PlanDigest            string
	Environment           string
	TraceID               string
	Services              []Service
	Toolchain             map[string]any
	Validations           []map[string]any
	ActiveToolchainImages map[string]map[string]any
	Payload               map[string]any
}

func (r *Request) serviceNames() map[string]struct{} {
	names := make(map[string]struct{}, len(r.Services))
	for _, service := range r.Services {
		names[service.Name] = struct{}{}
	}
	return names
}

// pyInt reproduces Python's int(value or 0) for the accepted shapes.
func pyInt(value any) (int, *ValueError) {
	if value == nil {
		return 0, nil
	}
	if text, ok := value.(string); ok {
		trimmed := strings.TrimSpace(text)
		if trimmed == "" {
			return 0, nil
		}
		if parsed, valid := intValue(trimmed); valid {
			return parsed, nil
		}
		return 0, valueError("invalid literal for int() with base 10: '%s'", text)
	}
	if parsed, valid := intValue(value); valid {
		return parsed, nil
	}
	if boolean, ok := value.(bool); ok {
		if boolean {
			return 1, nil
		}
		return 0, nil
	}
	return 0, valueError("invalid literal for int() with base 10: '%s'", textValue(value))
}

// runtimePolicy mirrors runtime_policy(), with one catalog override: runtime
// versions marked blocked in the deployed catalog (for example node 24) are
// reported blocked. See CONTRACT.md, difference D-3.
func (e *Engine) runtimePolicy(runtime string, version *string) map[string]any {
	policy := baseRuntimePolicy(runtime, version, e.opts.StaticPolicyBase, e.opts.Node24Builder, e.opts.Node24Runtime)
	if catalog, err := e.catalog(); err == nil {
		blocked := mapAt(catalog, "blockedRuntimes", runtime)
		blockedForVersion, _ := objValue(blocked)
		entry, ok := blockedForVersion[textValue(optString(version))].(map[string]any)
		if ok && textValue(entry["status"]) == "blocked" {
			reason := textValue(entry["reason"])
			if reason == "" {
				reason = "security_scan_failed"
			}
			return map[string]any{"status": "blocked", "reason": reason}
		}
	}
	return policy
}

func baseRuntimePolicy(runtime string, version *string, staticBase, nodeBuilder, nodeRuntime string) map[string]any {
	versionText := textValue(optString(version))
	switch {
	case runtime == "static":
		return map[string]any{"status": "ready", "builder": staticBase, "runtimeImage": staticBase, "reason": "approved_static_digest"}
	case runtime == "node" && versionText == "24":
		return map[string]any{"status": "ready", "builder": nodeBuilder, "runtimeImage": nodeRuntime, "reason": "node24_homologated"}
	case runtime == "node":
		return map[string]any{"status": "blocked", "reason": "node_version_not_homologated", "allowedVersions": []any{"24"}}
	case runtime == "php":
		return map[string]any{"status": "blocked", "reason": "php_base_failed_security_scan", "scannerCounts": map[string]any{"HIGH": 17, "CRITICAL": 1}}
	case runtime == "docker" || runtime == "compose":
		return map[string]any{"status": "blocked", "reason": "custom_container_policy_not_enabled_in_phase4"}
	default:
		return map[string]any{"status": "blocked", "reason": "runtime_not_supported"}
	}
}

// normalizeServices mirrors normalize_services().
func (e *Engine) normalizeServices(value any) ([]Service, error) {
	raw, ok := arrValue(value)
	if !ok || len(raw) == 0 || len(raw) > e.opts.MaxServices {
		return nil, artifactError("invalid_services", fmt.Sprintf("services deve conter entre 1 e %d serviços.", e.opts.MaxServices), "services", 422, nil)
	}
	services := make([]Service, 0, len(raw))
	names := map[string]struct{}{}
	ports := map[int]string{}
	for index, item := range raw {
		field := "services." + itoa(index)
		object, ok := objValue(item)
		if !ok {
			return nil, artifactError("invalid_service", "Cada serviço deve ser um objeto.", field, 422, nil)
		}
		name := strings.TrimSpace(textValue(object["name"]))
		runtime := strings.ToLower(strings.TrimSpace(textValue(object["runtime"])))
		if !serviceRe.MatchString(name) {
			return nil, artifactError("invalid_service_name", "O nome do serviço é inválido ou duplicado.", field+".name", 422, nil)
		}
		if _, duplicate := names[name]; duplicate {
			return nil, artifactError("invalid_service_name", "O nome do serviço é inválido ou duplicado.", field+".name", 422, nil)
		}
		names[name] = struct{}{}
		pathValue, pathErr := safeRel(object["path"], field+".path", true)
		if pathErr != nil {
			return nil, pathErr
		}
		var publish *string
		if value, present := object["publish"]; present && value != nil {
			resolved, err := safeRel(value, field+".publish", true)
			if err != nil {
				return nil, err
			}
			publish = strPtr(resolved)
		}
		versionText := textValue(object["version"])
		var version *string
		if versionText != "" {
			version = strPtr(versionText)
		}
		var port *int
		if object["port"] != nil {
			parsed, err := pyInt(object["port"])
			if err != nil {
				return nil, err
			}
			if parsed != 0 {
				if parsed < 1024 || parsed > 65535 {
					return nil, artifactError("invalid_port", "A porta deve estar entre 1024 e 65535.", field+".port", 422, nil)
				}
				if owner, duplicate := ports[parsed]; duplicate {
					return nil, artifactError("duplicate_internal_port", fmt.Sprintf("A porta %d também pertence a %s.", parsed, owner), field+".port", 422, nil)
				}
				ports[parsed] = name
				port = &parsed
			}
		}
		hooks, err := e.normalizeHooks(object, field)
		if err != nil {
			return nil, err
		}
		install, commandErr := normalizeCommand(object["install"], field+".install")
		if commandErr != nil {
			return nil, commandErr
		}
		build, commandErr := normalizeCommand(object["build"], field+".build")
		if commandErr != nil {
			return nil, commandErr
		}
		start, commandErr := normalizeCommand(object["start"], field+".start")
		if commandErr != nil {
			return nil, commandErr
		}
		var healthcheck *string
		if text := textValue(object["healthcheck"]); text != "" {
			healthcheck = strPtr(text)
		}
		excluded, err := e.normalizeExcludePaths(object["excludePaths"], field+".excludePaths")
		if err != nil {
			return nil, err
		}
		service := Service{
			Name: name, Path: pathValue, Runtime: runtime, Version: version,
			Install: install, Build: build, Start: start, Publish: publish, Port: port,
			Healthcheck: healthcheck, Hooks: hooks, ExcludePaths: excluded,
		}
		service.Policy = e.runtimePolicy(service.Runtime, service.Version)
		services = append(services, service)
	}
	return services, nil
}

func (e *Engine) normalizeHooks(object map[string]any, field string) ([]Hook, error) {
	raw := object["hookSteps"]
	if raw == nil {
		raw = object["hookScripts"]
	}
	if raw == nil {
		return nil, nil
	}
	items, ok := arrValue(raw)
	if !ok || len(items) > e.opts.MaxHooks {
		return nil, artifactError("invalid_hooks", fmt.Sprintf("hookSteps deve ser uma lista com até %d itens.", e.opts.MaxHooks), field+".hookSteps", 422, nil)
	}
	hooks := make([]Hook, 0, len(items))
	for _, item := range items {
		if nested, ok := objValue(item); ok {
			phase := strings.TrimSpace(textValue(nested["phase"]))
			if phase != "preBuild" && phase != "postBuild" {
				return nil, artifactError("invalid_hook_phase", "O hook deve usar preBuild ou postBuild.", field+".hookSteps", 422, nil)
			}
			path, err := safeRel(nested["path"], field+".hookSteps", true)
			if err != nil {
				return nil, err
			}
			hooks = append(hooks, Hook{Phase: phase, Path: path})
			continue
		}
		path, err := safeRel(item, field+".hookScripts", true)
		if err != nil {
			return nil, err
		}
		hooks = append(hooks, Hook{Phase: "preBuild", Path: path})
	}
	return hooks, nil
}

func (e *Engine) normalizeExcludePaths(value any, field string) ([]string, error) {
	if value == nil {
		return nil, nil
	}
	items, ok := arrValue(value)
	if !ok {
		return nil, artifactError("invalid_exclude_paths", "excludePaths deve ser uma lista de caminhos.", field, 422, nil)
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		path, err := safeRel(item, field, true)
		if err != nil {
			return nil, err
		}
		out = append(out, path)
	}
	return out, nil
}

var requiredRequestFields = []string{
	"job_id", "project_slug", "ref", "archive_sha256", "config_revision",
	"config_digest", "toolchain_digest", "plan_digest", "services", "trace_id",
}

// validateRequest mirrors validate_request().
func (e *Engine) validateRequest(ctx context.Context, payload map[string]any) (*Request, error) {
	if payload == nil {
		return nil, artifactError("invalid_request", "A solicitação deve ser um objeto.", "", 400, nil)
	}
	missing := make([]string, 0)
	for _, field := range requiredRequestFields {
		if _, present := payload[field]; !present {
			missing = append(missing, field)
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return nil, artifactError("required_field_missing", "Campos obrigatórios estão ausentes.", "", 400, map[string]any{"missing": toAnyList(missing)})
	}
	slug := strings.TrimSpace(textValue(payload["project_slug"]))
	ref := strings.TrimSpace(textValue(payload["ref"]))
	archiveSHA := strings.ToLower(strings.TrimSpace(textValue(payload["archive_sha256"])))
	configDigest := strings.ToLower(strings.TrimSpace(textValue(payload["config_digest"])))
	toolchainDigest := strings.ToLower(strings.TrimSpace(textValue(payload["toolchain_digest"])))
	planDigest := strings.ToLower(strings.TrimSpace(textValue(payload["plan_digest"])))
	jobID := strings.TrimSpace(textValue(payload["job_id"]))
	traceID := strings.TrimSpace(textValue(payload["trace_id"]))
	if !slugRe.MatchString(slug) {
		return nil, artifactError("invalid_project_slug", "project_slug é inválido.", "project_slug", 400, nil)
	}
	if !refRe.MatchString(ref) || strings.Contains(ref, "..") || strings.HasPrefix(ref, "/") || strings.HasSuffix(ref, "/") {
		return nil, artifactError("invalid_ref", "ref deve ser uma referência relativa.", "ref", 400, nil)
	}
	for _, digest := range []struct{ field, value string }{
		{"archive_sha256", archiveSHA}, {"config_digest", configDigest},
		{"toolchain_digest", toolchainDigest}, {"plan_digest", planDigest},
	} {
		if !shaRe.MatchString(digest.value) {
			return nil, artifactError("invalid_digest", fmt.Sprintf("%s deve ter 64 caracteres hexadecimais.", digest.field), digest.field, 400, nil)
		}
	}
	if !jobRe.MatchString(jobID) || traceID == "" || len(traceID) > 128 {
		return nil, artifactError("invalid_job_identity", "job_id ou trace_id é inválido.", "", 400, nil)
	}
	revision, revisionErr := pyInt(payload["config_revision"])
	if revisionErr != nil {
		return nil, revisionErr
	}
	if revision < 1 {
		return nil, artifactError("configuration_required", "O projeto precisa de uma configuração aprovada antes do build.", "config_revision", 422, nil)
	}
	services, err := e.normalizeServices(payload["services"])
	if err != nil {
		return nil, err
	}
	toolchain, ok := objValue(payload["toolchain"])
	if payload["toolchain"] != nil && !ok {
		return nil, artifactError("invalid_toolchain", "toolchain deve ser um objeto.", "toolchain", 400, nil)
	}
	if toolchain == nil {
		toolchain = map[string]any{}
	}
	environment := strings.ToLower(strings.TrimSpace(textValue(payload["environment"])))
	if environment == "" {
		environment = "development"
	}
	switch environment {
	case "development", "preview", "homologation", "production":
	default:
		return nil, artifactError("invalid_environment", "environment deve ser development, preview, homologation ou production.", "environment", 400, nil)
	}
	activeRaw := payload["activeToolchainImages"]
	active := map[string]map[string]any{}
	if activeRaw != nil {
		activeMap, ok := objValue(activeRaw)
		if !ok {
			return nil, artifactError("invalid_active_toolchain_images", "activeToolchainImages deve ser um objeto.", "activeToolchainImages", 400, nil)
		}
		for name, value := range activeMap {
			item, ok := objValue(value)
			if !ok {
				item = map[string]any{}
			}
			active[name] = item
		}
	}
	names := map[string]struct{}{}
	for _, service := range services {
		names[service.Name] = struct{}{}
	}
	unknown := make([]string, 0)
	for name := range active {
		if _, found := names[name]; !found {
			unknown = append(unknown, name)
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		return nil, artifactError("unknown_active_toolchain_service", "A ativação contém serviço inexistente no plano.", "activeToolchainImages", 400, toAnyList(unknown))
	}

	catalog, err := e.catalog()
	if err != nil {
		return nil, err
	}
	blocked := []any{}
	for _, service := range services {
		if textValue(service.Policy["status"]) != "ready" {
			entry := map[string]any{"service": service.Name}
			for key, value := range service.Policy {
				entry[key] = value
			}
			blocked = append(blocked, entry)
		}
	}
	validations := make([]map[string]any, 0, len(services))
	for _, service := range services {
		validation, err := validateToolchain(ctx, toolchain, service.Runtime, service.Version, "", catalog, e.checker)
		if err != nil {
			return nil, err
		}
		entry := map[string]any{"service": service.Name}
		for key, value := range validation {
			entry[key] = value
		}
		validations = append(validations, entry)
		for _, issue := range toAnyListOfMaps(validation["blockers"]) {
			blocker, ok := objValue(issue)
			if !ok {
				continue
			}
			merged := map[string]any{"service": service.Name}
			for key, value := range blocker {
				merged[key] = value
			}
			blocked = append(blocked, merged)
		}
	}
	if len(blocked) > 0 {
		return nil, artifactError("runtime_policy_blocked", "Um ou mais serviços ou itens da toolchain não possuem política homologada.", "services", 422, blocked)
	}
	return &Request{
		JobID: jobID, ProjectSlug: slug, Ref: ref, ArchiveSHA256: archiveSHA,
		ConfigRevision: revision, ConfigDigest: configDigest,
		ToolchainDigest: toolchainDigest, PlanDigest: planDigest,
		Environment: environment, TraceID: traceID,
		Services: services, Toolchain: toolchain, Validations: validations,
		ActiveToolchainImages: active, Payload: payload,
	}, nil
}

// serviceEffectiveEnvironment mirrors service_effective_environment().
func serviceEffectiveEnvironment(request *Request, serviceName string) (map[string]any, error) {
	effective, ok := objValue(request.Payload["effectiveEnvironment"])
	if !ok || boolValue(effective["secretValuesIncluded"]) {
		return nil, artifactError("effective_environment_contract_invalid", "O ambiente efetivo não possui contrato seguro.", "effectiveEnvironment", 422, nil)
	}
	services := request.serviceNames()
	if _, found := services[serviceName]; !found {
		return nil, artifactError("effective_environment_service_unknown", "O serviço não pertence ao plano de build.", "effectiveEnvironment", 422, nil)
	}
	result := map[string]any{
		"publicBuildEnvironment":   map[string]any{},
		"publicRuntimeEnvironment": map[string]any{},
		"secretBuildReferences":    map[string]any{},
		"secretRuntimeReferences":  map[string]any{},
		"buildEnvironmentDigest":   textValue(effective["buildEnvironmentDigest"]),
		"runtimeEnvironmentDigest": textValue(effective["runtimeEnvironmentDigest"]),
		"environmentDigest":        textValue(effective["environmentDigest"]),
		"secretValuesIncluded":     false,
	}
	for _, field := range []string{"buildEnvironmentDigest", "runtimeEnvironmentDigest", "environmentDigest"} {
		if !shaRe.MatchString(textValue(result[field])) {
			return nil, artifactError("effective_environment_digest_invalid", fmt.Sprintf("%s é inválido.", field), "effectiveEnvironment", 422, nil)
		}
	}
	for _, field := range []string{"publicBuildEnvironment", "publicRuntimeEnvironment"} {
		mapping, ok := objValue(effective[field])
		if effective[field] != nil && !ok {
			return nil, artifactError("effective_environment_contract_invalid", fmt.Sprintf("%s deve ser um objeto.", field), "effectiveEnvironment", 422, nil)
		}
		values, ok := objValue(mapping[serviceName])
		if mapping[serviceName] != nil && !ok {
			return nil, artifactError("effective_environment_contract_invalid", fmt.Sprintf("%s.%s deve ser um objeto.", field, serviceName), "effectiveEnvironment", 422, nil)
		}
		target := result[field].(map[string]any)
		for name, value := range values {
			if !envNameRe.MatchString(name) {
				return nil, artifactError("invalid_environment_name", "Nome de variável de ambiente inválido.", "effectiveEnvironment", 422, nil)
			}
			scalar, err := environmentScalar(value)
			if err != nil {
				return nil, err
			}
			target[name] = scalar
		}
	}
	for _, field := range []string{"secretBuildReferences", "secretRuntimeReferences"} {
		mapping, ok := objValue(effective[field])
		if effective[field] != nil && !ok {
			return nil, artifactError("effective_environment_contract_invalid", fmt.Sprintf("%s deve ser um objeto.", field), "effectiveEnvironment", 422, nil)
		}
		values, ok := objValue(mapping[serviceName])
		if mapping[serviceName] != nil && !ok {
			return nil, artifactError("effective_environment_contract_invalid", fmt.Sprintf("%s.%s deve ser um objeto.", field, serviceName), "effectiveEnvironment", 422, nil)
		}
		target := result[field].(map[string]any)
		for name, reference := range values {
			if !envNameRe.MatchString(name) || !secretRefRe.MatchString(textValue(reference)) {
				return nil, artifactError("invalid_secret_reference", "Referência de segredo inválida; use uma referência opaca homologada.", "effectiveEnvironment", 422, nil)
			}
			target[name] = textValue(reference)
		}
	}
	if len(result["secretBuildReferences"].(map[string]any)) > 0 {
		return nil, artifactError("build_secret_injection_unavailable", "Segredos de build ainda não possuem injeção efêmera homologada e o build foi bloqueado.", "effectiveEnvironment", 422, nil)
	}
	return result, nil
}

func environmentScalar(value any) (string, error) {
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
	default:
		if number, ok := intValue(typed); ok {
			return itoa(number), nil
		}
		if text, ok := typed.(float64); ok {
			return fmt.Sprintf("%v", text), nil
		}
		return "", artifactError("invalid_public_environment_value", "Variáveis públicas de build e runtime devem conter somente valores escalares.", "effectiveEnvironment", 422, nil)
	}
}
