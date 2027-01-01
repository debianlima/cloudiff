package executor

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"cloudiff.local/agents/multiservice-deployment-executor/internal/contract"
	"cloudiff.local/agents/multiservice-deployment-executor/internal/jsonx"
	"cloudiff.local/agents/multiservice-deployment-executor/internal/state"
)

type previewService struct {
	Service   string
	Container string
	Row       map[string]any
	Aliases   []string
}

type previewRuntime struct {
	Name     string
	Checkout string
	Commit   string
	Row      map[string]any
	Services []previewService
	EdgePort int
}

func resolvePath(value string) string {
	absolute, err := filepath.Abs(value)
	if err != nil {
		absolute = value
	}
	if resolved, err := filepath.EvalSymlinks(absolute); err == nil {
		return resolved
	}
	return absolute
}

// previewRuntimeRow mirrors _preview_runtime_row().
func (e *Executor) previewRuntimeRow(ctx context.Context, slug string, publicNumber, generation int, expectedCommit, appContainer, sourceCheckout string) (*previewRuntime, error) {
	if !contract.SlugPattern.MatchString(slug) || publicNumber < 1 || publicNumber > 999999999 || generation < 1 || generation > 999999 {
		return nil, contract.BadRequest("invalid_preview_runtime_request", "Identidade do Preview é inválida.", nil)
	}
	numbered := fmt.Sprintf("cloudif-p%d-w%d-preview-app", publicNumber, generation)
	sourceLinked := "cloudif-" + slug + "-preview-app"
	generic := fmt.Sprintf("cloudif-p%d-preview-web", publicNumber)
	name := strings.TrimSpace(appContainer)
	if name == "" {
		name = numbered
	}
	allowed := map[string]bool{numbered: true, sourceLinked: true}
	if generation == 1 {
		allowed[generic] = true
	}
	if !allowed[name] {
		return nil, contract.Conflict("preview_runtime_identity_invalid", "Nome do app do Preview não é uma identidade permitida.", nil)
	}
	rows, err := e.inspect(ctx, name)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, contract.NotFound("preview_runtime_app_not_found", "O app do Preview não foi localizado.", jsonx.O("container", name))
	}
	row := rows[0]
	containerState := obj(row["State"])
	config := obj(row["Config"])
	labels := obj(config["Labels"])
	host := obj(row["HostConfig"])
	if !contract.AsBool(containerState["Running"]) || contract.AsBool(containerState["Restarting"]) || contract.AsBool(containerState["Dead"]) {
		return nil, contract.Conflict("preview_runtime_app_not_running", "O app do Preview não está ativo.", jsonx.O("container", name))
	}
	projectLabel := contract.PyStr(labels["org.cloudiff.project"])
	if projectLabel == "" {
		projectLabel = contract.PyStr(labels["cloudif.project"])
	}
	stageLabel := contract.PyStr(labels["org.cloudiff.stage"])
	if stageLabel == "" {
		stageLabel = contract.PyStr(labels["com.cloudiff.environment"])
	}
	if stageLabel == "" {
		stageLabel = contract.PyStr(labels["cloudif.stage"])
	}
	if projectLabel != slug || (stageLabel != "preview" && stageLabel != "restored-candidate") {
		return nil, contract.Conflict("preview_runtime_identity_invalid", "O app do Preview não corresponde ao projeto/estágio solicitado.", jsonx.O("container", name))
	}
	declaredPublic := contract.PyStr(labels["org.cloudiff.public-number"])
	if declaredPublic == "" {
		declaredPublic = contract.PyStr(labels["cloudif.public-number"])
	}
	declaredStage := contract.PyStr(labels["org.cloudiff.stage-number"])
	if declaredStage == "" {
		declaredStage = contract.PyStr(labels["cloudif.stage-number"])
	}
	if declaredPublic != "" && declaredPublic != strconv.Itoa(publicNumber) {
		return nil, contract.Conflict("preview_runtime_identity_invalid", "O número público do app diverge do Preview.", nil)
	}
	if declaredStage != "" && declaredStage != strconv.Itoa(generation) {
		return nil, contract.Conflict("preview_runtime_identity_invalid", "A geração do app diverge do Preview.", nil)
	}
	networkMode := contract.PyStr(host["NetworkMode"])
	if contract.AsBool(host["Privileged"]) || networkMode == "host" || strings.HasPrefix(networkMode, "container:") || len(arr(host["Devices"])) > 0 || len(arr(host["DeviceRequests"])) > 0 {
		return nil, contract.Conflict("preview_runtime_security_blocked", "O app do Preview usa privilégio/device/network mode não publicável.", nil)
	}
	dangerous := []string{}
	for _, raw := range arr(host["CapAdd"]) {
		capability := strings.ToUpper(contract.PyStr(raw))
		if dangerousCapabilities[capability] {
			dangerous = append(dangerous, capability)
		}
	}
	if len(dangerous) > 0 {
		sort.Strings(dangerous)
		return nil, contract.Conflict("preview_runtime_capability_blocked", "O app do Preview usa capability não publicável.", jsonx.O("capabilities", dangerous))
	}
	defaultCheckout := resolvePath(filepath.Join("/etc/komodo/stacks", "cloudif-"+slug))
	sourceLinkCheckout := resolvePath(filepath.Join("/srv/cloudif", slug, "preview", "source"))
	checkout := defaultCheckout
	if sourceCheckout != "" {
		checkout = resolvePath(sourceCheckout)
	}
	if checkout != defaultCheckout && checkout != sourceLinkCheckout {
		return nil, contract.Conflict("preview_runtime_checkout_invalid", "Checkout do Preview não pertence a uma raiz autorizada.", nil)
	}
	if _, err := os.Stat(filepath.Join(checkout, ".git")); err != nil {
		return nil, contract.Conflict("preview_runtime_git_unavailable", "Checkout Forgejo do Preview não foi localizado.", nil)
	}
	commit := e.gitHead(ctx, checkout)
	if !contract.CommitPattern.MatchString(commit) {
		return nil, contract.Conflict("preview_runtime_git_unavailable", "Checkout Forgejo do Preview não possui HEAD válido.", nil)
	}
	if expectedCommit != "" && !matchesDigest(commit, expectedCommit) {
		return nil, contract.Conflict("preview_runtime_source_commit_changed", "O HEAD Forgejo mudou desde a validação do Preview.", nil)
	}
	runtimeCommit := strings.ToLower(strings.TrimSpace(contract.PyStr(labels["org.cloudiff.source-commit"])))
	if runtimeCommit == "" {
		runtimeCommit = strings.ToLower(strings.TrimSpace(contract.PyStr(labels["com.cloudiff.source-commit"])))
	}
	if runtimeCommit != "" && runtimeCommit != commit {
		return nil, contract.Conflict("preview_runtime_source_commit_mismatch", "O app do Preview não corresponde ao HEAD Forgejo validado.", nil)
	}
	services, err := e.previewRuntimeServices(ctx, slug, publicNumber, generation, name, row)
	if err != nil {
		return nil, err
	}
	edgePort, err := e.previewRuntimeEdgePort(ctx, row, publicNumber, generation)
	if err != nil {
		return nil, err
	}
	return &previewRuntime{Name: name, Checkout: checkout, Commit: commit, Row: row, Services: services, EdgePort: edgePort}, nil
}

func previewAliases(row map[string]any, name string) []string {
	aliases := map[string]bool{strings.TrimSpace(name): true}
	short := contract.PyStr(row["Id"])
	if len(short) > 12 {
		short = short[:12]
	}
	for _, raw := range obj(path(row, "NetworkSettings", "Networks")) {
		entry := obj(raw)
		for _, alias := range arr(entry["Aliases"]) {
			value := strings.TrimSpace(contract.PyStr(alias))
			if value != "" && value != short {
				aliases[value] = true
			}
		}
	}
	out := []string{}
	for alias := range aliases {
		if contract.BackendPattern.MatchString(alias) {
			out = append(out, alias)
		}
	}
	sort.Strings(out)
	return out
}

// previewRuntimeServices mirrors _preview_runtime_services().
func (e *Executor) previewRuntimeServices(ctx context.Context, slug string, publicNumber, generation int, appName string, appRow map[string]any) ([]previewService, error) {
	rows := []previewService{{Service: "app", Container: appName, Row: appRow, Aliases: previewAliases(appRow, appName)}}
	sourceLinked := "cloudif-" + slug + "-preview-app"
	if appName != sourceLinked {
		return rows, nil
	}
	prefix := "cloudif-" + slug + "-preview-"
	names := splitLines(e.docker(ctx, 30*time.Second, "ps", "-a", "--format", "{{.Names}}").Stdout)
	sorted := map[string]bool{}
	for _, name := range names {
		sorted[name] = true
	}
	unique := make([]string, 0, len(sorted))
	for name := range sorted {
		unique = append(unique, name)
	}
	sort.Strings(unique)
	for _, candidate := range unique {
		if candidate == appName || !strings.HasPrefix(candidate, prefix) {
			continue
		}
		service := strings.TrimSpace(strings.TrimPrefix(candidate, prefix))
		if !contract.ServicePattern.MatchString(service) {
			continue
		}
		inspected, err := e.inspect(ctx, candidate)
		if err != nil || len(inspected) == 0 {
			continue
		}
		row := inspected[0]
		containerState := obj(row["State"])
		labels := labelsOf(row)
		host := obj(row["HostConfig"])
		projectLabel := contract.PyStr(labels["org.cloudiff.project"])
		if projectLabel == "" {
			projectLabel = contract.PyStr(labels["com.cloudiff.project"])
		}
		if projectLabel == "" {
			projectLabel = contract.PyStr(labels["cloudif.project"])
		}
		stageLabel := contract.PyStr(labels["org.cloudiff.stage"])
		if stageLabel == "" {
			stageLabel = contract.PyStr(labels["com.cloudiff.environment"])
		}
		if stageLabel == "" {
			stageLabel = contract.PyStr(labels["cloudif.stage"])
		}
		if projectLabel != slug || (stageLabel != "preview" && stageLabel != "restored-candidate") {
			continue
		}
		if !contract.AsBool(containerState["Running"]) || contract.AsBool(containerState["Restarting"]) || contract.AsBool(containerState["Dead"]) {
			return nil, contract.Conflict("preview_runtime_companion_not_running", "Serviço companheiro do Preview não está ativo.", jsonx.O("service", service, "container", candidate))
		}
		networkMode := contract.PyStr(host["NetworkMode"])
		if contract.AsBool(host["Privileged"]) || networkMode == "host" || strings.HasPrefix(networkMode, "container:") || len(arr(host["Devices"])) > 0 || len(arr(host["DeviceRequests"])) > 0 {
			return nil, contract.Conflict("preview_runtime_security_blocked", "Serviço companheiro usa privilégio/device/network mode não publicável.", jsonx.O("service", service))
		}
		dangerous := []string{}
		for _, raw := range arr(host["CapAdd"]) {
			capability := strings.ToUpper(contract.PyStr(raw))
			if dangerousCapabilities[capability] {
				dangerous = append(dangerous, capability)
			}
		}
		if len(dangerous) > 0 {
			sort.Strings(dangerous)
			return nil, contract.Conflict("preview_runtime_capability_blocked", "Serviço companheiro usa capability não publicável.", jsonx.O("service", service, "capabilities", dangerous))
		}
		rows = append(rows, previewService{Service: service, Container: candidate, Row: row, Aliases: previewAliases(row, candidate)})
	}
	namesSeen := map[string]bool{}
	for _, row := range rows {
		if namesSeen[row.Service] {
			return nil, contract.Conflict("preview_runtime_service_duplicate", "Preview possui serviços com identidade duplicada.", nil)
		}
		namesSeen[row.Service] = true
	}
	if len(rows) > contract.MaxServices {
		return nil, contract.Conflict("preview_runtime_service_limit", "Preview excede o número máximo de serviços publicáveis.", jsonx.O("count", len(rows), "limit", contract.MaxServices))
	}
	sort.SliceStable(rows, func(i, j int) bool {
		if (rows[i].Service == "app") != (rows[j].Service == "app") {
			return rows[i].Service == "app"
		}
		if rows[i].Service != rows[j].Service {
			return rows[i].Service < rows[j].Service
		}
		return rows[i].Container < rows[j].Container
	})
	return rows, nil
}

// previewBindRef mirrors _preview_runtime_bind_ref().
func (e *Executor) previewBindRef(source, checkout string, publicNumber, generation int, projectRoot string) (string, error) {
	resolved := resolvePath(source)
	checkoutResolved := resolvePath(checkout)
	stageRoot := resolvePath(fmt.Sprintf("/srv/cloudif/stage-runtime/p%d/w%d", publicNumber, generation))
	previewDataBase := resolvePath(e.cfg.PreviewDataRoot)
	previewDataRoot := resolvePath(filepath.Join(previewDataBase, fmt.Sprintf("p%d", publicNumber), fmt.Sprintf("w%d", generation)))
	type root struct {
		label string
		path  string
	}
	roots := []root{
		{"checkout", checkoutResolved},
		{"stage-runtime", stageRoot},
		{"preview-data", previewDataRoot},
	}
	if projectRoot != "" {
		roots = append(roots, root{"project-runtime", resolvePath(projectRoot)})
	}
	for _, candidate := range roots {
		relative, err := filepath.Rel(candidate.path, resolved)
		if err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
			return candidate.label + "/" + filepath.ToSlash(relative), nil
		}
	}
	return "", contract.Conflict("preview_runtime_bind_outside_allowed_roots", "Bind do Preview está fora do checkout/stage-runtime/preview-data/projeto permitido.", nil)
}

var proxyPassPattern = regexp.MustCompile(`proxy_pass\s+http://[^\s;:]+:(\d{1,5})`)

// previewRuntimeEdgePort mirrors _preview_runtime_edge_port().
func (e *Executor) previewRuntimeEdgePort(ctx context.Context, row map[string]any, publicNumber, generation int) (int, error) {
	if port, err := e.composePublicPort(row); err == nil {
		return port, nil
	}
	gateway := fmt.Sprintf("cloudif-p%d-w%d-preview-web", publicNumber, generation)
	inspected, err := e.inspect(ctx, gateway)
	if err != nil || len(inspected) == 0 {
		return 0, contract.Conflict("preview_runtime_public_port_ambiguous", "O app não declara porta pública e a bridge Wn não foi localizada.", nil)
	}
	if !contract.AsBool(path(inspected[0], "State", "Running")) {
		return 0, contract.Conflict("preview_runtime_public_port_ambiguous", "A bridge Wn não está ativa para resolver a porta do app.", nil)
	}
	rendered := e.docker(ctx, 30*time.Second, "exec", gateway, "nginx", "-T")
	if !rendered.OK() {
		return 0, contract.Conflict("preview_runtime_public_port_ambiguous", "Não foi possível inspecionar a bridge Wn.", nil)
	}
	ports := []int{}
	seen := map[int]bool{}
	for _, match := range proxyPassPattern.FindAllStringSubmatch(rendered.Stdout, -1) {
		port, err := strconv.Atoi(match[1])
		if err == nil && port >= 1 && port <= 65535 && !seen[port] {
			seen[port] = true
			ports = append(ports, port)
		}
	}
	sort.Ints(ports)
	if len(ports) != 1 {
		return 0, contract.Conflict("preview_runtime_public_port_ambiguous", "A bridge Wn não possui uma única porta upstream publicável.", jsonx.O("ports", ports))
	}
	return ports[0], nil
}

// PreviewRuntimeSourceState mirrors preview_runtime_source_state().
func (e *Executor) PreviewRuntimeSourceState(ctx context.Context, slug string, publicNumber, generation int, expectedCommit, appContainer, sourceCheckout string) (any, error) {
	runtime, err := e.previewRuntimeRow(ctx, slug, publicNumber, generation, expectedCommit, appContainer, sourceCheckout)
	if err != nil {
		return nil, err
	}
	return e.previewRuntimeSourceObject(ctx, runtime, slug, publicNumber, generation)
}

func (e *Executor) previewRuntimeSourceObject(ctx context.Context, runtime *previewRuntime, slug string, publicNumber, generation int) (any, error) {
	projectRoot := ""
	if runtime.Name == "cloudif-"+slug+"-preview-app" {
		projectRoot = resolvePath(filepath.Join("/srv/cloudif", slug))
	}
	safe := []jsonx.Object{}
	for _, service := range runtime.Services {
		row := service.Row
		config := obj(row["Config"])
		host := obj(row["HostConfig"])
		mounts := []jsonx.Object{}
		for _, rawMount := range arr(row["Mounts"]) {
			mount := obj(rawMount)
			kind := contract.PyStr(mount["Type"])
			destination := contract.PyStr(mount["Destination"])
			rw := contract.AsBool(mount["RW"])
			if (kind != "volume" && kind != "bind") || !strings.HasPrefix(destination, "/") {
				return nil, contract.Conflict("preview_runtime_mount_unsupported", "Mount do Preview não é publicável.", jsonx.O("service", service.Service, "type", kind, "destination", destination))
			}
			var sourceRef string
			if kind == "volume" {
				sourceRef = contract.PyStr(mount["Name"])
			} else {
				reference, bindErr := e.previewBindRef(contract.PyStr(mount["Source"]), runtime.Checkout, publicNumber, generation, projectRoot)
				if bindErr != nil {
					return nil, bindErr
				}
				sourceRef = reference
			}
			mounts = append(mounts, jsonx.O("type", kind, "sourceRef", sourceRef, "destination", destination, "rw", rw))
		}
		networks := obj(path(row, "NetworkSettings", "Networks"))
		networkContract := []jsonx.Object{}
		requiresEgress := false
		networkNames := make([]string, 0, len(networks))
		for name := range networks {
			networkNames = append(networkNames, name)
		}
		sort.Strings(networkNames)
		for _, name := range networkNames {
			internal := e.networkInternal(ctx, name)
			networkContract = append(networkContract, jsonx.O("name", name, "internal", internal, "publication", name == PublicationNetwork))
			if name != PublicationNetwork && !internal {
				requiresEgress = true
			}
		}
		ports := composeTCPPorts(row)
		port := 0
		if service.Service == "app" {
			port = runtime.EdgePort
		} else if len(ports) == 1 {
			port = ports[0]
		}
		environment := []string{}
		for _, raw := range arr(config["Env"]) {
			environment = append(environment, contract.PyStr(raw))
		}
		sort.Strings(environment)
		material := map[string]any{
			"service":            service.Service,
			"source_container":   service.Container,
			"network_aliases":    service.Aliases,
			"image_id":           contract.PyStr(row["Image"]),
			"environment_digest": contract.DigestOf(environment),
			"environment_names":  envNames(environment),
			"entrypoint":         arr(config["Entrypoint"]),
			"cmd":                arr(config["Cmd"]),
			"user":               contract.PyStr(config["User"]),
			"working_dir":        contract.PyStr(config["WorkingDir"]),
			"mounts":             mounts,
			"rootfs_overlays":    []any{},
			"rootfs_snapshot":    "full-export",
			"ports":              ports,
			"port":               port,
			"source_networks":    networkContract,
			"requires_egress":    requiresEgress,
			"cap_add":            sortedStrings(arr(host["CapAdd"])),
			"cap_drop":           sortedStrings(arr(host["CapDrop"])),
			"read_only":          contract.AsBool(host["ReadonlyRootfs"]),
		}
		material["service_digest"] = contract.DigestOf(material)
		safe = append(safe, jsonx.O(
			"service", service.Service,
			"source_container", service.Container,
			"network_aliases", service.Aliases,
			"image_id", contract.PyStr(row["Image"]),
			"environment_digest", contract.DigestOf(environment),
			"environment_names", envNames(environment),
			"entrypoint", arr(config["Entrypoint"]),
			"cmd", arr(config["Cmd"]),
			"user", contract.PyStr(config["User"]),
			"working_dir", contract.PyStr(config["WorkingDir"]),
			"mounts", mounts,
			"rootfs_overlays", []any{},
			"rootfs_snapshot", "full-export",
			"ports", ports,
			"port", port,
			"source_networks", networkContract,
			"requires_egress", requiresEgress,
			"cap_add", sortedStrings(arr(host["CapAdd"])),
			"cap_drop", sortedStrings(arr(host["CapDrop"])),
			"read_only", contract.AsBool(host["ReadonlyRootfs"]),
			"service_digest", material["service_digest"],
		))
	}
	digest := contract.DigestOf(map[string]any{
		"source_kind":   "preview-runtime",
		"project_slug":  slug,
		"public_number": publicNumber,
		"generation":    generation,
		"source_commit": runtime.Commit,
		"edge_service":  "app",
		"edge_port":     runtime.EdgePort,
		"services":      safe,
	})
	return jsonx.O(
		"ok", true,
		"source_kind", "preview-runtime",
		"project_slug", slug,
		"public_number", publicNumber,
		"generation", generation,
		"source_digest", digest,
		"source_commit", runtime.Commit,
		"edge_service", "app",
		"edge_port", runtime.EdgePort,
		"services", safe,
		"service_count", len(safe),
		"secretValuesIncluded", false,
		"effectsExecuted", false,
	), nil
}

// CreatePreviewRuntimeSnapshot mirrors create_preview_runtime_snapshot().
func (e *Executor) CreatePreviewRuntimeSnapshot(ctx context.Context, payload map[string]any) (any, error) {
	if err := e.acquire(ctx); err != nil {
		return nil, err
	}
	defer e.release()
	allowed := map[string]bool{
		"project_slug": true, "public_number": true, "generation": true,
		"expected_source_commit": true, "app_container": true, "source_checkout": true, "snapshot_id": true,
	}
	for key := range payload {
		if !allowed[key] {
			return nil, contract.BadRequest("invalid_preview_runtime_snapshot_request", "Pedido de snapshot do Preview inválido.", nil)
		}
	}
	for _, key := range []string{"project_slug", "public_number", "generation"} {
		if _, ok := payload[key]; !ok {
			return nil, contract.BadRequest("invalid_preview_runtime_snapshot_request", "Pedido de snapshot do Preview inválido.", nil)
		}
	}
	slug := strings.ToLower(strings.TrimSpace(contract.PyStr(payload["project_slug"])))
	publicNumber, _ := contract.AsInt(payload["public_number"])
	generation, _ := contract.AsInt(payload["generation"])
	expected := strings.ToLower(strings.TrimSpace(contract.PyStr(payload["expected_source_commit"])))
	appContainer := strings.TrimSpace(contract.PyStr(payload["app_container"]))
	sourceCheckout := strings.TrimSpace(contract.PyStr(payload["source_checkout"]))
	requested := strings.TrimSpace(contract.PyStr(payload["snapshot_id"]))
	if expected != "" && !contract.CommitPattern.MatchString(expected) {
		return nil, contract.BadRequest("invalid_source_commit", "Commit do Preview é inválido.", nil)
	}
	if requested != "" && !contract.ComposeSnapshotPat.MatchString(requested) {
		return nil, contract.BadRequest("invalid_snapshot_id", "snapshot_id inválido.", nil)
	}
	runtime, err := e.previewRuntimeRow(ctx, slug, publicNumber, generation, expected, appContainer, sourceCheckout)
	if err != nil {
		return nil, err
	}
	current, err := e.previewRuntimeSourceObject(ctx, runtime, slug, publicNumber, generation)
	if err != nil {
		return nil, err
	}
	currentObject, _ := current.(jsonx.Object)
	snapshotID := requested
	if snapshotID == "" {
		snapshotID = "snap_" + randomHex(12)
	}
	if existing, ok := e.store.GetSnapshot(snapshotID); ok {
		if existing.ProjectSlug != slug {
			return nil, contract.Conflict("compose_snapshot_project_mismatch", "snapshot_id pertence a outro projeto.", nil)
		}
		return SnapshotSafeStatus(existing), nil
	}
	edgePort := runtime.EdgePort
	stub := map[string]any{"source_kind": "preview-runtime", "services": []any{}, "captureStatus": "capturing"}
	row := state.ComposeSnapshot{
		SnapshotID:     snapshotID,
		ProjectSlug:    slug,
		SourceDigest:   objectString(currentObject, "source_digest"),
		SnapshotDigest: strings.Repeat("0", 64),
		SourceCommit:   runtime.Commit,
		EdgeService:    "app",
		EdgePort:       edgePort,
		ManifestJSON:   compactJSON(stub),
		Status:         state.SnapshotCapturing,
		CreatedAt:      e.now().Unix(),
	}
	if err := e.store.PutSnapshot(row); err != nil {
		return nil, contract.InternalFailure()
	}
	targets := []captureTarget{}
	for _, service := range runtime.Services {
		port := 0
		if service.Service == "app" {
			port = edgePort
		} else if ports := composeTCPPorts(service.Row); len(ports) == 1 {
			port = ports[0]
		}
		targets = append(targets, captureTarget{
			Service:        service.Service,
			Container:      service.Container,
			Aliases:        service.Aliases,
			Port:           port,
			RequiresEgress: e.requiresEgress(ctx, service.Row),
		})
	}
	projectRoot := ""
	if runtime.Name == "cloudif-"+slug+"-preview-app" {
		projectRoot = resolvePath(filepath.Join("/srv/cloudif", slug))
	}
	if _, _, err := e.capture(ctx, captureOptions{
		Kind:         "preview-runtime",
		Project:      slug,
		SnapshotID:   snapshotID,
		SourceDigest: objectString(currentObject, "source_digest"),
		SourceCommit: runtime.Commit,
		EdgeService:  "app",
		EdgePort:     edgePort,
		Targets:      targets,
		BindRef: func(source string) (string, error) {
			return e.previewBindRef(source, runtime.Checkout, publicNumber, generation, projectRoot)
		},
		ManifestExtra: map[string]any{
			"project_slug":  slug,
			"source_kind":   "preview-runtime",
			"public_number": publicNumber,
			"generation":    generation,
			"source_digest": objectString(currentObject, "source_digest"),
			"source_commit": runtime.Commit,
			"edge_service":  "app",
			"edge_port":     edgePort,
		},
		PrivateExtra: map[string]any{"public_number": publicNumber, "generation": generation},
	}); err != nil {
		e.markSnapshotFailed(snapshotID, err)
		return nil, err
	}
	updated, _ := e.store.GetSnapshot(snapshotID)
	// The capture wrote manifest.json; read it back so the persisted row and the
	// on-disk document are guaranteed to agree.
	if manifestRaw, err := os.ReadFile(filepath.Join(e.cfg.SnapshotRoot, snapshotID, "manifest.json")); err == nil {
		if manifest, err := decodeJSONUseNumber(manifestRaw); err == nil {
			updated.ManifestJSON = compactJSON(manifest)
			updated.SnapshotDigest = contract.DigestOf(manifest)
			updated.SourceDigest = contract.PyStr(manifest["source_digest"])
			updated.SourceCommit = contract.PyStr(manifest["source_commit"])
			updated.EdgeService = contract.PyStr(manifest["edge_service"])
			edge, _ := contract.AsInt(manifest["edge_port"])
			updated.EdgePort = edge
		}
	}
	updated.Status = state.SnapshotReady
	if err := e.store.PutSnapshot(updated); err != nil {
		return nil, contract.InternalFailure()
	}
	return SnapshotSafeStatus(updated), nil
}

// checkoutFor was replaced by previewRuntime.Checkout; keep the helper out of
// the build so there is a single source of truth for the authorised root.

func (e *Executor) requiresEgress(ctx context.Context, row map[string]any) bool {
	for name := range obj(path(row, "NetworkSettings", "Networks")) {
		if name != PublicationNetwork && !e.networkInternal(ctx, name) {
			return true
		}
	}
	return false
}

func (e *Executor) markSnapshotFailed(snapshotID string, cause error) {
	row, ok := e.store.GetSnapshot(snapshotID)
	if !ok {
		return
	}
	code := "compose_snapshot_capture_failed"
	if typed, ok := contract.AsError(cause); ok {
		code = typed.Code
	}
	manifest := map[string]any{
		"source_kind":      "preview-runtime",
		"services":         []any{},
		"captureStatus":    "failed",
		"captureErrorCode": code,
	}
	row.ManifestJSON = compactJSON(manifest)
	row.Status = state.SnapshotFailed
	_ = e.store.PutSnapshot(row)
	_ = os.RemoveAll(filepath.Join(e.cfg.SnapshotRoot, snapshotID))
}
