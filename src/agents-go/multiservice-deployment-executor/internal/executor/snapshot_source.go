package executor

import (
	"context"
	"encoding/json"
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

// ------------------------------------------------------------------ source ---

type composeRow struct {
	Row     map[string]any
	Service string
	Name    string
}

func (e *Executor) gitHead(ctx context.Context, dir string) string {
	response := e.runner.Run(ctx, dockercmdRequest("git", 30*time.Second, "-C", dir, "rev-parse", "HEAD"))
	if !response.OK() {
		return ""
	}
	return strings.TrimSpace(response.Stdout)
}

// composeSourceRows mirrors _compose_source_rows().
func (e *Executor) composeSourceRows(ctx context.Context, slug string) (string, string, string, []composeRow, error) {
	if !contract.SlugPattern.MatchString(slug) {
		return "", "", "", nil, contract.BadRequest("invalid_project_slug", "project_slug é inválido.", nil)
	}
	project := "cloudif-" + slug
	ids := splitLines(e.docker(ctx, 30*time.Second, "ps", "-a", "--filter", "label=com.docker.compose.project="+project, "--format", "{{.ID}}").Stdout)
	if len(ids) == 0 {
		return "", "", "", nil, contract.NotFound("compose_source_not_found", "Stack Compose vinculado não encontrado.", jsonx.O("project", project))
	}
	args := append([]string{"inspect"}, ids...)
	rows, err := e.jsonRows(e.docker(ctx, 60*time.Second, args...))
	if err != nil {
		return "", "", "", nil, err
	}
	out := []composeRow{}
	workingDirs := map[string]bool{}
	for _, row := range rows {
		labels := labelsOf(row)
		if strings.ToLower(contract.PyStr(labels["com.docker.compose.oneoff"])) == "true" {
			continue
		}
		service := contract.PyStr(labels["com.docker.compose.service"])
		if !contract.ServicePattern.MatchString(service) {
			return "", "", "", nil, contract.Conflict("compose_service_invalid", "Serviço Compose sem identidade válida.", jsonx.O("service", service))
		}
		if !contract.AsBool(path(row, "State", "Running")) {
			return "", "", "", nil, contract.Conflict("compose_source_not_running", "Todos os serviços Compose devem estar ativos para gerar candidato.", jsonx.O("service", service))
		}
		host := obj(row["HostConfig"])
		networkMode := contract.PyStr(host["NetworkMode"])
		if contract.AsBool(host["Privileged"]) || networkMode == "host" || strings.HasPrefix(networkMode, "container:") || len(arr(host["Devices"])) > 0 || len(arr(host["DeviceRequests"])) > 0 {
			return "", "", "", nil, contract.Conflict("compose_source_security_blocked", "Stack Compose usa privilégio, device ou network mode não publicável.", jsonx.O("service", service))
		}
		added := []string{}
		for _, raw := range arr(host["CapAdd"]) {
			capability := strings.ToUpper(contract.PyStr(raw))
			if dangerousCapabilities[capability] {
				added = append(added, capability)
			}
		}
		if len(added) > 0 {
			sort.Strings(added)
			return "", "", "", nil, contract.Conflict("compose_source_capability_blocked", "Stack Compose usa capability não publicável.", jsonx.O("service", service, "capabilities", added))
		}
		work := contract.PyStr(labels["com.docker.compose.project.working_dir"])
		if work == "" || !filepath.IsAbs(work) {
			return "", "", "", nil, contract.Conflict("compose_source_workdir_missing", "Stack Compose não informa o checkout vinculado.", jsonx.O("service", service))
		}
		absolute, err := filepath.Abs(work)
		if err != nil {
			return "", "", "", nil, contract.Conflict("compose_source_workdir_missing", "Stack Compose não informa o checkout vinculado.", jsonx.O("service", service))
		}
		workingDirs[absolute] = true
		out = append(out, composeRow{Row: row, Service: service, Name: strings.TrimPrefix(contract.PyStr(row["Name"]), "/")})
	}
	if len(out) == 0 || len(out) > contract.MaxServices || len(workingDirs) != 1 {
		return "", "", "", nil, contract.Conflict("compose_source_invalid", "Stack Compose possui composição ou checkout inconsistente.", nil)
	}
	workingDir := ""
	for dir := range workingDirs {
		workingDir = dir
	}
	commit := e.gitHead(ctx, workingDir)
	if !contract.CommitPattern.MatchString(commit) {
		return "", "", "", nil, contract.Conflict("compose_source_git_unavailable", "O checkout Forgejo do stack não possui HEAD válido.", nil)
	}
	return project, workingDir, commit, out, nil
}

// ComposeSourceState mirrors compose_source_state() (GET /v1/compose-sources/{slug}).
func (e *Executor) ComposeSourceState(ctx context.Context, slug string) (any, error) {
	project, workingDir, commit, rows, err := e.composeSourceRows(ctx, slug)
	if err != nil {
		return nil, err
	}
	safe := []jsonx.Object{}
	publicationEdges := [][2]any{}
	fallbackEdges := [][2]any{}
	for _, item := range rows {
		row := item.Row
		service := item.Service
		labels := labelsOf(row)
		mounts := []jsonx.Object{}
		destinations := []string{}
		for _, rawMount := range arr(row["Mounts"]) {
			mount := obj(rawMount)
			kind := contract.PyStr(mount["Type"])
			destination := contract.PyStr(mount["Destination"])
			rw := contract.AsBool(mount["RW"])
			if (kind != "volume" && kind != "bind") || !strings.HasPrefix(destination, "/") {
				return nil, contract.Conflict("compose_mount_unsupported", "Mount Compose não publicável.", jsonx.O("service", service, "type", kind, "destination", destination))
			}
			source, err := filepath.Abs(contract.PyStr(mount["Source"]))
			if err != nil {
				return nil, contract.InternalFailure()
			}
			var sourceRef string
			if kind == "bind" {
				relative, err := filepath.Rel(workingDir, source)
				if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
					return nil, contract.Conflict("compose_bind_outside_checkout", "Bind Compose precisa estar dentro do checkout Forgejo.", jsonx.O("service", service, "destination", destination))
				}
				sourceRef = relative
			} else {
				sourceRef = contract.PyStr(mount["Name"])
			}
			mounts = append(mounts, jsonx.O("type", kind, "sourceRef", sourceRef, "destination", destination, "rw", rw))
			destinations = append(destinations, destination)
		}
		sort.SliceStable(mounts, func(i, j int) bool {
			left, _ := mounts[i].Get("destination")
			right, _ := mounts[j].Get("destination")
			if contract.PyStr(left) != contract.PyStr(right) {
				return contract.PyStr(left) < contract.PyStr(right)
			}
			leftType, _ := mounts[i].Get("type")
			rightType, _ := mounts[j].Get("type")
			return contract.PyStr(leftType) < contract.PyStr(rightType)
		})
		sort.Strings(destinations)
		networks := obj(path(row, "NetworkSettings", "Networks"))
		isPublication := false
		if _, ok := networks[PublicationNetwork]; ok {
			isPublication = true
		}
		requiresEgress := false
		networkContract := []jsonx.Object{}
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
		explicit := contract.PyStr(labels["org.cloudiff.public-port"])
		if isPublication {
			port, err := e.composePublicPort(row)
			if err != nil {
				return nil, err
			}
			publicationEdges = append(publicationEdges, [2]any{service, port})
		} else if value, err := strconv.Atoi(explicit); err == nil && value >= 1 && value <= 65535 {
			fallbackEdges = append(fallbackEdges, [2]any{service, value})
		} else if containsInt(ports, 80) {
			fallbackEdges = append(fallbackEdges, [2]any{service, 80})
		}
		port := 0
		if len(ports) == 1 {
			port = ports[0]
		}
		environment := []string{}
		for _, raw := range arr(path(row, "Config", "Env")) {
			environment = append(environment, contract.PyStr(raw))
		}
		sort.Strings(environment)
		environmentNames := envNames(environment)
		environmentDigest := contract.DigestOf(environment)
		host := obj(row["HostConfig"])
		material := map[string]any{
			"service":            service,
			"image_id":           contract.PyStr(row["Image"]),
			"config_hash":        contract.PyStr(labels["com.docker.compose.config-hash"]),
			"environment_digest": environmentDigest,
			"environment_names":  environmentNames,
			"entrypoint":         arr(path(row, "Config", "Entrypoint")),
			"cmd":                arr(path(row, "Config", "Cmd")),
			"user":               contract.PyStr(path(row, "Config", "User")),
			"working_dir":        contract.PyStr(path(row, "Config", "WorkingDir")),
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
		digest := contract.DigestOf(material)
		safe = append(safe, jsonx.O(
			"service", service,
			"image_id", contract.PyStr(row["Image"]),
			"config_hash", contract.PyStr(labels["com.docker.compose.config-hash"]),
			"environment_digest", environmentDigest,
			"environment_names", environmentNames,
			"entrypoint", arr(path(row, "Config", "Entrypoint")),
			"cmd", arr(path(row, "Config", "Cmd")),
			"user", contract.PyStr(path(row, "Config", "User")),
			"working_dir", contract.PyStr(path(row, "Config", "WorkingDir")),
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
			"service_digest", digest,
		))
	}
	var edgeService string
	var edgePort int
	if len(publicationEdges) > 0 {
		if len(publicationEdges) != 1 {
			services := []any{}
			for _, edge := range publicationEdges {
				services = append(services, edge[0])
			}
			return nil, contract.Conflict("compose_public_edge_invalid", "Stack Compose deve possuir exatamente um serviço público.", jsonx.O("edges", services))
		}
		edgeService = contract.PyStr(publicationEdges[0][0])
		edgePort, _ = contract.AsInt(publicationEdges[0][1])
	} else {
		if len(fallbackEdges) != 1 {
			services := []any{}
			for _, edge := range fallbackEdges {
				services = append(services, edge[0])
			}
			return nil, contract.Conflict("compose_public_edge_invalid", "Stack Compose sem rede CloudIFF deve expor exatamente um serviço HTTP em 80/tcp ou declarar org.cloudiff.public-port.", jsonx.O("edges", services))
		}
		edgeService = contract.PyStr(fallbackEdges[0][0])
		edgePort, _ = contract.AsInt(fallbackEdges[0][1])
	}
	for _, item := range safe {
		if value, _ := item.Get("service"); contract.PyStr(value) == edgeService {
			item.Set("port", edgePort)
		}
	}
	sort.SliceStable(safe, func(i, j int) bool {
		left, _ := safe[i].Get("service")
		right, _ := safe[j].Get("service")
		return contract.PyStr(left) < contract.PyStr(right)
	})
	digest := contract.DigestOf(map[string]any{
		"project":       project,
		"source_commit": commit,
		"edge_service":  edgeService,
		"edge_port":     edgePort,
		"services":      safe,
	})
	return jsonx.O(
		"ok", true,
		"source_kind", "linked-compose",
		"project_slug", slug,
		"compose_project", project,
		"source_digest", digest,
		"source_commit", commit,
		"edge_service", edgeService,
		"edge_port", edgePort,
		"services", safe,
		"service_count", len(safe),
		"secretValuesIncluded", false,
		"effectsExecuted", false,
	), nil
}

func (e *Executor) networkInternal(ctx context.Context, name string) bool {
	rows, err := e.jsonRows(e.docker(ctx, 30*time.Second, "network", "inspect", name))
	if err != nil || len(rows) == 0 {
		return false
	}
	return contract.AsBool(rows[0]["Internal"])
}

func containsInt(values []int, target int) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

func envNames(environment []string) []string {
	names := map[string]bool{}
	for _, item := range environment {
		if index := strings.Index(item, "="); index >= 0 {
			names[item[:index]] = true
		}
	}
	return sortedKeys(names)
}

func sortedKeys(values map[string]bool) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func sortedStrings(values []any) []string {
	out := make([]string, 0, len(values))
	for _, value := range values {
		out = append(out, contract.PyStr(value))
	}
	sort.Strings(out)
	return out
}

// ---------------------------------------------------------------- snapshot ---

// SnapshotSafeStatus mirrors _snapshot_safe_status().
func SnapshotSafeStatus(row state.ComposeSnapshot) jsonx.Object {
	var manifest map[string]any
	if row.ManifestJSON != "" {
		_ = json.Unmarshal([]byte(row.ManifestJSON), &manifest)
	}
	if manifest == nil {
		manifest = map[string]any{}
	}
	status := row.Status
	sourceKind := contract.PyStr(manifest["source_kind"])
	if sourceKind == "" {
		sourceKind = "linked-compose"
	}
	services := manifest["services"]
	if services == nil {
		services = []any{}
	}
	return jsonx.O(
		"ok", status == state.SnapshotCapturing || status == state.SnapshotReady,
		"source_kind", sourceKind,
		"snapshot_id", row.SnapshotID,
		"project_slug", row.ProjectSlug,
		"source_digest", row.SourceDigest,
		"snapshot_digest", row.SnapshotDigest,
		"source_commit", row.SourceCommit,
		"edge_service", row.EdgeService,
		"edge_port", row.EdgePort,
		"services", services,
		"status", status,
		"errorCode", contract.PyStr(manifest["captureErrorCode"]),
		"created_at", row.CreatedAt,
		"cloneIncludesPrivateEnvironment", status == state.SnapshotReady,
		"cloneIncludesWritableVolumeData", status == state.SnapshotReady,
		"homologationCloneMode", "full-runtime-clone",
		"productionPromotionMode", "same-homologated-deployment",
		"secretValuesIncluded", false,
		"secretValuesPersistedRootOnly", status == state.SnapshotReady,
		"effectsExecuted", false,
	)
}

// ComposeSnapshotStatus mirrors compose_snapshot_status().
func (e *Executor) ComposeSnapshotStatus(snapshotID string) (any, error) {
	if !contract.ComposeSnapshotPat.MatchString(snapshotID) {
		return nil, contract.BadRequest("invalid_snapshot_id", "snapshot_id inválido.", nil)
	}
	row, ok := e.store.GetSnapshot(snapshotID)
	if !ok {
		return nil, contract.NotFound("compose_snapshot_not_found", "Snapshot Compose não encontrado.", nil)
	}
	return SnapshotSafeStatus(row), nil
}

// RemoveComposeSnapshot mirrors remove_compose_snapshot().
func (e *Executor) RemoveComposeSnapshot(ctx context.Context, snapshotID string) (any, error) {
	if !contract.ComposeSnapshotPat.MatchString(snapshotID) {
		return nil, contract.BadRequest("invalid_snapshot_id", "snapshot_id inválido.", nil)
	}
	row, ok := e.store.GetSnapshot(snapshotID)
	if !ok {
		return jsonx.O(
			"ok", true,
			"snapshot_id", snapshotID,
			"status", "removed",
			"removed", true,
			"idempotent", true,
			"secretValuesIncluded", false,
		), nil
	}
	active := e.store.RunningBySnapshot(snapshotID)
	if len(active) > 0 {
		ids := []string{}
		for _, deployment := range active {
			ids = append(ids, deployment.DeploymentID)
		}
		return nil, contract.Conflict("compose_snapshot_in_use", "Snapshot ainda pertence a deployment ativo.", jsonx.O("deployments", ids))
	}
	containers := splitLines(e.docker(ctx, 30*time.Second, "ps", "-aq", "--filter", "label=org.cloudiff.snapshot="+snapshotID).Stdout)
	if len(containers) > 0 {
		return nil, contract.Conflict("compose_snapshot_containers_exist", "Snapshot ainda possui containers associados.", jsonx.O("containerCount", len(containers)))
	}
	root := filepath.Join(e.cfg.SnapshotRoot, snapshotID)
	removedBytes := int64(0)
	if _, err := os.Stat(root); err == nil {
		if size, err := pathSize(root); err == nil {
			removedBytes = size
		}
		if err := os.RemoveAll(root); err != nil {
			return nil, contract.InternalFailure()
		}
	}
	for _, temporary := range globTemporary(e.cfg.SnapshotRoot, snapshotID) {
		_ = os.RemoveAll(temporary)
	}
	imagesRemoved := 0
	images := splitLines(e.docker(ctx, 60*time.Second, "images", "--filter", "label=org.cloudiff.snapshot="+snapshotID, "--format", "{{.ID}}").Stdout)
	seenImages := map[string]bool{}
	sort.Strings(images)
	for _, image := range images {
		if seenImages[image] {
			continue
		}
		seenImages[image] = true
		if e.docker(ctx, 300*time.Second, "image", "rm", image).OK() {
			imagesRemoved++
		}
	}
	safe := SnapshotSafeStatus(row)
	if err := e.store.DeleteSnapshot(snapshotID); err != nil {
		return nil, contract.InternalFailure()
	}
	safe = safe.Set("ok", true)
	safe = safe.Set("status", "removed")
	safe = safe.Set("removed", true)
	safe = safe.Set("idempotent", false)
	safe = safe.Set("artifactBytesRemoved", removedBytes)
	safe = safe.Set("imagesRemoved", imagesRemoved)
	safe = safe.Set("secretValuesIncluded", false)
	return safe, nil
}

func globTemporary(root, snapshotID string) []string {
	matches, err := filepath.Glob(filepath.Join(root, "."+snapshotID+".tmp-*"))
	if err != nil {
		return nil
	}
	return matches
}
