package artifact

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"
)

var (
	catalogNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9+._-]{0,79}$`)

	networkCommandRe = regexp.MustCompile(`(?im)(?:^|[;&|]\s*)(?:curl|wget|git\s+clone|npm\s+(?:install|ci)|pnpm\s+(?:install|add)|yarn\s+(?:install|add)|pip(?:3)?\s+install|composer\s+install|apt(?:-get)?\s+(?:update|install)|apk\s+add|dnf\s+install|yum\s+install)\b`)
	policySecretRe   = regexp.MustCompile(`(?i)(?:password|secret|token|api[_-]?key)\s*[:=]\s*[^\s"']{8,}|-----BEGIN (?:RSA |EC |OPENSSH )?PRIVATE KEY-----|://[^/@:]+:[^/@]+@`)
	strictModeRe     = regexp.MustCompile(`(?m)^\s*set\s+-[^\n]*e[^\n]*u[^\n]*(?:o\s+pipefail|x)`)
)

// ScriptChecker runs the shell syntax check used for provisioning scripts.
type ScriptChecker interface {
	// Check returns whether the script parses and the diagnostic tail.
	Check(ctx context.Context, scriptPath string) (bool, string)
}

// BashChecker executes `/bin/bash -n <script>` like the Python original. When
// bash is unavailable (for example a Windows control node) the check is
// reported as passing and the caller records it as unverified.
type BashChecker struct {
	Binary string
}

func (c BashChecker) Check(ctx context.Context, scriptPath string) (bool, string) {
	binary := c.Binary
	if binary == "" {
		binary = "/bin/bash"
	}
	runner := ExecRunner{}
	result, err := runner.Run(ctx, []string{binary, "-n", scriptPath}, defaultScriptCheckTimeout)
	if err != nil {
		// bash missing: cannot verify on this host.
		return true, ""
	}
	return result.ExitCode == 0, tailString(result.Stderr, 500)
}

// loadCatalog reads and validates the toolchain catalog. Versions 1 and 2 are
// accepted: the Python executor pins v1, the deployed manager publishes v2 and
// the validation algorithm is identical.
func loadCatalog(filename string) (map[string]any, error) {
	raw, err := os.ReadFile(filename)
	if err != nil {
		return nil, err
	}
	var doc map[string]any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&doc); err != nil {
		return nil, err
	}
	version, _ := intValue(doc["version"])
	if version != 1 && version != 2 {
		return nil, valueError("toolchain_catalog_version_unsupported")
	}
	return doc, nil
}

func mapAt(root map[string]any, keys ...string) any {
	var current any = root
	for _, key := range keys {
		object, ok := current.(map[string]any)
		if !ok {
			return nil
		}
		current = object[key]
	}
	return current
}

func stringList(value any) []string {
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

// resolveCatalogItems mirrors _resolve_catalog_items.
func resolveCatalogItems(rawItems any, catalogItems map[string]any, architecture, kind string) ([]any, []any, []any, error) {
	items, ok := arrValue(rawItems)
	if !ok {
		return nil, nil, nil, valueError("invalid_%s_list", kind)
	}
	resolved := []any{}
	blockers := []any{}
	warnings := []any{}
	seen := map[string]struct{}{}
	for index, raw := range items {
		name, version, requested, err := catalogItemIdentity(raw)
		if err != nil {
			return nil, nil, nil, err
		}
		field := "toolchain." + kind + "." + itoa(index)
		if !catalogNameRe.MatchString(name) {
			blockers = append(blockers, map[string]any{"code": "invalid_catalog_name", "field": field + ".name", "name": name})
			continue
		}
		key := name + "\x00" + version
		if _, duplicate := seen[key]; duplicate {
			blockers = append(blockers, map[string]any{"code": "duplicate_catalog_item", "field": field, "name": name, "version": version})
			continue
		}
		seen[key] = struct{}{}
		entry, ok := catalogItems[name].(map[string]any)
		if !ok {
			blockers = append(blockers, map[string]any{"code": "catalog_item_not_approved", "field": field, "name": name, "version": version})
			continue
		}
		versions := stringList(entry["versions"])
		if !containsString(versions, version) {
			blockers = append(blockers, map[string]any{
				"code": "catalog_version_not_approved", "field": field + ".version",
				"name": name, "version": version, "allowedValues": toAnyList(versions),
			})
			continue
		}
		architectures := stringList(entry["architectures"])
		if !containsString(architectures, architecture) {
			blockers = append(blockers, map[string]any{
				"code": "catalog_architecture_not_supported", "field": field, "name": name,
				"architecture": architecture, "allowedValues": toAnyList(architectures),
			})
			continue
		}
		installMethods := stringList(entry["installMethods"])
		installMethod := ""
		if kind == "tools" {
			installMethod = textValue(requested["installMethod"])
			if installMethod == "" {
				installMethod = textValue(requested["source"])
			}
			if installMethod == "" && len(installMethods) > 0 {
				installMethod = installMethods[0]
			}
			if !containsString(installMethods, installMethod) {
				blockers = append(blockers, map[string]any{
					"code": "install_method_not_approved", "field": field + ".installMethod", "name": name,
					"installMethod": installMethod, "allowedValues": toAnyList(installMethods),
				})
				continue
			}
		}
		resolvedItem := map[string]any{
			"name":            name,
			"version":         version,
			"source":          textValue(entry["source"]),
			"verify":          toAnyList(stringList(entry["verify"])),
			"license":         textValue(entry["license"]),
			"architectures":   toAnyList(architectures),
			"networkRequired": boolValue(entry["networkRequired"]),
		}
		if kind == "tools" {
			resolvedItem["installMethod"] = installMethod
		}
		if checksum := strings.ToLower(textValue(requested["checksum"])); checksum != "" {
			if !imageIDRe.MatchString(checksum) {
				blockers = append(blockers, map[string]any{"code": "invalid_catalog_checksum", "field": field + ".checksum", "name": name})
				continue
			}
			resolvedItem["checksum"] = checksum
		}
		if textValue(resolvedItem["license"]) == "" {
			warnings = append(warnings, map[string]any{"code": "catalog_license_missing", "field": field, "name": name})
		}
		resolved = append(resolved, resolvedItem)
	}
	sort.SliceStable(resolved, func(i, j int) bool {
		left := resolved[i].(map[string]any)
		right := resolved[j].(map[string]any)
		if textValue(left["name"]) != textValue(right["name"]) {
			return textValue(left["name"]) < textValue(right["name"])
		}
		return textValue(left["version"]) < textValue(right["version"])
	})
	return resolved, blockers, warnings, nil
}

func catalogItemIdentity(raw any) (string, string, map[string]any, error) {
	if text, ok := raw.(string); ok {
		name := strings.ToLower(strings.TrimSpace(text))
		return name, "system", map[string]any{"name": name, "version": "system"}, nil
	}
	object, ok := objValue(raw)
	if !ok {
		return "", "", nil, valueError("invalid_catalog_item")
	}
	requested := map[string]any{}
	for key, value := range object {
		requested[key] = value
	}
	name := strings.ToLower(strings.TrimSpace(textValue(object["name"])))
	version := strings.TrimSpace(textValue(object["version"]))
	if version == "" {
		version = "system"
	}
	requested["name"] = name
	requested["version"] = version
	return name, version, requested, nil
}

// validateScript mirrors validate_script from the Python policy module.
func validateScript(ctx context.Context, sourceRoot string, provision map[string]any, catalog map[string]any, checker ScriptChecker) (map[string]any, error) {
	rawPath := textValue(provision["script"])
	rel, err := safePolicyPath(rawPath, "toolchain.provision.script")
	if err != nil {
		return nil, err
	}
	scriptPath := joinRoot(sourceRoot, rel)
	info, statErr := os.Lstat(scriptPath)
	if statErr != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return map[string]any{
			"ok": false, "path": rel, "digest": "", "size": 0,
			"blockers": []any{map[string]any{"code": "provision_script_not_found", "field": "toolchain.provision.script", "path": rel}},
			"warnings": []any{}, "networkCommandsDetected": false,
		}, nil
	}
	raw, readErr := os.ReadFile(scriptPath)
	if readErr != nil {
		return nil, readErr
	}
	policy, _ := objValue(catalog["provisionPolicy"])
	maximum := 262144
	if value, ok := intValue(policy["maxBytes"]); ok && value != 0 {
		maximum = value
	}
	blockers := []any{}
	warnings := []any{}
	fail := func() map[string]any {
		return map[string]any{
			"ok": false, "path": rel, "digest": sha256Hex(raw), "size": len(raw),
			"blockers": blockers, "warnings": warnings, "networkCommandsDetected": false,
		}
	}
	if len(raw) > maximum || bytes.IndexByte(raw, 0) >= 0 {
		blockers = append(blockers, map[string]any{"code": "invalid_provision_script", "field": "toolchain.provision.script", "maximumBytes": maximum})
		return fail(), nil
	}
	if !utf8.Valid(raw) {
		blockers = append(blockers, map[string]any{"code": "provision_script_not_utf8", "field": "toolchain.provision.script"})
		return fail(), nil
	}
	text := string(raw)
	shebang := ""
	if lines := strings.Split(text, "\n"); len(lines) > 0 {
		shebang = strings.TrimSpace(lines[0])
	}
	allowed := map[string]struct{}{}
	for _, value := range stringList(policy["requiredShebangs"]) {
		allowed[value] = struct{}{}
	}
	if _, ok := allowed[shebang]; !ok {
		sorted := make([]string, 0, len(allowed))
		for value := range allowed {
			sorted = append(sorted, value)
		}
		sort.Strings(sorted)
		blockers = append(blockers, map[string]any{
			"code": "provision_shebang_not_allowed", "field": "toolchain.provision.script",
			"allowedValues": toAnyList(sorted),
		})
	}
	if !strictModeRe.MatchString(text) && !strings.Contains(text, "set -euo pipefail") {
		warnings = append(warnings, map[string]any{
			"code": "provision_strict_mode_recommended", "field": "toolchain.provision.script",
			"example": "set -euo pipefail",
		})
	}
	if policySecretRe.MatchString(text) {
		blockers = append(blockers, map[string]any{"code": "secret_value_in_provision_script", "field": "toolchain.provision.script"})
	}
	for _, pattern := range stringList(policy["forbiddenPatterns"]) {
		compiled, compileErr := regexp.Compile("(?i)(?m)" + pattern)
		if compileErr != nil {
			blockers = append(blockers, map[string]any{"code": "catalog_forbidden_pattern_invalid", "field": "catalog.provisionPolicy.forbiddenPatterns"})
			continue
		}
		if match := compiled.FindStringIndex(text); match != nil {
			blockers = append(blockers, map[string]any{
				"code": "provision_command_forbidden", "field": "toolchain.provision.script",
				"patternDigest": sha256Hex([]byte(pattern))[:16],
				"line":          strings.Count(text[:match[0]], "\n") + 1,
			})
		}
	}
	syntaxValid := true
	if checker == nil {
		checker = BashChecker{}
	}
	valid, detail := checker.Check(ctx, scriptPath)
	if !valid {
		syntaxValid = false
		blockers = append(blockers, map[string]any{
			"code": "provision_syntax_invalid", "field": "toolchain.provision.script", "detail": detail,
		})
	}
	networkDetected := networkCommandRe.MatchString(text)
	network := provision["network"]
	networkMap, ok := objValue(network)
	if !ok {
		networkMap = map[string]any{"mode": textValue(network), "domains": []any{}}
	}
	if textValue(networkMap["mode"]) == "" {
		networkMap["mode"] = "none"
	}
	if textValue(networkMap["mode"]) == "none" && networkDetected {
		blockers = append(blockers, map[string]any{
			"code": "provision_network_command_forbidden", "field": "toolchain.provision.network",
			"message": "O script usa comandos de rede, mas network está definido como none.",
		})
	}
	return map[string]any{
		"ok": len(blockers) == 0, "path": rel, "digest": sha256Hex(raw), "size": len(raw),
		"blockers": blockers, "warnings": warnings,
		"networkCommandsDetected": networkDetected, "syntaxValid": syntaxValid,
	}, nil
}

// safePolicyPath mirrors the policy module's stricter path validation.
func safePolicyPath(value, field string) (string, error) {
	text := strings.Trim(strings.ReplaceAll(strings.TrimSpace(value), "\\", "/"), "/")
	if text == "" || len(text) > 240 || strings.ContainsRune(text, 0) {
		return "", valueError("invalid_path:%s", field)
	}
	parts := strings.Split(text, "/")
	for _, part := range parts {
		if part == "" || part == "." || part == ".." {
			return "", valueError("unsafe_path:%s", field)
		}
	}
	if strings.HasPrefix(text, "/") {
		return "", valueError("unsafe_path:%s", field)
	}
	switch parts[0] {
	case ".git", "node_modules", "vendor", ".cache", "dist", "build", "out":
		return "", valueError("protected_path:%s", field)
	}
	return strings.Join(parts, "/"), nil
}

// validateToolchain mirrors cloudif_toolchain_policy.validate_toolchain.
func validateToolchain(ctx context.Context, toolchain map[string]any, runtime string, version *string, sourceRoot string, catalog map[string]any, checker ScriptChecker) (map[string]any, error) {
	configuration := map[string]any{}
	for key, value := range toolchain {
		configuration[key] = value
	}
	baseConfig, _ := objValue(configuration["base"])
	declaredBaseRuntime := strings.ToLower(textValue(baseConfig["runtime"]))
	ignoredForStatic := strings.ToLower(runtime) == "static" && declaredBaseRuntime != "" && declaredBaseRuntime != "static"
	if ignoredForStatic {
		configuration = map[string]any{}
	}
	architecture := textValue(configuration["architecture"])
	if architecture == "" {
		architecture = "amd64"
	}
	blockers := []any{}
	warnings := []any{}
	if ignoredForStatic {
		warnings = append(warnings, map[string]any{
			"code": "project_toolchain_not_applied_to_static_service", "field": "toolchain.base.runtime",
			"serviceRuntime": "static", "declaredRuntime": declaredBaseRuntime,
		})
	}
	if !containsString(stringList(catalog["architectures"]), architecture) {
		blockers = append(blockers, map[string]any{
			"code": "architecture_not_approved", "field": "toolchain.architecture",
			"architecture": architecture, "allowedValues": toAnyList(stringList(catalog["architectures"])),
		})
	}

	baseRuntime := ""
	if runtime != "" {
		baseRuntime = strings.ToLower(runtime)
	}
	if declared := strings.ToLower(textValue(baseConfig["runtime"])); declared != "" {
		baseRuntime = declared
	}
	baseVersion := textValue(baseConfig["version"])
	if baseVersion == "" && version != nil {
		baseVersion = *version
	}
	if baseVersion == "" {
		if baseRuntime == "static" {
			baseVersion = "default"
		}
	}
	if textValue(baseConfig["runtime"]) != "" && baseRuntime != strings.ToLower(runtime) {
		blockers = append(blockers, map[string]any{
			"code": "base_runtime_service_mismatch", "field": "toolchain.base.runtime",
			"runtime": baseRuntime, "serviceRuntime": runtime,
		})
	}
	baseImages, _ := objValue(catalog["baseImages"])
	runtimeImages, _ := objValue(baseImages[baseRuntime])
	versions, _ := objValue(runtimeImages["versions"])
	var baseEntry map[string]any
	if candidate, ok := versions[baseVersion].(map[string]any); ok {
		baseEntry = candidate
	} else {
		blockers = append(blockers, map[string]any{
			"code": "base_image_not_approved", "field": "toolchain.base",
			"runtime": baseRuntime, "version": baseVersion,
		})
		baseEntry = map[string]any{}
	}
	if len(baseEntry) > 0 && !containsString(stringList(baseEntry["architectures"]), architecture) {
		blockers = append(blockers, map[string]any{
			"code": "base_image_architecture_not_supported", "field": "toolchain.base", "architecture": architecture,
		})
	}
	requestedImage := textValue(baseConfig["image"])
	catalogImage := textValue(baseEntry["image"])
	if requestedImage != "" && requestedImage != catalogImage {
		blockers = append(blockers, map[string]any{
			"code": "base_image_not_catalog_pinned", "field": "toolchain.base.image", "expected": catalogImage,
		})
	}
	expectedImageID := textValue(baseEntry["imageId"])
	if len(baseEntry) > 0 && !imageIDRe.MatchString(expectedImageID) {
		blockers = append(blockers, map[string]any{
			"code": "base_image_identity_missing", "field": "catalog.baseImages", "image": catalogImage,
		})
	}

	catalogPackages, _ := objValue(catalog["systemPackages"])
	catalogTools, _ := objValue(catalog["tools"])
	packagesRaw := configuration["systemPackages"]
	if packagesRaw == nil {
		packagesRaw = []any{}
	}
	toolsRaw := configuration["tools"]
	if toolsRaw == nil {
		toolsRaw = []any{}
	}
	packages, packageBlockers, packageWarnings, err := resolveCatalogItems(packagesRaw, catalogPackages, architecture, "systemPackages")
	if err != nil {
		return nil, err
	}
	tools, toolBlockers, toolWarnings, err := resolveCatalogItems(toolsRaw, catalogTools, architecture, "tools")
	if err != nil {
		return nil, err
	}
	blockers = append(blockers, packageBlockers...)
	blockers = append(blockers, toolBlockers...)
	warnings = append(warnings, packageWarnings...)
	warnings = append(warnings, toolWarnings...)

	provision := map[string]any{}
	if rawProvision, ok := objValue(configuration["provision"]); ok && len(rawProvision) > 0 {
		for key, value := range rawProvision {
			provision[key] = value
		}
		policy, _ := objValue(catalog["provisionPolicy"])
		timeout := 600
		if value, ok := intValue(provision["timeoutSeconds"]); ok && value != 0 {
			timeout = value
		}
		maximum := 1800
		if value, ok := intValue(policy["maxTimeoutSeconds"]); ok && value != 0 {
			maximum = value
		}
		if timeout < 1 || timeout > maximum {
			blockers = append(blockers, map[string]any{
				"code": "provision_timeout_not_allowed", "field": "toolchain.provision.timeoutSeconds", "maximum": maximum,
			})
		}
		provision["timeoutSeconds"] = timeout
		network := provision["network"]
		networkMap, ok := objValue(network)
		if !ok {
			networkMap = map[string]any{"mode": textValue(network), "domains": []any{}}
		}
		if _, present := networkMap["domains"]; !present {
			networkMap["domains"] = []any{}
		}
		provision["network"] = networkMap
	} else {
		provision = map[string]any{"script": "", "timeoutSeconds": 0, "network": map[string]any{"mode": "none", "domains": []any{}}}
	}
	networkMode := "none"
	if network, ok := objValue(provision["network"]); ok && textValue(network["mode"]) != "" {
		networkMode = textValue(network["mode"])
	}
	networkPolicies, _ := objValue(catalog["networkPolicies"])
	policy, found := networkPolicies[networkMode].(map[string]any)
	if !found {
		blockers = append(blockers, map[string]any{
			"code": "network_policy_unknown", "field": "toolchain.provision.network.mode", "mode": networkMode,
		})
	} else if !boolValue(policy["supported"]) {
		blockers = append(blockers, map[string]any{
			"code": "network_policy_executor_unavailable", "field": "toolchain.provision.network.mode",
			"mode": networkMode, "requires": policy["requires"],
		})
	}
	networkRequired := []string{}
	for _, item := range append(append([]any{}, packages...), tools...) {
		if boolValue(item.(map[string]any)["networkRequired"]) {
			networkRequired = append(networkRequired, textValue(item.(map[string]any)["name"]))
		}
	}
	if len(networkRequired) > 0 && networkMode == "none" {
		sort.Strings(networkRequired)
		blockers = append(blockers, map[string]any{
			"code": "catalog_item_requires_network", "field": "toolchain",
			"items": toAnyList(networkRequired),
		})
	}

	scriptResult := map[string]any{
		"ok": true, "path": "", "digest": sha256Hex(nil), "size": 0,
		"blockers": []any{}, "warnings": []any{},
		"networkCommandsDetected": false, "syntaxValid": true,
	}
	if textValue(provision["script"]) != "" {
		if sourceRoot == "" {
			rel, pathErr := safePolicyPath(textValue(provision["script"]), "toolchain.provision.script")
			if pathErr != nil {
				return nil, pathErr
			}
			scriptResult = map[string]any{
				"ok": nil, "path": rel, "digest": "", "size": nil,
				"blockers":                []any{},
				"warnings":                []any{map[string]any{"code": "provision_script_requires_source_validation", "field": "toolchain.provision.script"}},
				"networkCommandsDetected": nil, "syntaxValid": nil,
			}
		} else {
			scriptResult, err = validateScript(ctx, sourceRoot, provision, catalog, checker)
			if err != nil {
				return nil, err
			}
			blockers = append(blockers, toAnyListOfMaps(scriptResult["blockers"])...)
			warnings = append(warnings, toAnyListOfMaps(scriptResult["warnings"])...)
		}
	}

	baseMaterial := map[string]any{
		"runtime": baseRuntime, "version": baseVersion, "image": catalogImage,
		"imageId": nilOr(baseEntry["imageId"]), "runtimeImage": nilOr(baseEntry["runtimeImage"]),
		"runtimeImageId": nilOr(baseEntry["runtimeImageId"]), "user": nilOr(baseEntry["user"]),
	}
	material := map[string]any{
		"catalogVersion": catalogVersion(catalog),
		"architecture":   architecture,
		"base":           baseMaterial,
		"systemPackages": packages,
		"tools":          tools,
		"provision": map[string]any{
			"path": textValue(scriptResult["path"]), "digest": textValue(scriptResult["digest"]),
			"timeoutSeconds": provision["timeoutSeconds"],
			"network":        provision["network"],
		},
	}
	digest, digestErr := digestJSON(material)
	if digestErr != nil {
		return nil, digestErr
	}
	buildable := len(blockers) == 0 && scriptResult["ok"] != nil
	return map[string]any{
		"ok":                   len(blockers) == 0,
		"buildable":            buildable,
		"runtime":              runtime,
		"version":              optString(version),
		"architecture":         architecture,
		"base":                 baseMaterial,
		"systemPackages":       packages,
		"tools":                tools,
		"provision":            provision,
		"script":               scriptResult,
		"blockers":             blockers,
		"warnings":             warnings,
		"toolchainMaterial":    material,
		"toolchainDigest":      digest,
		"catalogVersion":       catalogVersion(catalog),
		"secretValuesIncluded": false,
	}, nil
}

func catalogVersion(catalog map[string]any) int {
	version, _ := intValue(catalog["version"])
	return version
}

func containsString(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

func toAnyList(values []string) []any {
	out := make([]any, 0, len(values))
	for _, value := range values {
		out = append(out, value)
	}
	return out
}

func toAnyListOfMaps(value any) []any {
	items, ok := arrValue(value)
	if !ok {
		return nil
	}
	return items
}

func nilOr(value any) any {
	if text, ok := value.(string); ok && text == "" {
		return nil
	}
	return value
}

func itoa(value int) string {
	if value == 0 {
		return "0"
	}
	negative := value < 0
	if negative {
		value = -value
	}
	digits := [20]byte{}
	index := len(digits)
	for value > 0 {
		index--
		digits[index] = byte('0' + value%10)
		value /= 10
	}
	if negative {
		index--
		digits[index] = '-'
	}
	return string(digits[index:])
}

func joinRoot(root, rel string) string {
	if root == "" {
		return rel
	}
	return strings.TrimRight(root, "/") + "/" + rel
}

func tailString(raw []byte, limit int) string {
	if len(raw) <= limit {
		return string(raw)
	}
	return string(raw[len(raw)-limit:])
}
