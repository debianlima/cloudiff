package executor

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"time"

	"cloudiff.local/agents/multiservice-deployment-executor/internal/contract"
	"cloudiff.local/agents/multiservice-deployment-executor/internal/jsonx"
	"cloudiff.local/agents/multiservice-deployment-executor/internal/state"
)

var mountFilePattern = regexp.MustCompile(`^mount-[0-9]+\.tar$`)

// RecoverInterruptedPreviewSnapshots mirrors
// recover_interrupted_preview_snapshots(): a capture that completed on disk but
// never committed is promoted to ready; anything else is failed and its paused
// containers are unpaused.
func (e *Executor) RecoverInterruptedPreviewSnapshots(ctx context.Context) jsonx.Object {
	capturing := e.store.SnapshotsByStatus(state.SnapshotCapturing)
	projects := map[string]bool{}
	for _, row := range capturing {
		if row.ProjectSlug != "" {
			projects[row.ProjectSlug] = true
		}
	}
	completed := []string{}
	failed := []string{}
	for _, row := range capturing {
		done := e.recoverCompletedPreviewSnapshot(row)
		if done {
			completed = append(completed, row.SnapshotID)
			for _, temporary := range globTemporary(e.cfg.SnapshotRoot, row.SnapshotID) {
				_ = os.RemoveAll(temporary)
			}
			continue
		}
		manifest := map[string]any{}
		_ = json.Unmarshal([]byte(row.ManifestJSON), &manifest)
		manifest["source_kind"] = contract.PyStrDefault(manifest["source_kind"], "preview-runtime")
		manifest["services"] = []any{}
		manifest["captureStatus"] = "failed"
		manifest["captureErrorCode"] = "executor_restarted_during_capture"
		row.ManifestJSON = compactJSON(manifest)
		row.Status = state.SnapshotFailed
		_ = e.store.PutSnapshot(row)
		failed = append(failed, row.SnapshotID)
		for _, temporary := range globTemporary(e.cfg.SnapshotRoot, row.SnapshotID) {
			_ = os.RemoveAll(temporary)
		}
	}
	unpaused := []string{}
	if len(projects) > 0 {
		for _, id := range splitLines(e.docker(ctx, 30*time.Second, "ps", "-aq", "--filter", "status=paused").Stdout) {
			inspected, err := e.inspect(ctx, id)
			if err != nil || len(inspected) == 0 {
				continue
			}
			labels := labelsOf(inspected[0])
			project := contract.PyStr(labels["org.cloudiff.project"])
			if project == "" {
				project = contract.PyStr(labels["com.cloudiff.project"])
			}
			if project == "" {
				project = contract.PyStr(labels["cloudif.project"])
			}
			stage := contract.PyStr(labels["org.cloudiff.stage"])
			if stage == "" {
				stage = contract.PyStr(labels["com.cloudiff.environment"])
			}
			if stage == "" {
				stage = contract.PyStr(labels["cloudif.stage"])
			}
			if projects[project] && (stage == "preview" || stage == "restored-candidate") {
				name := stringsTrimSlash(contract.PyStr(inspected[0]["Name"]))
				e.docker(ctx, 30*time.Second, "unpause", name)
				unpaused = append(unpaused, name)
			}
		}
	}
	sort.Strings(completed)
	sort.Strings(failed)
	sort.Strings(unpaused)
	return jsonx.O(
		"completedCaptures", completed,
		"failedCaptures", len(failed),
		"failedSnapshotIds", failed,
		"unpaused", unpaused,
	)
}

func stringsTrimSlash(value string) string {
	if len(value) > 0 && value[0] == '/' {
		return value[1:]
	}
	return value
}

var serviceNamePattern = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)

// recoverCompletedPreviewSnapshot mirrors _recover_completed_preview_snapshot().
func (e *Executor) recoverCompletedPreviewSnapshot(row state.ComposeSnapshot) bool {
	snapshotID := row.SnapshotID
	root := filepath.Join(e.cfg.SnapshotRoot, snapshotID)
	manifestPath := filepath.Join(root, "manifest.json")
	privatePath := filepath.Join(root, "private-spec.json")
	info, err := os.Stat(root)
	if err != nil || !info.IsDir() {
		return false
	}
	manifestRaw, err := os.ReadFile(manifestPath)
	if err != nil {
		return false
	}
	privateRaw, err := os.ReadFile(privatePath)
	if err != nil {
		return false
	}
	manifest, err := decodeJSONUseNumber(manifestRaw)
	if err != nil {
		return false
	}
	if contract.PyStr(manifest["source_kind"]) != "preview-runtime" || contract.PyStr(manifest["project_slug"]) != row.ProjectSlug {
		return false
	}
	privateSHA := contract.PyStr(manifest["private_spec_sha256"])
	if !contract.SHA256Pattern.MatchString(privateSHA) || contract.HexDigest(privateRaw) != privateSHA {
		return false
	}
	var private map[string]any
	if err := json.Unmarshal(privateRaw, &private); err != nil {
		return false
	}
	rootfsArchive := map[string]string{}
	for _, rawService := range arr(private["services"]) {
		spec := obj(rawService)
		rootfsArchive[contract.PyStr(spec["service"])] = contract.PyStr(obj(spec["rootfs"])["archive"])
	}
	total := int64(0)
	for _, rawService := range arr(manifest["services"]) {
		service := obj(rawService)
		name := contract.PyStr(service["service"])
		if name == "" || !serviceNamePattern.MatchString(name) {
			return false
		}
		rootfs := obj(service["rootfs"])
		archiveName := rootfsArchive[name]
		if archiveName == "" {
			archiveName = "artifacts/" + name + "/rootfs.tar"
		}
		rootfsPath := filepath.Join(root, filepath.FromSlash(archiveName))
		if !fileExists(rootfsPath) {
			return false
		}
		stat, err := os.Stat(rootfsPath)
		if err != nil || int64(objectIntFromAny(rootfs["bytes"])) != stat.Size() {
			return false
		}
		digest, err := shaFile(rootfsPath)
		if err != nil || digest != contract.PyStr(rootfs["sha256"]) {
			return false
		}
		total += stat.Size()
		for _, rawMount := range arr(service["mounts"]) {
			mount := obj(rawMount)
			filename := contract.PyStr(mount["file"])
			if !mountFilePattern.MatchString(filename) {
				return false
			}
			archive := filepath.Join(root, "artifacts", name, filename)
			if !fileExists(archive) {
				return false
			}
			stat, err := os.Stat(archive)
			if err != nil || int64(objectIntFromAny(mount["bytes"])) != stat.Size() {
				return false
			}
			digest, err := shaFile(archive)
			if err != nil || digest != contract.PyStr(mount["sha256"]) {
				return false
			}
			total += stat.Size()
		}
	}
	if total != int64(objectIntFromAny(manifest["artifact_bytes"])) {
		return false
	}
	row.ManifestJSON = compactJSON(manifest)
	row.SnapshotDigest = contract.DigestOf(manifest)
	row.SourceDigest = contract.PyStrDefault(manifest["source_digest"], row.SourceDigest)
	row.SourceCommit = contract.PyStrDefault(manifest["source_commit"], row.SourceCommit)
	row.EdgeService = contract.PyStrDefault(manifest["edge_service"], row.EdgeService)
	if edge, ok := contract.AsInt(manifest["edge_port"]); ok {
		row.EdgePort = edge
	}
	row.Status = state.SnapshotReady
	return e.store.PutSnapshot(row) == nil
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}
