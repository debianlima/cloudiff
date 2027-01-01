package artifact

import (
	"context"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// validateToolchainArchive mirrors validate_toolchain_archive(): it fetches the
// archive, extracts it in a temporary directory and validates every service
// without producing any image or container.
func (e *Engine) validateToolchainArchive(ctx context.Context, payload map[string]any) (map[string]any, error) {
	request, err := e.validateRequest(ctx, payload)
	if err != nil {
		return nil, err
	}
	catalog, err := e.catalog()
	if err != nil {
		return nil, err
	}
	raw, err := e.fetcher.Fetch(ctx, request.ProjectSlug, request.Ref, request.ArchiveSHA256)
	if err != nil {
		return nil, err
	}
	temporary, err := os.MkdirTemp("", "cloudiff-toolchain-validate-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(temporary)
	source := filepath.Join(temporary, "source")
	if _, err := safeExtract(raw, source); err != nil {
		return nil, err
	}
	results := []any{}
	blockers := []any{}
	warnings := []any{}
	for _, service := range request.Services {
		validation, err := validateToolchain(ctx, request.Toolchain, service.Runtime, service.Version, source, catalog, e.checker)
		if err != nil {
			return nil, err
		}
		entry := map[string]any{"service": service.Name}
		for key, value := range validation {
			entry[key] = value
		}
		results = append(results, entry)
		for _, rawBlocker := range toAnyListOfMaps(validation["blockers"]) {
			blocker, _ := objValue(rawBlocker)
			merged := map[string]any{"service": service.Name}
			for key, value := range blocker {
				merged[key] = value
			}
			blockers = append(blockers, merged)
		}
		for _, rawWarning := range toAnyListOfMaps(validation["warnings"]) {
			warning, _ := objValue(rawWarning)
			merged := map[string]any{"service": service.Name}
			for key, value := range warning {
				merged[key] = value
			}
			warnings = append(warnings, merged)
		}
	}
	serviceDigests := []any{}
	for _, entry := range results {
		object := entry.(map[string]any)
		serviceDigests = append(serviceDigests, map[string]any{
			"service":                  object["service"],
			"validatedToolchainDigest": object["toolchainDigest"],
		})
	}
	setMaterial := map[string]any{
		"projectSlug": request.ProjectSlug, "ref": request.Ref,
		"archiveSha256": request.ArchiveSHA256, "configRevision": request.ConfigRevision,
		"configDigest": request.ConfigDigest, "requestedToolchainDigest": request.ToolchainDigest,
		"services": serviceDigests,
	}
	setDigest, err := digestJSON(setMaterial)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"ok": len(blockers) == 0, "valid": len(blockers) == 0, "sideEffectFree": true,
		"projectSlug": request.ProjectSlug, "ref": request.Ref,
		"archiveSha256": request.ArchiveSHA256, "configRevision": request.ConfigRevision,
		"configDigest": request.ConfigDigest, "requestedToolchainDigest": request.ToolchainDigest,
		"toolchainSetDigest": setDigest,
		"services":           results, "blockers": blockers, "warnings": warnings,
		"imagesCreated": 0, "containersChanged": false, "secretValuesIncluded": false,
	}, nil
}

// buildToolchainBundle mirrors build_toolchain_bundle() for the static runtime
// that the deployed catalog approves.
func (e *Engine) buildToolchainBundle(ctx context.Context, payload map[string]any) (map[string]any, error) {
	request, err := e.validateRequest(ctx, payload)
	if err != nil {
		return nil, err
	}
	catalog, err := e.catalog()
	if err != nil {
		return nil, err
	}
	raw, err := e.fetcher.Fetch(ctx, request.ProjectSlug, request.Ref, request.ArchiveSHA256)
	if err != nil {
		return nil, err
	}
	release, err := e.acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	jobDir := filepath.Join(e.opts.MultiserviceRoot, request.JobID)
	if err := os.MkdirAll(jobDir, 0o755); err != nil {
		return nil, err
	}
	temporary, err := os.MkdirTemp("", "cloudiff-toolchain-build-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(temporary)
	source := filepath.Join(temporary, "source")
	if _, err := safeExtract(raw, source); err != nil {
		return nil, err
	}
	validations := make([]map[string]any, 0, len(request.Services))
	blockers := []any{}
	for _, service := range request.Services {
		validation, err := validateToolchain(ctx, request.Toolchain, service.Runtime, service.Version, source, catalog, e.checker)
		if err != nil {
			return nil, err
		}
		entry := map[string]any{"service": service.Name}
		for key, value := range validation {
			entry[key] = value
		}
		validations = append(validations, entry)
		for _, rawBlocker := range toAnyListOfMaps(validation["blockers"]) {
			blocker, _ := objValue(rawBlocker)
			merged := map[string]any{"service": service.Name}
			for key, value := range blocker {
				merged[key] = value
			}
			blockers = append(blockers, merged)
		}
	}
	if len(blockers) > 0 {
		return nil, artifactError("toolchain_policy_blocked", "A toolchain não passou pela validação do archive.", "toolchain", 422, blockers)
	}
	if len(request.ActiveToolchainImages) > 0 {
		// Contract: activeToolchainImages authoritative reuse is deferred.
		return nil, artifactError("active_toolchain_reuse_deferred", "Reuso de imagem ativa permanece sob responsabilidade do BuildBroker até a migração do estado para PostgreSQL.", "activeToolchainImages", 409, nil)
	}
	toolchains := []any{}
	for _, service := range request.Services {
		toolchain, err := e.buildToolchain(ctx, request, service, source, jobDir)
		if err != nil {
			return nil, err
		}
		toolchains = append(toolchains, toolchain)
	}
	setServices := []any{}
	for _, rawToolchain := range toolchains {
		toolchain := rawToolchain.(map[string]any)
		setServices = append(setServices, map[string]any{
			"service":                  toolchain["service"],
			"effectiveToolchainDigest": toolchain["effectiveToolchainDigest"],
			"imageId":                  toolchain["image"].(map[string]any)["imageId"],
		})
	}
	setMaterial := map[string]any{
		"projectSlug": request.ProjectSlug, "ref": request.Ref,
		"archiveSha256": request.ArchiveSHA256, "configRevision": request.ConfigRevision,
		"configDigest": request.ConfigDigest, "requestedToolchainDigest": request.ToolchainDigest,
		"services": setServices,
	}
	setDigest, err := digestJSON(setMaterial)
	if err != nil {
		return nil, err
	}
	result := map[string]any{
		"ok": true, "status": "ready", "jobId": request.JobID,
		"projectSlug": request.ProjectSlug, "ref": request.Ref,
		"archiveSha256": request.ArchiveSHA256, "configRevision": request.ConfigRevision,
		"configDigest": request.ConfigDigest, "requestedToolchainDigest": request.ToolchainDigest,
		"planDigest": request.PlanDigest, "toolchainSetDigest": setDigest,
		"environment": request.Environment, "activeToolchainImagesUsed": 0,
		"toolchains": toolchains, "imageCount": len(toolchains),
		"activationRequired": true, "containersChanged": false,
		"buildsCreated": 0, "previewsCreated": 0, "deploymentsCreated": 0,
		"secretValuesIncluded": false,
	}
	rawResult, err := marshalJSON(result)
	if err != nil {
		return nil, err
	}
	if err := atomicWrite(filepath.Join(jobDir, "toolchain-result.json"), rawResult, 0o600); err != nil {
		return nil, err
	}
	return result, nil
}

// buildMultiservice mirrors build_multiservice() for static services.
func (e *Engine) buildMultiservice(ctx context.Context, payload map[string]any) (map[string]any, error) {
	request, err := e.validateRequest(ctx, payload)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(e.opts.MultiserviceRoot, 0o755); err != nil {
		return nil, err
	}
	release, err := e.acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	jobDir := filepath.Join(e.opts.MultiserviceRoot, request.JobID)
	unlock := e.lockBuild("job:" + request.JobID)
	defer unlock()
	resultPath := filepath.Join(jobDir, "result.json")
	if _, statErr := os.Stat(jobDir); statErr == nil {
		if rawResult, readErr := os.ReadFile(resultPath); readErr == nil {
			var existing map[string]any
			if err := decodeJSONBytes(rawResult, &existing); err == nil {
				if textValue(existing["planDigest"]) == request.PlanDigest {
					existing["idempotent"] = true
					return existing, nil
				}
			}
		}
		return nil, artifactError("job_id_conflict", "O job_id já foi usado com outro plano.", "job_id", 409, nil)
	}
	if err := os.MkdirAll(jobDir, 0o700); err != nil {
		return nil, err
	}
	e.metrics.BuildStarted()
	startedAt := e.now()
	defer e.metrics.BuildFinished()
	sourceWork := filepath.Join(jobDir, "source-work")
	if err := os.MkdirAll(sourceWork, 0o700); err != nil {
		_ = os.RemoveAll(sourceWork)
		return nil, err
	}
	cleanup := func() { _ = os.RemoveAll(sourceWork) }
	fail := func(cause error) (map[string]any, error) {
		cleanup()
		e.metrics.ObserveBuild("failed", e.now().Sub(startedAt).Seconds())
		return nil, cause
	}
	raw, err := e.fetcher.Fetch(ctx, request.ProjectSlug, request.Ref, request.ArchiveSHA256)
	if err != nil {
		return fail(err)
	}
	source := filepath.Join(sourceWork, "source")
	files, err := safeExtract(raw, source)
	if err != nil {
		return fail(err)
	}
	toolchains := []any{}
	applications := []any{}
	for _, service := range request.Services {
		toolchain, err := e.buildToolchain(ctx, request, service, source, jobDir)
		if err != nil {
			return fail(err)
		}
		application, err := e.buildApplication(ctx, request, service, toolchain, source, jobDir)
		if err != nil {
			return fail(err)
		}
		toolchains = append(toolchains, toolchain)
		applications = append(applications, application)
	}
	signaturesVerified := true
	for _, rawItem := range append(append([]any{}, toolchains...), applications...) {
		item := rawItem.(map[string]any)
		if !boolValue(item["signatureVerified"]) {
			signaturesVerified = false
		}
	}
	cleanup()
	result := map[string]any{
		"ok": true, "jobId": request.JobID, "projectSlug": request.ProjectSlug,
		"configRevision": request.ConfigRevision, "configDigest": request.ConfigDigest,
		"toolchainDigest": request.ToolchainDigest, "archiveSha256": request.ArchiveSHA256,
		"planDigest": request.PlanDigest, "serviceCount": len(request.Services),
		"toolchains":         toolchains,
		"applications":       applications,
		"sourceFiles":        len(files),
		"sourceRemoved":      true,
		"networkPolicy":      "none",
		"scannerPolicy":      "block-high-critical",
		"signaturesVerified": signaturesVerified,
		"secretsIncluded":    false,
		"idempotent":         false,
		"completedAt":        e.now().Unix(),
	}
	if !signaturesVerified {
		return fail(fmt.Errorf("signature_verification_failed"))
	}
	rawResult, err := marshalJSON(result)
	if err != nil {
		return fail(err)
	}
	if err := atomicWrite(resultPath, rawResult, 0o600); err != nil {
		return fail(err)
	}
	e.metrics.ObserveBuild("succeeded", e.now().Sub(startedAt).Seconds())
	return result, nil
}

// buildToolchain builds (or verifies) the immutable toolchain image for one
// service, scans it and signs the provenance.
func (e *Engine) buildToolchain(ctx context.Context, request *Request, service Service, source string, jobDir string) (map[string]any, error) {
	catalog, err := e.catalog()
	if err != nil {
		return nil, err
	}
	// The build-time validation includes the extracted source, so provisioning
	// scripts are checked exactly like the Python build_toolchain() does.
	validation, err := validateToolchain(ctx, request.Toolchain, service.Runtime, service.Version, source, catalog, e.checker)
	if err != nil {
		return nil, err
	}
	if !boolValue(validation["ok"]) || !boolValue(validation["buildable"]) {
		return nil, artifactError("toolchain_policy_blocked", "A toolchain não passou pela validação de catálogo, script ou rede.", "toolchain", 422,
			map[string]any{"service": service.Name, "blockers": validation["blockers"], "warnings": validation["warnings"]})
	}
	base := map[string]any{}
	if value, ok := objValue(validation["base"]); ok {
		base = value
	}
	baseInspection, err := e.inspectImage(ctx, textValue(base["image"]))
	if err != nil {
		return nil, err
	}
	expectedBaseID := textValue(base["imageId"])
	if expectedBaseID == "" || textValue(baseInspection["imageId"]) != expectedBaseID {
		return nil, artifactError("base_image_identity_mismatch", "A imagem-base local não corresponde ao ID homologado no catálogo.", "toolchain.base", 422,
			map[string]any{"image": base["image"], "expectedImageId": expectedBaseID, "actualImageId": baseInspection["imageId"]})
	}
	hookMaterial := []any{}
	for _, hook := range service.Hooks {
		script := filepath.Join(source, filepath.FromSlash(hook.Path))
		info, statErr := os.Lstat(script)
		if statErr != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
			return nil, artifactError("hook_script_not_found", fmt.Sprintf("O script %s não existe no snapshot.", hook.Path), "hookSteps", 422, nil)
		}
		raw, readErr := os.ReadFile(script)
		if readErr != nil {
			return nil, readErr
		}
		if len(raw) > 256*1024 || strings.ContainsRune(string(raw), 0) {
			return nil, artifactError("invalid_hook_script", fmt.Sprintf("O script %s deve ser texto e ter até 256 KiB.", hook.Path), "hookSteps", 422, nil)
		}
		hookMaterial = append(hookMaterial, map[string]any{"phase": hook.Phase, "path": hook.Path, "sha256": sha256Hex(raw)})
	}
	material := map[string]any{
		"project": request.ProjectSlug, "service": service.Name,
		"configRevision": request.ConfigRevision, "configDigest": request.ConfigDigest,
		"requestedToolchainDigest": request.ToolchainDigest,
		"validatedToolchainDigest": validation["toolchainDigest"],
		"toolchainMaterial":        validation["toolchainMaterial"],
		"runtime":                  service.Runtime, "version": optString(service.Version),
		"hooks":              hookMaterial,
		"policy":             service.Policy,
		"sourceArchiveBound": boolValue(validation["script"].(map[string]any)["path"] != ""),
	}
	effective, err := digestJSON(material)
	if err != nil {
		return nil, err
	}
	image := "cloudif-toolchain/" + request.ProjectSlug + "-" + service.Name + ":" + effective[:16]
	output := filepath.Join(jobDir, service.Name, "toolchain")
	if err := os.MkdirAll(output, 0o755); err != nil {
		return nil, err
	}
	var hooks []any
	built := false
	if inspect, inspectErr := e.runner.Run(ctx, []string{"docker", "image", "inspect", image}, defaultShortTimeout); inspectErr == nil && inspect.ExitCode == 0 {
		existing, err := e.inspectImage(ctx, image)
		if err != nil {
			return nil, err
		}
		labels, _ := objValue(existing["labels"])
		if textValue(labels["org.cloudiff.toolchain-digest"]) != effective || textValue(labels["org.cloudiff.validated-toolchain-digest"]) != textValue(validation["toolchainDigest"]) {
			return nil, artifactError("immutable_image_conflict", "A tag imutável da toolchain já existe com outro digest.", "", 409, map[string]any{"image": image})
		}
		hooks = imageHookRecords(hookMaterial)
	} else {
		contextDir := filepath.Join(output, "context")
		if err := os.MkdirAll(contextDir, 0o755); err != nil {
			return nil, err
		}
		hooks, err = copyHooks(source, contextDir, hookMaterial)
		if err != nil {
			return nil, err
		}
		if service.Runtime == "static" && len(hooks) > 0 {
			return nil, artifactError("static_hook_runtime_required", "Hooks em serviço estático exigem uma toolchain com runtime de scripts.", "", 422, nil)
		}
		dockerfile := []string{"FROM " + textValue(base["image"])}
		dockerfile = append(dockerfile, "LABEL "+strings.Join([]string{
			`org.cloudiff.kind="toolchain"`,
			fmt.Sprintf(`org.cloudiff.project=%q`, request.ProjectSlug),
			fmt.Sprintf(`org.cloudiff.service=%q`, service.Name),
			fmt.Sprintf(`org.cloudiff.config-revision=%q`, itoa(request.ConfigRevision)),
			fmt.Sprintf(`org.cloudiff.config-digest=%q`, request.ConfigDigest),
			fmt.Sprintf(`org.cloudiff.toolchain-digest=%q`, effective),
			fmt.Sprintf(`org.cloudiff.validated-toolchain-digest=%q`, textValue(validation["toolchainDigest"])),
			fmt.Sprintf(`org.cloudiff.catalog-version=%q`, itoa(catalogVersionOf(validation))),
			fmt.Sprintf(`org.cloudiff.provision-digest=%q`, provisionDigest(validation)),
			fmt.Sprintf(`org.cloudiff.architecture=%q`, textValue(validation["architecture"])),
		}, " "))
		custom := len(hooks) > 0 || arrayLength(validation["systemPackages"]) > 0 || arrayLength(validation["tools"]) > 0 || textValue(validation["script"].(map[string]any)["path"]) != ""
		if custom {
			dockerfile = append(dockerfile, "USER 0")
		}
		if len(hooks) > 0 {
			dockerfile = append(dockerfile, "COPY --chmod=0755 hooks/ /opt/cloudiff/hooks/")
		}
		provisionPath := textValue(validation["script"].(map[string]any)["path"])
		if provisionPath != "" {
			raw, readErr := os.ReadFile(filepath.Join(source, filepath.FromSlash(provisionPath)))
			if readErr != nil {
				return nil, readErr
			}
			target := filepath.Join(contextDir, "provision", "provision.sh")
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return nil, err
			}
			if err := os.WriteFile(target, raw, 0o755); err != nil {
				return nil, err
			}
			dockerfile = append(dockerfile, "COPY --chmod=0755 provision/provision.sh /opt/cloudiff/provision/provision.sh")
		}
		for _, rawItem := range append(toAnyListOfMaps(validation["systemPackages"]), toAnyListOfMaps(validation["tools"])...) {
			item, _ := objValue(rawItem)
			dockerfile = append(dockerfile, "RUN "+jsonList(item["verify"]))
		}
		if provisionPath != "" {
			dockerfile = append(dockerfile, "RUN "+jsonList(toAnyList([]string{"/bin/bash", "/opt/cloudiff/provision/provision.sh"})))
		}
		dockerfile = append(dockerfile, "WORKDIR /workspace")
		if pre := strings.TrimSpace(hookDockerfileRuns(hooks, "preBuild")); pre != "" {
			dockerfile = append(dockerfile, strings.Split(pre, "\n")...)
		}
		if post := strings.TrimSpace(hookDockerfileRuns(hooks, "postBuild")); post != "" {
			dockerfile = append(dockerfile, strings.Split(post, "\n")...)
		}
		finalUser := textValue(base["user"])
		if finalUser == "" {
			if service.Runtime == "static" {
				finalUser = "65532:65532"
			} else {
				finalUser = "node"
			}
		}
		dockerfile = append(dockerfile, "USER "+finalUser)
		if err := os.WriteFile(filepath.Join(contextDir, "Dockerfile"), []byte(strings.Join(dockerfile, "\n")+"\n"), 0o644); err != nil {
			return nil, err
		}
		timeout := defaultToolchainBuildLimit
		if provision, ok := objValue(validation["provision"]); ok {
			if seconds, ok := intValue(provision["timeoutSeconds"]); ok && seconds > 0 {
				timeout = time.Duration(seconds+600) * time.Second
			}
		}
		if _, err := e.runChecked(ctx, []string{"docker", "build", "--pull=false", "--network", "none", "--no-cache=false", "-t", image, contextDir}, timeout); err != nil {
			return nil, err
		}
		built = true
	}
	proof := "static-image-inspection-only"
	if service.Runtime == "node" {
		result, err := e.runChecked(ctx, []string{"docker", "run", "--rm", "--network", "none", "--read-only", "--tmpfs", "/tmp:rw,noexec,nosuid,size=16m", "--cap-drop", "ALL", "--security-opt", "no-new-privileges", image, "node", "--version"}, 60*time.Second)
		if err != nil {
			return nil, err
		}
		proof = strings.TrimSpace(string(result.Stdout))
		if !strings.HasPrefix(proof, "v24.") {
			return nil, artifactError("toolchain_runtime_proof_failed", "A toolchain Node não executou Node 24.", "", 422, map[string]any{"detail": proof})
		}
	}
	verification := []any{}
	for _, rawItem := range append(toAnyListOfMaps(validation["systemPackages"]), toAnyListOfMaps(validation["tools"])...) {
		item, _ := objValue(rawItem)
		argv := []string{"docker", "run", "--rm", "--network", "none", "--read-only", "--tmpfs", "/tmp:rw,noexec,nosuid,size=16m", "--cap-drop", "ALL", "--security-opt", "no-new-privileges", image}
		argv = append(argv, toStringSlice(item["verify"])...)
		result, err := e.runChecked(ctx, argv, 60*time.Second)
		if err != nil {
			return nil, err
		}
		verification = append(verification, map[string]any{
			"name": item["name"], "version": item["version"], "verified": true,
			"output": tailString(result.Stdout, 1000),
		})
	}
	scan, err := e.scanImage(ctx, image, output, "toolchain")
	if err != nil {
		return nil, err
	}
	if boolValue(scan["scannerBlocked"]) {
		return nil, artifactError("toolchain_scanner_blocked", "A toolchain contém vulnerabilidades HIGH ou CRITICAL.", "", 422, scan["scannerCounts"])
	}
	inspected, err := e.inspectImage(ctx, image)
	if err != nil {
		return nil, err
	}
	provenance := map[string]any{
		"kind": "cloudiff-toolchain-v2", "effectiveToolchainDigest": effective,
		"validatedToolchainDigest": validation["toolchainDigest"], "material": material,
		"image": inspected, "scan": scanWithoutPaths(scan),
		"script": validation["script"], "verification": verification,
		"builtAt": e.now().Unix(), "secretsIncluded": false,
	}
	signature, err := e.signProvenance(ctx, output, provenance, "toolchain")
	if err != nil {
		return nil, err
	}
	result := map[string]any{
		"service": service.Name, "runtime": service.Runtime, "version": optString(service.Version),
		"effectiveToolchainDigest": effective, "validatedToolchainDigest": validation["toolchainDigest"],
		"catalogVersion": validation["catalogVersion"], "architecture": validation["architecture"],
		"base": validation["base"], "systemPackages": validation["systemPackages"],
		"tools": validation["tools"], "script": validation["script"],
		"verification": verification, "built": built, "reused": !built,
		"image": inspected, "hooks": hooks, "runtimeProof": proof,
	}
	for key, value := range scan {
		result[key] = value
	}
	for key, value := range signature {
		result[key] = value
	}
	result["secretsIncluded"] = false
	return result, nil
}

// buildApplication mirrors build_service_artifact() for static services.
func (e *Engine) buildApplication(ctx context.Context, request *Request, service Service, toolchain map[string]any, source string, jobDir string) (map[string]any, error) {
	environmentContract, err := serviceEffectiveEnvironment(request, service.Name)
	if err != nil {
		return nil, err
	}
	output := filepath.Join(jobDir, service.Name, "application")
	contextDir := filepath.Join(output, "context")
	if err := os.MkdirAll(contextDir, 0o755); err != nil {
		return nil, err
	}
	serviceSource := source
	if service.Path != "." {
		serviceSource = filepath.Join(source, filepath.FromSlash(service.Path))
	}
	if _, err := copyContext(serviceSource, filepath.Join(contextDir, "source"), service.ExcludePaths); err != nil {
		return nil, err
	}
	publicBuild := environmentContract["publicBuildEnvironment"].(map[string]any)
	publicRuntime := environmentContract["publicRuntimeEnvironment"].(map[string]any)
	secretRuntime := environmentContract["secretRuntimeReferences"].(map[string]any)
	appMaterial := map[string]any{
		"project": request.ProjectSlug, "service": service.Name,
		"configRevision": request.ConfigRevision, "configDigest": request.ConfigDigest,
		"archiveSha256":          request.ArchiveSHA256,
		"toolchainImageId":       toolchain["image"].(map[string]any)["imageId"],
		"environment":            request.Environment,
		"environmentDigest":      environmentContract["environmentDigest"],
		"buildEnvironmentDigest": environmentContract["buildEnvironmentDigest"],
		"publicBuildNames":       sortedMapKeys(publicBuild),
		"publicRuntimeNames":     sortedMapKeys(publicRuntime),
		"secretRuntimeNames":     sortedMapKeys(secretRuntime),
		"install":                optCommand(service.Install),
		"build":                  optCommand(service.Build),
		"start":                  optCommand(service.Start),
		"publish":                optString(service.Publish),
		"port":                   optInt(service.Port),
		"healthcheck":            optString(service.Healthcheck),
	}
	appDigest, err := digestJSON(appMaterial)
	if err != nil {
		return nil, err
	}
	image := "cloudif-app/" + request.ProjectSlug + "-" + service.Name + ":" + appDigest[:16]
	preHooks := hookDockerfileRuns(toolchain["hooks"].([]any), "preBuild")
	postHooks := hookDockerfileRuns(toolchain["hooks"].([]any), "postBuild")
	if inspect, inspectErr := e.runner.Run(ctx, []string{"docker", "image", "inspect", image}, defaultShortTimeout); inspectErr == nil && inspect.ExitCode == 0 {
		existing, err := e.inspectImage(ctx, image)
		if err != nil {
			return nil, err
		}
		labels, _ := objValue(existing["labels"])
		if textValue(labels["org.cloudiff.application-digest"]) != appDigest {
			return nil, artifactError("immutable_image_conflict", "A tag imutável da aplicação já existe com outro digest.", "", 409, map[string]any{"image": image})
		}
	}
	var dockerfile string
	if service.Runtime == "static" {
		publish := "."
		if service.Publish != nil {
			publish = *service.Publish
		}
		publishPath := filepath.Join(contextDir, "source")
		if publish != "." {
			publishPath = filepath.Join(contextDir, "source", filepath.FromSlash(publish))
		}
		info, err := os.Stat(publishPath)
		if err != nil || !info.IsDir() {
			return nil, artifactError("publish_directory_missing", fmt.Sprintf("O diretório publicável %s não existe.", publish), "services."+service.Name+".publish", 422, nil)
		}
		site := filepath.Join(contextDir, "site")
		if err := copyTree(publishPath, site); err != nil {
			return nil, err
		}
		for metadata := range metadataFiles {
			_ = os.Remove(filepath.Join(site, metadata))
		}
		for _, hook := range service.Hooks {
			_ = os.Remove(filepath.Join(site, filepath.FromSlash(hook.Path)))
		}
		dockerfile = "FROM " + textValue(toolchain["image"].(map[string]any)["image"]) + "\n" +
			fmt.Sprintf("LABEL org.cloudiff.kind=\"application\" org.cloudiff.project=%q org.cloudiff.service=%q org.cloudiff.config-revision=%q org.cloudiff.config-digest=%q org.cloudiff.toolchain-digest=%q org.cloudiff.archive-sha256=%q org.cloudiff.application-digest=%q\n",
				request.ProjectSlug, service.Name, itoa(request.ConfigRevision), request.ConfigDigest, request.ToolchainDigest, request.ArchiveSHA256, appDigest) +
			"COPY site/ /usr/share/nginx/html/\nUSER 65532:65532\nEXPOSE 8080\n"
	} else {
		_ = preHooks
		_ = postHooks
		return nil, artifactError("runtime_policy_blocked", "O runtime não está habilitado para application build.", "", 422, nil)
	}
	lines := strings.Split(strings.TrimSuffix(dockerfile, "\n"), "\n")
	environmentLabel := "LABEL org.cloudiff.environment-digest=\"" + textValue(environmentContract["environmentDigest"]) + "\" org.cloudiff.build-environment-digest=\"" + textValue(environmentContract["buildEnvironmentDigest"]) + "\""
	lines = append(lines[:1], append([]string{environmentLabel}, lines[1:]...)...)
	buildNames := sortedMapKeys(publicBuild)
	for index := len(buildNames) - 1; index >= 0; index-- {
		lines = append(lines[:1], append([]string{"ARG " + textValue(buildNames[index])}, lines[1:]...)...)
	}
	buildArguments := []string{}
	for _, name := range buildNames {
		buildArguments = append(buildArguments, "--build-arg", textValue(name)+"="+textValue(publicBuild[textValue(name)]))
	}
	content := strings.Join(lines, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(contextDir, "Dockerfile"), []byte(content), 0o644); err != nil {
		return nil, err
	}
	argv := []string{"docker", "build"}
	argv = append(argv, buildArguments...)
	argv = append(argv, "--pull=false", "--network", "none", "--no-cache=false", "-t", image, contextDir)
	if _, err := e.runChecked(ctx, argv, defaultAppBuildLimit); err != nil {
		return nil, err
	}
	scan, err := e.scanImage(ctx, image, output, "application")
	if err != nil {
		return nil, err
	}
	if boolValue(scan["scannerBlocked"]) {
		return nil, artifactError("application_scanner_blocked", "A imagem da aplicação contém vulnerabilidades HIGH ou CRITICAL.", "", 422, scan["scannerCounts"])
	}
	inspected, err := e.inspectImage(ctx, image)
	if err != nil {
		return nil, err
	}
	if user := textValue(inspected["user"]); user != "65532" && user != "65532:65532" {
		return nil, artifactError("application_user_policy_failed", "A imagem final não usa o usuário não privilegiado esperado.", "", 409,
			map[string]any{"actual": user, "expected": "65532:65532"})
	}
	provenance := map[string]any{
		"kind": "cloudiff-application-v1", "applicationDigest": appDigest,
		"material": appMaterial, "image": inspected, "scan": scanWithoutPaths(scan),
		"environment": request.Environment, "environmentDigest": environmentContract["environmentDigest"],
		"publicBuildNames": sortedMapKeys(publicBuild), "publicRuntimeNames": sortedMapKeys(publicRuntime),
		"secretRuntimeNames":       sortedMapKeys(secretRuntime),
		"secretReferencesIncluded": false, "builtAt": e.now().Unix(), "secretsIncluded": false,
	}
	signature, err := e.signProvenance(ctx, output, provenance, "application")
	if err != nil {
		return nil, err
	}
	containerPort := any(8080)
	if service.Runtime != "static" && (service.Publish == nil || service.Start != nil) {
		containerPort = optInt(service.Port)
	}
	healthcheck := "/"
	if service.Healthcheck != nil {
		healthcheck = *service.Healthcheck
	} else if service.Runtime == "static" {
		healthcheck = "/__cloudif_health"
	}
	result := map[string]any{
		"service": service.Name, "runtime": service.Runtime, "containerPort": containerPort,
		"healthcheck": healthcheck, "applicationDigest": appDigest, "image": inspected,
		"runtimeProof": "deferred-to-isolated-preview", "environment": request.Environment,
		"environmentDigest": environmentContract["environmentDigest"], "buildEnvironmentDigest": environmentContract["buildEnvironmentDigest"],
		"runtimeEnvironmentDigest": environmentContract["runtimeEnvironmentDigest"],
		"publicBuildNames":         sortedMapKeys(publicBuild), "publicRuntimeNames": sortedMapKeys(publicRuntime),
		"secretRuntimeNames": sortedMapKeys(secretRuntime), "secretReferencesIncluded": len(secretRuntime) > 0,
		"secretsIncluded": false,
	}
	for key, value := range scan {
		result[key] = value
	}
	for key, value := range signature {
		result[key] = value
	}
	return result, nil
}

// runChecked mirrors the multiservice run() helper: failures become
// ArtifactError 409 with a sanitized output tail.
func (e *Engine) runChecked(ctx context.Context, argv []string, timeout time.Duration) (Result, error) {
	result, err := e.runner.Run(ctx, argv, timeout)
	preview := argv
	if len(preview) > 4 {
		preview = preview[:4]
	}
	if err != nil {
		return result, artifactError("container_build_failed", "O build do container falhou.", "", 409,
			map[string]any{"command": toAnyList(preview), "outputTail": ""})
	}
	if result.ExitCode != 0 {
		output := strings.ToLower(string(result.Combined()))
		code := "container_build_failed"
		message := "O build do container falhou."
		for _, marker := range []string{"network is unreachable", "eai_again", "enetwork", "failed to fetch", "unable to resolve"} {
			if strings.Contains(output, marker) {
				code = "dependency_proxy_required"
				message = "A instalação exige um registry de dependências interno; saída livre para internet permanece bloqueada."
				break
			}
		}
		return result, artifactError(code, message, "", 409,
			map[string]any{"command": toAnyList(preview), "outputTail": tailString(result.Combined(), 2000)})
	}
	return result, nil
}

func (e *Engine) inspectImage(ctx context.Context, image string) (map[string]any, error) {
	result, err := e.runChecked(ctx, []string{"docker", "image", "inspect", image}, defaultShortTimeout)
	if err != nil {
		return nil, err
	}
	var payload []map[string]any
	if err := decodeJSONBytes(result.Stdout, &payload); err != nil || len(payload) == 0 {
		return nil, fmt.Errorf("image_inspect_invalid")
	}
	data := payload[0]
	config, _ := objValue(data["Config"])
	return map[string]any{
		"image": image, "imageId": data["Id"], "repoDigests": data["RepoDigests"],
		"user": textValue(config["User"]), "labels": config["Labels"],
		"created": data["Created"], "size": data["Size"], "immutableReference": data["Id"],
	}, nil
}

func (e *Engine) scannerImages() (string, string, error) {
	syft, trivy := e.opts.SyftImage, e.opts.TrivyImage
	if e.opts.ScanEnvFile != "" {
		if raw, err := os.ReadFile(e.opts.ScanEnvFile); err == nil {
			values := parseEnvFile(string(raw))
			if value, ok := values["SYFT_IMAGE"]; ok {
				syft = value
			}
			if value, ok := values["TRIVY_IMAGE"]; ok {
				trivy = value
			}
		}
	}
	if !pinnedImageRe.MatchString(syft) || !pinnedImageRe.MatchString(trivy) {
		return "", "", artifactError("scanner_images_not_pinned", "As imagens Syft e Trivy devem estar fixadas por digest.", "", 503, nil)
	}
	return syft, trivy, nil
}

// scanImage runs Syft and Trivy inside the sandboxed scanner containers.
func (e *Engine) scanImage(ctx context.Context, image, outputDir, prefix string) (map[string]any, error) {
	if prefix != "toolchain" && prefix != "application" {
		return nil, fmt.Errorf("invalid_scan_prefix")
	}
	syft, trivy, err := e.scannerImages()
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(outputDir, 0o755); err != nil {
		return nil, err
	}
	sbom := filepath.Join(outputDir, prefix+"-sbom.cdx.json")
	scan := filepath.Join(outputDir, prefix+"-trivy.json")
	sbomResult, runErr := e.runner.Run(ctx, []string{
		"docker", "run", "--rm", "--network", "none", "--read-only",
		"--tmpfs", "/tmp:rw,noexec,nosuid,size=256m,mode=1777",
		"--tmpfs", "/.cache:rw,noexec,nosuid,size=64m,mode=1777",
		"--cap-drop", "ALL", "--security-opt", "no-new-privileges",
		"--memory", "768m", "--pids-limit", "256",
		"-e", "SYFT_CHECK_FOR_APP_UPDATE=false",
		"-v", "/var/run/docker.sock:/var/run/docker.sock:ro",
		syft, image, "-o", "cyclonedx-json",
	}, defaultScanTimeout)
	if runErr != nil || sbomResult.ExitCode != 0 {
		return nil, artifactError("sbom_failed", "A geração do SBOM falhou.", "", 502,
			map[string]any{"detail": tailString(sbomResult.Stderr, 1000)})
	}
	if err := os.WriteFile(sbom, sbomResult.Stdout, 0o644); err != nil {
		return nil, err
	}
	scanResult, runErr := e.runner.Run(ctx, []string{
		"docker", "run", "--rm", "--network", "none",
		"--tmpfs", "/tmp:rw,noexec,nosuid,size=256m,mode=1777",
		"--cap-drop", "ALL", "--security-opt", "no-new-privileges",
		"--memory", "1g", "--pids-limit", "256",
		"-v", "/var/run/docker.sock:/var/run/docker.sock:ro",
		"-v", e.opts.TrivyCache + ":/root/.cache/trivy", trivy,
		"image", "--skip-db-update", "--scanners", "vuln", "--format", "json",
		"--severity", "UNKNOWN,LOW,MEDIUM,HIGH,CRITICAL", image,
	}, defaultScanImageTimeout)
	if runErr != nil || scanResult.ExitCode != 0 {
		return nil, artifactError("scanner_failed", "O scanner offline falhou.", "", 502,
			map[string]any{"detail": tailString(scanResult.Stderr, 1000)})
	}
	if err := os.WriteFile(scan, scanResult.Stdout, 0o644); err != nil {
		return nil, err
	}
	var sbomData map[string]any
	if err := decodeJSONBytes(sbomResult.Stdout, &sbomData); err != nil {
		return nil, err
	}
	var scanData map[string]any
	if err := decodeJSONBytes(scanResult.Stdout, &scanData); err != nil {
		return nil, err
	}
	counts := scannerCounts(scanData)
	blocked := counts["HIGH"]+counts["CRITICAL"] > 0
	return map[string]any{
		"sbomPath": sbom, "sbomSha256": sha256Hex(sbomResult.Stdout),
		"sbomComponents": arrayLength(sbomData["components"]),
		"scannerPath":    scan, "scannerSha256": sha256Hex(scanResult.Stdout),
		"scannerCounts": countsJSON(counts), "scannerBlocked": blocked,
		"scannerPolicy": "block-high-critical", "scannerOfflineCache": true,
	}, nil
}

// signProvenance writes the canonical provenance, signs it, verifies the
// signature and returns the contract signature block.
func (e *Engine) signProvenance(ctx context.Context, outputDir string, provenance map[string]any, prefix string) (map[string]any, error) {
	payload, err := canonicalJSON(provenance)
	if err != nil {
		return nil, err
	}
	provenancePath := filepath.Join(outputDir, prefix+"-provenance.json")
	signaturePath := filepath.Join(outputDir, prefix+"-provenance.sig")
	if err := os.WriteFile(provenancePath, payload, 0o644); err != nil {
		return nil, err
	}
	signature, err := e.signer.Sign(payload)
	if err != nil {
		return nil, err
	}
	if err := e.signer.Verify(payload, signature); err != nil {
		return nil, err
	}
	if err := os.WriteFile(signaturePath, signature, 0o644); err != nil {
		return nil, err
	}
	return map[string]any{
		"provenancePath": provenancePath, "provenanceSha256": sha256Hex(payload),
		"signaturePath": signaturePath, "signatureSha256": sha256Hex(signature),
		"signatureVerified": true, "signatureAlgorithm": "Ed25519",
	}, nil
}

// copyContext copies a service tree into the build context, skipping ignored
// directories, symlinks, metadata files and private files.
func copyContext(source, target string, excludePaths []string) (int, error) {
	info, err := os.Stat(source)
	if err != nil || !info.IsDir() {
		return 0, artifactError("service_path_not_found", "O diretório do serviço não existe no snapshot.", "", 422, nil)
	}
	excluded := map[string]struct{}{}
	for _, item := range excludePaths {
		if item == "" || item == "." {
			continue
		}
		excluded[strings.Split(item, "/")[0]] = struct{}{}
	}
	total := 0
	count := 0
	err = filepath.WalkDir(source, func(current string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(source, current)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		relSlash := filepath.ToSlash(rel)
		first := strings.Split(relSlash, "/")[0]
		if entry.IsDir() {
			if _, blocked := excluded[first]; blocked || isIgnoredComponent(first) {
				return filepath.SkipDir
			}
			return nil
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if isPrivatePath(relSlash) {
			return nil
		}
		info, statErr := entry.Info()
		if statErr != nil {
			return statErr
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		total += int(info.Size())
		count++
		if total > 256*1024*1024 || count > 25000 {
			return artifactError("service_context_limit", "O contexto do serviço excede os limites de build.", "", 422, nil)
		}
		return copyFile(current, filepath.Join(target, filepath.FromSlash(relSlash)))
	})
	if err != nil {
		return 0, err
	}
	return count, nil
}

func copyHooks(source, contextDir string, hookMaterial []any) ([]any, error) {
	records := []any{}
	hooksRoot := filepath.Join(contextDir, "hooks")
	for index, rawItem := range hookMaterial {
		item := rawItem.(map[string]any)
		rel := textValue(item["path"])
		sourcePath := filepath.Join(source, filepath.FromSlash(rel))
		raw, err := os.ReadFile(sourcePath)
		if err != nil {
			return nil, artifactError("hook_script_not_found", fmt.Sprintf("O script %s não existe no snapshot.", rel), "hookScripts", 422, nil)
		}
		target := filepath.Join(hooksRoot, fmt.Sprintf("%02d-%s", index, path.Base(rel)))
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return nil, err
		}
		if err := os.WriteFile(target, raw, 0o755); err != nil {
			return nil, err
		}
		records = append(records, map[string]any{
			"path": rel, "sha256": sha256Hex(raw), "size": len(raw),
			"imagePath": "/opt/cloudiff/hooks/" + path.Base(target), "phase": textValue(item["phase"]),
		})
	}
	return records, nil
}

func imageHookRecords(hookMaterial []any) []any {
	records := []any{}
	for index, rawItem := range hookMaterial {
		item := rawItem.(map[string]any)
		rel := textValue(item["path"])
		records = append(records, map[string]any{
			"phase": textValue(item["phase"]), "path": rel, "sha256": textValue(item["sha256"]),
			"imagePath": "/opt/cloudiff/hooks/" + fmt.Sprintf("%02d-%s", index, path.Base(rel)),
		})
	}
	return records
}

func hookDockerfileRuns(hooks []any, phase string) string {
	lines := []string{}
	for _, rawHook := range hooks {
		hook, ok := objValue(rawHook)
		if !ok || textValue(hook["phase"]) != phase {
			continue
		}
		lines = append(lines, "RUN "+jsonList(toAnyList([]string{textValue(hook["imagePath"])})))
	}
	if len(lines) == 0 {
		return ""
	}
	return strings.Join(lines, "\n") + "\n"
}

func jsonList(values any) string {
	raw, err := marshalJSON(values)
	if err != nil {
		return "[]"
	}
	return string(raw)
}

func scanWithoutPaths(scan map[string]any) map[string]any {
	out := map[string]any{}
	for key, value := range scan {
		if strings.HasSuffix(key, "Path") {
			continue
		}
		out[key] = value
	}
	return out
}

func sortedMapKeys(values map[string]any) []any {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	out := make([]any, 0, len(keys))
	for _, key := range keys {
		out = append(out, key)
	}
	return out
}

func optCommand(command []string) any {
	if command == nil {
		return nil
	}
	return toAnyList(command)
}

func optInt(value *int) any {
	if value == nil {
		return nil
	}
	return *value
}

func toStringSlice(value any) []string {
	items, ok := arrValue(value)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		out = append(out, textValue(item))
	}
	return out
}

func catalogVersionOf(validation map[string]any) int {
	version, _ := intValue(validation["catalogVersion"])
	return version
}

func provisionDigest(validation map[string]any) string {
	if script, ok := objValue(validation["script"]); ok {
		if digest := textValue(script["digest"]); digest != "" {
			return digest
		}
	}
	return sha256Hex(nil)
}

func parseEnvFile(content string) map[string]string {
	values := map[string]string{}
	for _, rawLine := range strings.Split(content, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") || !strings.Contains(line, "=") {
			continue
		}
		parts := strings.SplitN(line, "=", 2)
		value := strings.TrimSpace(parts[1])
		value = strings.Trim(value, `"'`)
		values[strings.TrimSpace(parts[0])] = value
	}
	return values
}
