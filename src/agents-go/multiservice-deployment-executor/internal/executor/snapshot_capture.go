package executor

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"cloudiff.local/agents/multiservice-deployment-executor/internal/contract"
	"cloudiff.local/agents/multiservice-deployment-executor/internal/jsonx"
	"cloudiff.local/agents/multiservice-deployment-executor/internal/state"
)

type captureTarget struct {
	Service         string
	Container       string
	Aliases         []string
	Port            int
	RequiresEgress  bool
	SourceContainer string
}

type captureOptions struct {
	Kind           string
	Project        string
	ComposeProject string
	SnapshotID     string
	SourceDigest   string
	SourceCommit   string
	EdgeService    string
	EdgePort       int
	WorkDir        string
	Targets        []captureTarget
	BindRef        func(string) (string, error)
	// ManifestExtra carries kind-specific identity fields (public_number and
	// generation for preview-runtime) into the manifest document.
	ManifestExtra map[string]any
	// PrivateExtra is merged into the private spec document.
	PrivateExtra map[string]any
}

// CreateComposeSnapshot mirrors create_compose_snapshot().
func (e *Executor) CreateComposeSnapshot(ctx context.Context, slug, expectedSourceDigest, deploymentID, expectedSourceCommit string) (jsonx.Object, error) {
	if !contract.SHA256Pattern.MatchString(expectedSourceDigest) {
		return nil, contract.BadRequest("invalid_source_digest", "source_digest inválido.", nil)
	}
	if !contract.DeploymentPattern.MatchString(deploymentID) {
		return nil, contract.BadRequest("invalid_deployment_id", "deployment_id inválido.", nil)
	}
	current, err := e.ComposeSourceState(ctx, slug)
	if err != nil {
		return nil, err
	}
	currentObject, _ := current.(jsonx.Object)
	currentDigest := objectString(currentObject, "source_digest")
	if !matchesDigest(currentDigest, expectedSourceDigest) {
		return nil, contract.Conflict("compose_source_changed", "O stack mudou depois do plano; gere o candidato novamente.", nil)
	}
	currentCommit := objectString(currentObject, "source_commit")
	if expectedSourceCommit != "" && !matchesDigest(currentCommit, expectedSourceCommit) {
		return nil, contract.Conflict("compose_source_commit_changed", "O HEAD Forgejo mudou depois do plano.", nil)
	}
	snapshotID := "snap_" + joinedDigest(slug, deploymentID, expectedSourceDigest)[:24]
	if row, ok := e.store.GetSnapshot(snapshotID); ok {
		return SnapshotSafeStatus(row), nil
	}
	project, workingDir, commit, rows, err := e.composeSourceRows(ctx, slug)
	if err != nil {
		return nil, err
	}
	edgeService := objectString(currentObject, "edge_service")
	edgePort := objectInt(currentObject, "edge_port")
	targets := []captureTarget{}
	for _, row := range rows {
		port := 0
		if row.Service == edgeService {
			port = edgePort
		} else if ports := composeTCPPorts(row.Row); len(ports) == 1 {
			port = ports[0]
		}
		requiresEgress := false
		servicesValue, _ := currentObject.Get("services")
		for _, rawService := range arr(servicesValue) {
			if contract.PyStr(obj(rawService)["service"]) == row.Service {
				requiresEgress = contract.AsBool(obj(rawService)["requires_egress"])
			}
		}
		targets = append(targets, captureTarget{Service: row.Service, Container: row.Name, Port: port, RequiresEgress: requiresEgress})
	}
	sort.SliceStable(targets, func(i, j int) bool { return targets[i].Service < targets[j].Service })
	_, captured, err := e.capture(ctx, captureOptions{
		Kind:           "linked-compose",
		Project:        slug,
		ComposeProject: project,
		SnapshotID:     snapshotID,
		SourceDigest:   objectString(currentObject, "source_digest"),
		SourceCommit:   commit,
		EdgeService:    edgeService,
		EdgePort:       edgePort,
		WorkDir:        workingDir,
		Targets:        targets,
		BindRef: func(source string) (string, error) {
			absolute, err := filepath.Abs(source)
			if err != nil {
				return "", err
			}
			relative, err := filepath.Rel(workingDir, absolute)
			if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
				return "", contract.Conflict("compose_bind_outside_checkout", "Bind Compose precisa estar dentro do checkout Forgejo.", nil)
			}
			return relative, nil
		},
		ManifestExtra: map[string]any{
			"project_slug":  slug,
			"source_kind":   "linked-compose",
			"source_digest": objectString(currentObject, "source_digest"),
			"source_commit": commit,
			"edge_service":  edgeService,
			"edge_port":     edgePort,
		},
	})
	if err != nil {
		return nil, err
	}
	row := state.ComposeSnapshot{
		SnapshotID:     snapshotID,
		ProjectSlug:    slug,
		SourceDigest:   objectString(currentObject, "source_digest"),
		SnapshotDigest: captured.Digest,
		SourceCommit:   commit,
		EdgeService:    edgeService,
		EdgePort:       edgePort,
		ManifestJSON:   compactJSON(cleanManifest(captured.Manifest)),
		Status:         state.SnapshotReady,
		CreatedAt:      e.now().Unix(),
	}
	if err := e.store.PutSnapshot(row); err != nil {
		return nil, contract.InternalFailure()
	}
	return SnapshotSafeStatus(row), nil
}

func objectString(object jsonx.Object, key string) string {
	value, _ := object.Get(key)
	return contract.PyStr(value)
}

func objectInt(object jsonx.Object, key string) int {
	value, _ := object.Get(key)
	parsed, _ := contract.AsInt(value)
	return parsed
}

func compactJSON(value any) string {
	raw, err := jsonx.Marshal(value)
	if err != nil {
		return "{}"
	}
	return string(raw)
}

// cleanManifest normalises the manifest so it can be re-decoded and hashed
// identically; jsonx.Object values become plain maps/slices.
func cleanManifest(value any) any {
	raw, err := jsonx.Marshal(value)
	if err != nil {
		return value
	}
	var generic any
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.UseNumber()
	if err := decoder.Decode(&generic); err != nil {
		return value
	}
	return generic
}

type captureResult struct {
	Manifest      map[string]any
	Digest        string
	PrivateSHA    string
	ArtifactBytes int64
}

// capture pauses the stack, freezes every mount and rootfs, writes the private
// spec plus manifest and swaps the temporary directory into place.
func (e *Executor) capture(ctx context.Context, options captureOptions) ([]jsonx.Object, captureResult, error) {
	root := filepath.Join(e.cfg.SnapshotRoot, options.SnapshotID)
	temporary := filepath.Join(e.cfg.SnapshotRoot, "."+options.SnapshotID+".tmp-"+randomHex(4))
	if err := os.MkdirAll(e.cfg.SnapshotRoot, 0o700); err != nil {
		return nil, captureResult{}, contract.InternalFailure()
	}
	_ = os.Chmod(e.cfg.SnapshotRoot, 0o700)
	if err := os.MkdirAll(temporary, 0o700); err != nil {
		return nil, captureResult{}, contract.InternalFailure()
	}
	paused := []string{}
	defer func() {
		for index := len(paused) - 1; index >= 0; index-- {
			e.docker(ctx, 30*time.Second, "unpause", paused[index])
		}
	}()

	// Freeze the whole stack before exporting any service, then flush writes.
	// The reference pauses every container first; exporting one-by-one while
	// neighbours still run would produce an inconsistent stack image.
	for _, target := range options.Targets {
		if err := e.dockerCheckedNoError(ctx, 30*time.Second, "pause", target.Container); err != nil {
			return nil, captureResult{}, err
		}
		paused = append(paused, target.Container)
	}
	_ = e.runner.Run(ctx, dockercmdRequest("sync", 300*time.Second))

	privateServices := []jsonx.Object{}
	safeServices := []jsonx.Object{}
	total := int64(0)
	for _, target := range options.Targets {
		rows, err := e.inspect(ctx, target.Container)
		if err != nil {
			return nil, captureResult{}, err
		}
		if len(rows) == 0 {
			return nil, captureResult{}, contract.Conflict("compose_source_not_running", "Container do snapshot não foi localizado.", jsonx.O("service", target.Service))
		}
		row := rows[0]

		config := obj(row["Config"])
		host := obj(row["HostConfig"])
		environment := []string{}
		for _, raw := range arr(config["Env"]) {
			environment = append(environment, contract.PyStr(raw))
		}
		privateMounts := []jsonx.Object{}
		safeMounts := []jsonx.Object{}
		destinations := []string{}
		for index, rawMount := range arr(row["Mounts"]) {
			mount := obj(rawMount)
			kind := contract.PyStr(mount["Type"])
			destination := contract.PyStr(mount["Destination"])
			rw := contract.AsBool(mount["RW"])
			source := contract.PyStr(mount["Source"])
			archive := filepath.Join(temporary, "artifacts", target.Service, fmt.Sprintf("mount-%d.tar", index))
			var sourceRef string
			switch kind {
			case "volume":
				sourceRef = contract.PyStr(mount["Name"])
				if err := e.archiveVolume(ctx, target.Container, destination, archive); err != nil {
					return nil, captureResult{}, err
				}
			case "bind":
				if options.BindRef == nil {
					return nil, captureResult{}, contract.Conflict("compose_bind_outside_checkout", "Bind Compose precisa estar dentro do checkout Forgejo.", jsonx.O("service", target.Service, "destination", destination))
				}
				reference, err := options.BindRef(source)
				if err != nil {
					return nil, captureResult{}, err
				}
				sourceRef = reference
				if _, err := pathSize(source); err != nil {
					return nil, captureResult{}, contract.Conflict("compose_snapshot_size_failed", "Não foi possível medir a origem do snapshot.", jsonx.O("path", source))
				}
				if err := archivePath(source, archive); err != nil {
					return nil, captureResult{}, err
				}
			default:
				return nil, captureResult{}, contract.Conflict("compose_mount_unsupported", "Mount Compose não publicável.", jsonx.O("service", target.Service, "type", kind, "destination", destination))
			}
			size, err := fileSize(archive)
			if err != nil {
				return nil, captureResult{}, contract.InternalFailure()
			}
			total += size
			if total > e.cfg.SnapshotMaxBytes {
				return nil, captureResult{}, contract.Conflict("compose_snapshot_too_large", "Snapshot Compose excede o limite configurado.", jsonx.O("bytes", total, "limit", e.cfg.SnapshotMaxBytes))
			}
			digest, err := shaFile(archive)
			if err != nil {
				return nil, captureResult{}, contract.InternalFailure()
			}
			relative, _ := filepath.Rel(temporary, archive)
			privateMounts = append(privateMounts, jsonx.O(
				"type", kind,
				"source_ref", sourceRef,
				"destination", destination,
				"rw", rw,
				"archive", filepath.ToSlash(relative),
				"source_name", filepath.Base(source),
			))
			safeMounts = append(safeMounts, jsonx.O(
				"type", kind,
				"sourceRef", sourceRef,
				"destination", destination,
				"rw", rw,
				"file", filepath.Base(archive),
				"sha256", digest,
				"bytes", size,
			))
			destinations = append(destinations, destination)
		}
		sort.Strings(destinations)

		rootfsArchive := filepath.Join(temporary, "artifacts", target.Service, "rootfs.tar")
		if err := e.exportRootFS(ctx, target.Container, rootfsArchive); err != nil {
			return nil, captureResult{}, err
		}
		size, err := fileSize(rootfsArchive)
		if err != nil {
			return nil, captureResult{}, contract.InternalFailure()
		}
		total += size
		if total > e.cfg.SnapshotMaxBytes {
			return nil, captureResult{}, contract.Conflict("compose_snapshot_too_large", "Snapshot Compose excede o limite configurado.", jsonx.O("bytes", total, "limit", e.cfg.SnapshotMaxBytes))
		}

		privateService := jsonx.O(
			"service", target.Service,
			"image_id", contract.PyStr(row["Image"]),
			"environment", environment,
			"entrypoint", arr(config["Entrypoint"]),
			"cmd", arr(config["Cmd"]),
			"user", contract.PyStr(config["User"]),
			"working_dir", contract.PyStr(config["WorkingDir"]),
			"healthcheck", obj(config["Healthcheck"]),
			"cap_add", sortedStrings(arr(host["CapAdd"])),
			"cap_drop", sortedStrings(arr(host["CapDrop"])),
			"security_opt", sortedStrings(arr(host["SecurityOpt"])),
			"read_only", contract.AsBool(host["ReadonlyRootfs"]),
			"pids_limit", host["PidsLimit"],
			"memory", objectIntFromAny(host["Memory"]),
			"nano_cpus", objectIntFromAny(host["NanoCpus"]),
			"shm_size", objectIntFromAny(host["ShmSize"]),
			"tmpfs", obj(host["Tmpfs"]),
			"mounts", privateMounts,
			"overlays", []any{},
			"rootfs", jsonx.O("archive", filepath.ToSlash(filepath.Join("artifacts", target.Service, "rootfs.tar")), "sha256", "", "bytes", size),
			"ports", composeTCPPorts(row),
			"requires_egress", target.RequiresEgress,
		)
		if options.Kind == "preview-runtime" {
			privateService = privateService.Set("source_container", target.Container)
			privateService = privateService.Set("network_aliases", target.Aliases)
		}
		privateServices = append(privateServices, privateService)

		environmentNames := envNames(environment)
		safeService := jsonx.O(
			"service", target.Service,
			"image_id", contract.PyStr(row["Image"]),
			"environment_digest", contract.DigestOf(environment),
			"environment_names", environmentNames,
			"mounts", safeMounts,
			"rootfs_overlays", []any{},
			"rootfs", jsonx.O("sha256", "", "bytes", size),
			"ports", composeTCPPorts(row),
			"port", target.Port,
			"requires_egress", target.RequiresEgress,
		)
		if options.Kind == "preview-runtime" {
			safeService = safeService.Set("source_container", target.Container)
			safeService = safeService.Set("network_aliases", target.Aliases)
		}
		safeServices = append(safeServices, safeService)
	}

	// Release the stack as soon as the artifacts are on disk; compression is
	// CPU work that must not keep production containers paused.
	for index := len(paused) - 1; index >= 0; index-- {
		e.docker(ctx, 30*time.Second, "unpause", paused[index])
	}
	paused = paused[:0]

	// Compress every exported rootfs (compose snapshots) and record the final
	// digest. Preview runtime snapshots keep the plain tar, exactly like the
	// reference.
	for index, private := range privateServices {
		archive, _ := private.Get("rootfs")
		rootfs := archive.(jsonx.Object)
		archivePath, _ := rootfs.Get("archive")
		full := filepath.Join(temporary, filepath.FromSlash(contract.PyStr(archivePath)))
		final := full
		if options.Kind == "linked-compose" {
			compressed, err := compressFile(full)
			if err != nil {
				return nil, captureResult{}, contract.BadGateway("compose_rootfs_compress_failed", "Não foi possível comprimir o root filesystem congelado.", nil)
			}
			final = compressed
		}
		digest, err := shaFile(final)
		if err != nil {
			return nil, captureResult{}, contract.InternalFailure()
		}
		size, err := fileSize(final)
		if err != nil {
			return nil, captureResult{}, contract.InternalFailure()
		}
		relative, _ := filepath.Rel(temporary, final)
		private.Set("rootfs", jsonx.O("archive", filepath.ToSlash(relative), "sha256", digest, "bytes", size))
		safe := safeServices[index]
		safe.Set("rootfs", jsonx.O("sha256", digest, "bytes", size))
	}

	sort.SliceStable(safeServices, func(i, j int) bool {
		left, _ := safeServices[i].Get("service")
		right, _ := safeServices[j].Get("service")
		return contract.PyStr(left) < contract.PyStr(right)
	})
	sort.SliceStable(privateServices, func(i, j int) bool {
		left, _ := privateServices[i].Get("service")
		right, _ := privateServices[j].Get("service")
		return contract.PyStr(left) < contract.PyStr(right)
	})

	privateFields := []any{
		"project_slug", options.Project,
		"source_kind", options.Kind,
		"source_commit", options.SourceCommit,
		"services", privateServices,
	}
	if options.Kind == "linked-compose" {
		privateFields = []any{
			"project_slug", options.Project,
			"compose_project", options.ComposeProject,
			"source_commit", options.SourceCommit,
			"services", privateServices,
		}
	}
	privateDocument := jsonx.O(privateFields...)
	for key, value := range options.PrivateExtra {
		privateDocument = privateDocument.Set(key, value)
	}
	privatePath := filepath.Join(temporary, "private-spec.json")
	privateRaw := compactJSON(cleanManifest(privateDocument))
	if err := writePrivateFile(privatePath, privateRaw); err != nil {
		return nil, captureResult{}, contract.InternalFailure()
	}
	privateDigest, err := shaFile(privatePath)
	if err != nil {
		return nil, captureResult{}, contract.InternalFailure()
	}
	artifactBytes := int64(0)
	for _, safe := range safeServices {
		if mounts, ok := safe.Get("mounts"); ok {
			if items, ok := mounts.([]jsonx.Object); ok {
				for _, raw := range items {
					if value, ok := raw.Get("bytes"); ok {
						artifactBytes += int64(objectIntFromAny(value))
					}
				}
			}
		}
		if rootfs, ok := safe.Get("rootfs"); ok {
			if rootfsObject, ok := rootfs.(jsonx.Object); ok {
				if value, ok := rootfsObject.Get("bytes"); ok {
					artifactBytes += int64(objectIntFromAny(value))
				}
			}
		}
	}
	manifest := map[string]any{
		"services":            safeServices,
		"private_spec_sha256": privateDigest,
		"artifact_bytes":      artifactBytes,
	}
	for key, value := range options.ManifestExtra {
		manifest[key] = value
	}
	manifestDigest := contract.DigestOf(manifest)
	manifestRaw, err := json.MarshalIndent(cleanManifest(manifest), "", "  ")
	if err != nil {
		return nil, captureResult{}, contract.InternalFailure()
	}
	manifestRaw = append(manifestRaw, '\n')
	manifestPath := filepath.Join(temporary, "manifest.json")
	if err := writePrivateFile(manifestPath, string(manifestRaw)); err != nil {
		return nil, captureResult{}, contract.InternalFailure()
	}
	if _, err := os.Stat(root); err == nil {
		_ = os.RemoveAll(temporary)
	} else if err := os.Rename(temporary, root); err != nil {
		return nil, captureResult{}, contract.InternalFailure()
	}
	_ = os.Chmod(root, 0o700)
	return safeServices, captureResult{
		Manifest:      manifest,
		Digest:        manifestDigest,
		PrivateSHA:    privateDigest,
		ArtifactBytes: artifactBytes,
	}, nil
}

func objectIntFromAny(value any) int {
	parsed, _ := contract.AsInt(value)
	return parsed
}

func (e *Executor) dockerCheckedNoError(ctx context.Context, timeout time.Duration, args ...string) error {
	if _, err := e.dockerChecked(ctx, timeout, args...); err != nil {
		return err
	}
	return nil
}

func fileSize(path string) (int64, error) {
	info, err := os.Stat(path)
	if err != nil {
		return 0, err
	}
	return info.Size(), nil
}

func writePrivateFile(path, content string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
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

func (e *Executor) exportRootFS(ctx context.Context, container, target string) error {
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return contract.InternalFailure()
	}
	_ = os.Remove(target)
	response := e.docker(ctx, 1200*time.Second, "export", "--output", target, container)
	if !response.OK() {
		return contract.BadGateway("compose_rootfs_export_failed", "Não foi possível congelar o root filesystem do serviço Compose.", jsonx.O("container", container, "error", response.TailStderr(400)))
	}
	return os.Chmod(target, 0o600)
}

func (e *Executor) archiveVolume(ctx context.Context, container, destination, target string) error {
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return contract.InternalFailure()
	}
	attempts := maxInt(e.cfg.ArchiveAttempts, 1)
	last := ""
	for attempt := 1; attempt <= attempts; attempt++ {
		_ = os.Remove(target)
		file, err := os.Create(target)
		if err != nil {
			return contract.InternalFailure()
		}
		response := e.runner.Stream(ctx, dockercmdRequest("docker", 1200*time.Second, "cp", container+":"+strings.TrimRight(destination, "/")+"/.", "-"), file)
		closeErr := file.Close()
		info, statErr := os.Stat(target)
		if response.OK() && closeErr == nil && statErr == nil && info.Size() > 0 {
			_ = os.Chmod(target, 0o600)
			return nil
		}
		last = response.TailStderr(400)
		if last == "" {
			last = "empty_archive"
		}
		_ = os.Remove(target)
		if attempt < attempts && e.cfg.ArchiveRetryDelay > 0 {
			e.sleep(e.cfg.ArchiveRetryDelay * time.Duration(attempt))
		}
	}
	if ctx.Err() != nil {
		return contract.GatewayTimeout("compose_snapshot_archive_timeout", "Tempo excedido ao congelar volume Compose.", jsonx.O("container", container, "destination", destination, "attempts", attempts))
	}
	return contract.BadGateway("compose_snapshot_archive_failed", "Não foi possível congelar um volume Compose pelo daemon Docker após retentativas seguras.", jsonx.O(
		"container", container, "destination", destination, "attempts", attempts, "error", last,
	))
}

// archivePath tars a bind mount using --numeric-owner semantics (mode and
// ownership are preserved where the platform exposes them).
func archivePath(source, target string) error {
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return contract.InternalFailure()
	}
	last := ""
	attempts := 3
	for attempt := 1; attempt <= attempts; attempt++ {
		_ = os.Remove(target)
		if err := writeTar(source, target); err != nil {
			last = err.Error()
			_ = os.Remove(target)
			continue
		}
		if size, err := fileSize(target); err == nil && size > 0 {
			return os.Chmod(target, 0o600)
		}
		last = "empty_archive"
	}
	return contract.BadGateway("compose_snapshot_archive_failed", "Não foi possível congelar um bind Compose após retentativas seguras.", jsonx.O("source", source, "attempts", attempts, "error", last))
}

func writeTar(source, target string) error {
	file, err := os.Create(target)
	if err != nil {
		return err
	}
	defer file.Close()
	writer := tar.NewWriter(file)
	defer writer.Close()
	info, err := os.Lstat(source)
	if err != nil {
		return err
	}
	base := source
	if info.IsDir() {
		prefix := filepath.Base(source)
		return filepath.Walk(source, func(current string, info os.FileInfo, err error) error {
			if err != nil {
				return err
			}
			relative, err := filepath.Rel(base, current)
			if err != nil {
				return err
			}
			if relative == "." {
				relative = ""
			}
			header, err := tar.FileInfoHeader(info, "")
			if err != nil {
				return err
			}
			// `tar -C parent -cpf archive dirname` stores dirname/…; mirror it so
			// restore yields <target>/<dirname>, which is what deploy mounts.
			header.Name = filepath.ToSlash(filepath.Join(prefix, relative))
			uid, gid, uname, gname := fileOwnership(info)
			header.Uid, header.Gid = uid, gid
			if uname != "" {
				header.Uname = uname
			}
			if gname != "" {
				header.Gname = gname
			}
			if err := writer.WriteHeader(header); err != nil {
				return err
			}
			if info.Mode().IsRegular() {
				handle, err := os.Open(current)
				if err != nil {
					return err
				}
				_, copyErr := io.Copy(writer, handle)
				handle.Close()
				return copyErr
			}
			return nil
		})
	}
	header, err := tar.FileInfoHeader(info, "")
	if err != nil {
		return err
	}
	header.Name = filepath.Base(source)
	uid, gid, uname, gname := fileOwnership(info)
	header.Uid, header.Gid = uid, gid
	header.Uname, header.Gname = uname, gname
	if err := writer.WriteHeader(header); err != nil {
		return err
	}
	if info.Mode().IsRegular() {
		handle, err := os.Open(source)
		if err != nil {
			return err
		}
		defer handle.Close()
		_, err = io.Copy(writer, handle)
		return err
	}
	return nil
}

// compressFile mirrors gzip -1n: best speed, no name, no timestamp.
func compressFile(source string) (string, error) {
	input, err := os.Open(source)
	if err != nil {
		return "", err
	}
	defer input.Close()
	target := source + ".gz"
	output, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return "", err
	}
	writer, err := gzip.NewWriterLevel(output, gzip.BestSpeed)
	if err != nil {
		output.Close()
		return "", err
	}
	writer.ModTime = time.Time{}
	if _, err := io.Copy(writer, input); err != nil {
		writer.Close()
		output.Close()
		return "", err
	}
	if err := writer.Close(); err != nil {
		output.Close()
		return "", err
	}
	if err := output.Close(); err != nil {
		return "", err
	}
	if err := os.Chmod(target, 0o600); err != nil {
		return "", err
	}
	_ = os.Remove(source)
	return target, nil
}

func randomHex(bytesCount int) string {
	buffer := make([]byte, bytesCount)
	if _, err := rand.Read(buffer); err != nil {
		return "000000"
	}
	return hex.EncodeToString(buffer)
}
