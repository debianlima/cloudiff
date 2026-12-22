package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"cloudiff.local/agents/komodo-agent/internal/dockerops"
	"cloudiff.local/agents/komodo-agent/internal/hostcmd"
	"cloudiff.local/agents/komodo-agent/internal/komodo"
	"cloudiff.local/agents/komodo-agent/internal/state"
)

// This file ports the preview lifecycle write routes using the effective Python
// definitions (v144):
//
//	POST /komodo/project/preview/ensure    cloudif_preview_request ensure (6169)
//	POST /komodo/project/preview/recreate  cloudif_preview_request recreate (6169)
//	                                       + _cloudif_preview_create (6142)
//
// The compose stack is written under /etc/komodo/stacks/cloudif-p<N>-preview,
// registered/deployed through Komodo, and persisted in project_preview_state
// (sql/0003). Docker writes use DockerOps; git/probes use hostcmd.

func (s *Server) handleProjectPreviewEnsure(w http.ResponseWriter, r *http.Request) {
	s.handleProjectPreviewRequest(w, r, "ensure")
}

func (s *Server) handleProjectPreviewRecreate(w http.ResponseWriter, r *http.Request) {
	s.handleProjectPreviewRequest(w, r, "recreate")
}

func (s *Server) handleProjectPreviewRequest(w http.ResponseWriter, r *http.Request, operation string) {
	ctx := r.Context()
	payload, ok := s.readPublicationPayload(w, r)
	if !ok {
		return
	}
	project := state.NormalizeProject(strVal(payload["project"]))
	num, okNum := pyIntStrict(payload["public_number"])
	envRev := 0
	if raw, present := payload["environment_revision"]; present && pyTruthy(raw) {
		parsed, okEnv := pyIntStrict(raw)
		if !okEnv {
			okNum = false
		} else {
			envRev = parsed
		}
	}
	if !okNum || project == "" || num < 1 {
		writeJSON(w, http.StatusBadRequest, errorEnvelope("invalid_preview_request", nil))
		return
	}
	values := map[string]any{}
	if raw, okMap := payload["environment_variables"].(map[string]any); okMap {
		values = raw
	}
	digest := ""
	if raw, present := payload["environment_digest"]; present && pyTruthy(raw) {
		digest = strVal(raw)
	}
	actor := "portal"
	if pyTruthy(payload["actor"]) {
		actor = strVal(payload["actor"])
	}
	if err := validateStageEnvironment(values); err != nil {
		writeJSON(w, http.StatusBadRequest, errorEnvelope(err.Error(), nil))
		return
	}
	if fail := s.requireStore(); fail != nil {
		writeJSON(w, fail.Status, errorEnvelope(fail.Code, fail.Extra))
		return
	}
	row, exists, err := s.previewRow(ctx, project)
	if err != nil {
		fail := s.stateFailure(err)
		writeJSON(w, fail.Status, errorEnvelope(fail.Code, fail.Extra))
		return
	}

	var result map[string]any
	var fail *lookupFailure
	switch operation {
	case "ensure":
		expected := fmt.Sprintf("cloudif-p%d-preview-web", num)
		migrated := !exists || row.Container != expected || normalizeResourceID(row.StackID) == ""
		if migrated {
			result, fail = s.previewCreate(ctx, project, num, actor, values, envRev, digest, "current", row, exists)
		} else {
			result, fail = s.previewEnsureIncremental(ctx, project, num, actor, row, values, envRev, digest)
		}
	case "recreate":
		source := ""
		if raw, present := payload["source"]; present && pyTruthy(raw) {
			source = strings.ToLower(strings.TrimSpace(strVal(raw)))
		}
		if source != "production" && source != "template" {
			writeJSON(w, http.StatusBadRequest, errorEnvelope("invalid_preview_source", nil))
			return
		}
		result, fail = s.previewCreate(ctx, project, num, actor, values, envRev, digest, source, row, exists)
	default:
		writeJSON(w, http.StatusBadRequest, errorEnvelope("invalid_preview_operation", nil))
		return
	}
	if fail != nil {
		writeJSON(w, fail.Status, errorEnvelope(fail.Code, fail.Extra))
		return
	}
	status := http.StatusOK
	if okValue, _ := result["ok"].(bool); !okValue {
		status = http.StatusUnprocessableEntity
	}
	writeJSON(w, status, result)
}

func (s *Server) previewRow(ctx context.Context, project string) (state.ProjectPreviewState, bool, error) {
	if s.store == nil {
		return state.ProjectPreviewState{}, false, state.ErrUnsupported
	}
	row, err := s.store.GetProjectPreviewState(ctx, project)
	if errors.Is(err, state.ErrNotFound) {
		return state.ProjectPreviewState{}, false, nil
	}
	if err != nil {
		return state.ProjectPreviewState{}, false, err
	}
	return row, true, nil
}

// previewEnsureIncremental is the non-migrated `ensure` branch of
// cloudif_preview_request (v144): reconcile git, restart only when the
// environment changed, wait for health and update the state row.
func (s *Server) previewEnsureIncremental(ctx context.Context, project string, publicNumber int, actor string, row state.ProjectPreviewState, values map[string]any, envRev int, digest string) (map[string]any, *lookupFailure) {
	expected := fmt.Sprintf("cloudif-p%d-preview-web", publicNumber)
	if _, err := s.stageWriteEnvironment(publicNumber, "w", 1, values); err != nil {
		return map[string]any{
			"ok": false, "error": "preview_environment_write_failed",
			"detail": clipRunes(redactError(err), 300),
		}, nil
	}
	oldHead := row.GitHead
	git := s.previewGitSync(ctx, row.WorkspacePath, true, 8*time.Second, "")
	newHead := strVal(git["head"])
	if oldHead != "" && newHead != "" && oldHead != newHead {
		return s.previewCreate(ctx, project, publicNumber, actor, values, envRev, digest, "current", row, true)
	}
	restart := row.EnvironmentRevision != envRev || row.EnvironmentDigest != digest
	if restart {
		ops := s.dockerOpsClient()
		if ops == nil {
			return nil, dockerOpsFailure(s)
		}
		// Legacy ignores a failed `docker restart` and reports health instead.
		_ = ops.Restart(ctx, expected, 0)
	}
	health := s.waitHealth(ctx, expected, 45)
	healthy := pyTruthy(health["ok"])
	status := "unhealthy"
	if healthy {
		status = "online"
	}
	update := state.ProjectPreviewUpdate{
		Project:             project,
		Status:              status,
		GitSyncStatus:       strVal(git["status"]),
		GitSyncMessage:      strVal(git["message"]),
		GitHead:             newHead,
		EnvironmentRevision: envRev,
		EnvironmentDigest:   digest,
		UpdatedAt:           legacyNow(),
		UpdatedBy:           clipRunes(legacyActor(actor, "portal"), 128),
	}
	if err := s.store.UpdateProjectPreviewState(ctx, update); err != nil {
		return nil, s.stateFailure(err)
	}
	return map[string]any{
		"ok": healthy, "project": project, "public_number": publicNumber,
		"generation": 1, "stageCode": "W1", "container": expected,
		"branch":               s.previewCurrentBranch(ctx, row.WorkspacePath),
		"stack_id":             row.StackID,
		"stack_name":           row.StackName,
		"healthy":              healthy,
		"continuous":           true,
		"git":                  git,
		"environmentRevision":  envRev,
		"secretValuesIncluded": false,
	}, nil
}

// previewCreate ports _cloudif_preview_create (6142).
func (s *Server) previewCreate(ctx context.Context, project string, publicNumber int, actor string, values map[string]any, envRev int, digest, source string, old state.ProjectPreviewState, hasOld bool) (map[string]any, *lookupFailure) {
	project = state.NormalizeProject(project)
	ops := s.dockerOpsClient()
	if ops == nil {
		return nil, dockerOpsFailure(s)
	}
	baseDir := s.projectStackDir(project)
	checkout := s.ensureCheckout(ctx, project, baseDir)
	if !pyTruthy(checkout["ok"]) {
		return map[string]any{
			"ok":      false,
			"error":   "preview_workspace_unavailable",
			"message": "Não foi possível montar o repositório local do projeto.",
		}, nil
	}

	sourceImage := ""
	if source == "production" {
		rel, err := s.store.LatestActiveProductionRelease(ctx, project)
		switch {
		case err == nil:
			sourceImage = strings.TrimSpace(rel.Image)
		case errors.Is(err, state.ErrNotFound):
		default:
			return nil, s.stateFailure(err)
		}
	}
	if sourceImage == "" && source == "current" && hasOld {
		sourceImage = strings.TrimSpace(old.SourceImage)
	}
	if sourceImage == "" {
		runtime := s.runtimeSettings(project)
		base := s.ensureBaseImage(ctx, ops, runtime.PHP, runtime.Node, false)
		if !pyTruthy(base["ok"]) {
			return map[string]any{"ok": false, "error": "preview_runtime_base_failed"}, nil
		}
		sourceImage = strVal(base["image"])
	}
	cfg := s.inspectImageConfig(ctx, ops, sourceImage)
	if !pyTruthy(cfg["ok"]) {
		return map[string]any{"ok": false, "error": "preview_runtime_invalid"}, nil
	}

	root, err := s.stageEnvRoot(publicNumber, "w", 1)
	if err != nil {
		return map[string]any{
			"ok": false, "error": "preview_environment_write_failed",
			"detail": clipRunes(redactError(err), 300),
		}, nil
	}
	envPath, err := s.stageWriteEnvironment(publicNumber, "w", 1, values)
	if err != nil {
		return map[string]any{
			"ok": false, "error": "preview_environment_write_failed",
			"detail": clipRunes(redactError(err), 300),
		}, nil
	}
	launcher, apache, err := s.previewLauncher(root)
	if err != nil {
		return map[string]any{
			"ok": false, "error": "preview_runtime_launcher_failed",
			"detail": clipRunes(redactError(err), 300),
		}, nil
	}
	stack, fail := s.previewStack(ctx, ops, project, publicNumber, sourceImage, cfg, baseDir, envPath, launcher, apache)
	if fail != nil {
		return nil, fail
	}
	if !pyTruthy(stack["ok"]) {
		return stack, nil
	}
	container := strVal(stack["container"])
	stackID := strVal(stack["stack_id"])
	stackName := strVal(stack["stack_name"])
	oldContainer := ""
	if hasOld {
		oldContainer = strings.TrimSpace(old.Container)
	}
	if oldContainer != "" && oldContainer != container {
		_ = ops.Remove(ctx, oldContainer, dockerops.RemoveOptions{Force: true})
	}
	git := s.previewGitSync(ctx, baseDir, true, 8*time.Second, "")
	health := s.waitHealth(ctx, container, 15)
	healthy := pyTruthy(health["ok"])
	status := "unhealthy"
	if healthy {
		status = "online"
	}
	entry := stringSlice(cfg["entrypoint"])
	cmd := stringSlice(cfg["cmd"])
	startupJSON := `{"entrypoint":` + compactJSON(entry) + `,"cmd":` + compactJSON(cmd) + `}`
	prevBranch := ""
	if hasOld {
		prevBranch = old.GitBranch
	}
	row := state.ProjectPreviewState{
		Project:             project,
		PublicNumber:        publicNumber,
		Generation:          1,
		Container:           container,
		SourceImage:         sourceImage,
		SourceImageID:       strVal(cfg["image_id"]),
		StartupJSON:         startupJSON,
		WorkspacePath:       baseDir,
		Status:              status,
		GitSyncStatus:       strVal(git["status"]),
		GitSyncMessage:      strVal(git["message"]),
		GitHead:             strVal(git["head"]),
		EnvironmentRevision: envRev,
		EnvironmentDigest:   digest,
		UpdatedAt:           legacyNow(),
		UpdatedBy:           clipRunes(legacyActor(actor, "portal"), 128),
		StackID:             stackID,
		StackName:           stackName,
		GitBranch:           prevBranch,
	}
	if err := s.store.UpsertProjectPreviewState(ctx, row); err != nil {
		return nil, s.stateFailure(err)
	}
	return map[string]any{
		"ok": true, "project": project, "public_number": publicNumber,
		"generation": 1, "stage": "preview", "stageCode": "W1",
		"container": container, "stack_id": stackID, "stack_name": stackName,
		"sourceImage": sourceImage, "sourceImageId": strVal(cfg["image_id"]),
		"workspace": baseDir, "healthy": healthy, "git": git,
		"environmentRevision": envRev, "environmentDigest": digest,
		"continuous": true, "secretValuesIncluded": false,
	}, nil
}

// previewGitSync ports _cloudif_preview_git_sync (4078).
func (s *Server) previewGitSync(ctx context.Context, workspace string, allowFastForward bool, remoteTimeout time.Duration, branch string) map[string]any {
	workspace = strings.TrimSpace(workspace)
	if remoteTimeout <= 0 {
		remoteTimeout = 8 * time.Second
	}
	if workspace == "" {
		return map[string]any{
			"ok": false, "remoteAvailable": false, "status": "missing",
			"message": "Workspace Git local indisponível.", "branch": strings.TrimSpace(branch),
		}
	}
	if _, err := os.Stat(filepath.Join(workspace, ".git")); err != nil {
		return map[string]any{
			"ok": false, "remoteAvailable": false, "status": "missing",
			"message": "Workspace Git local indisponível.", "branch": strings.TrimSpace(branch),
		}
	}
	branchName := strings.TrimSpace(branch)
	if branchName == "" {
		branchName = strings.TrimSpace(s.previewCurrentBranch(ctx, workspace))
	}
	if branchName == "" {
		branchName = "main"
	}
	upstream := "origin/" + branchName
	gitRun := func(timeout time.Duration, args ...string) hostcmd.Result {
		return s.hostRun(ctx, "git", append([]string{"-C", workspace}, args...), "", timeout)
	}

	fetch := gitRun(remoteTimeout, "fetch", "--quiet", "origin", branchName)
	remote := fetch.OK()
	head := ""
	if res := gitRun(15*time.Second, "rev-parse", "HEAD"); res.OK() {
		head = strings.TrimSpace(res.Stdout)
	}
	origin := ""
	if remote {
		if res := gitRun(15*time.Second, "rev-parse", upstream); res.OK() {
			origin = strings.TrimSpace(res.Stdout)
		}
	}
	dirty := false
	if res := gitRun(15*time.Second, "status", "--porcelain"); res.OK() {
		dirty = strings.TrimSpace(res.Stdout) != ""
	}
	ahead, behind := 0, 0
	if remote && len(head) == 40 && len(origin) == 40 {
		if res := gitRun(15*time.Second, "rev-list", "--left-right", "--count", "HEAD..."+upstream); res.OK() {
			counts := strings.Fields(strings.TrimSpace(res.Stdout))
			if len(counts) == 2 {
				a, errA := strconv.Atoi(counts[0])
				b, errB := strconv.Atoi(counts[1])
				if errA == nil && errB == nil {
					ahead, behind = a, b
				}
			}
		}
		if allowFastForward && !dirty && ahead == 0 && behind > 0 {
			mergeTimeout := 8 * time.Second
			if remoteTimeout > mergeTimeout {
				mergeTimeout = remoteTimeout
			}
			if res := gitRun(mergeTimeout, "merge", "--ff-only", upstream); res.OK() {
				if headRes := gitRun(15*time.Second, "rev-parse", "HEAD"); headRes.OK() {
					head = strings.TrimSpace(headRes.Stdout)
				}
				behind = 0
			}
		}
	}
	base := map[string]any{
		"ok": true, "branch": branchName, "head": head, "dirty": dirty,
		"ahead": ahead, "behind": behind,
	}
	if !remote {
		base["remoteAvailable"] = false
		base["status"] = "degraded"
		base["origin"] = origin
		base["message"] = "Estamos com dificuldade de conexão com o repositório Git. O Preview continua usando a cópia local. Tente novamente em alguns instantes ou procure o administrador."
		return base
	}
	base["remoteAvailable"] = true
	base["origin"] = origin
	if dirty && behind > 0 {
		base["status"] = "conflict"
		base["message"] = "Há alterações locais e remotas pendentes. Sincronize o código antes de enviar para homologação."
		return base
	}
	if dirty {
		base["status"] = "local_changes"
		base["message"] = "Alterações locais ainda não sincronizadas."
		return base
	}
	base["status"] = "synced"
	base["message"] = "Repositório sincronizado."
	return base
}

// ensureCheckout ports _cloudif_v143_ensure_checkout (5521). Komodo Mongo
// operation polling is not available in Go; the local .git directory is polled
// with the same bounded deadline instead.
func (s *Server) ensureCheckout(ctx context.Context, project, baseDir string) map[string]any {
	project = state.NormalizeProject(project)
	if fi, err := os.Stat(filepath.Join(baseDir, ".git")); err == nil && fi.IsDir() {
		return map[string]any{"ok": true, "created": false, "base_dir": baseDir}
	}
	integration := state.Integration{}
	if s.store != nil {
		if got, err := s.store.GetIntegration(ctx, project); err == nil {
			integration = got
		}
	}
	var repoID, stackID string
	var repoAttempts, stackAttempts []any
	if s.komodo != nil {
		_, repoID, repoAttempts = s.v131Repo(ctx, integration.RepoID, project)
		_, stackID, stackAttempts = s.v131Stack(ctx, integration.StackID, project)
	}
	actions := []any{}
	if repoID != "" {
		params := map[string]any{"repo": repoID}
		res := s.komodoCall(ctx, komodo.Execute, "CloneRepo", params)
		actions = append(actions, map[string]any{
			"operation": "CloneRepo",
			"result":    v131Envelope(res, komodo.Execute, "CloneRepo", params),
		})
	}
	if stackID != "" {
		params := map[string]any{"stack": stackID}
		res := s.komodoCall(ctx, komodo.Execute, "PullStack", params)
		actions = append(actions, map[string]any{
			"operation": "PullStack",
			"result":    v131Envelope(res, komodo.Execute, "PullStack", params),
		})
	}
	timeout := legacyTimeout(s.checkoutTimeout, 180*time.Second)
	poll := legacyTimeout(s.checkoutPoll, 3*time.Second)
	deadline := time.Now().Add(timeout)
	for {
		if fi, err := os.Stat(filepath.Join(baseDir, ".git")); err == nil && fi.IsDir() {
			return map[string]any{
				"ok": true, "created": true, "base_dir": baseDir,
				"repo_id": repoID, "stack_id": stackID, "actions": actions,
			}
		}
		if ctx.Err() != nil || !time.Now().Before(deadline) {
			break
		}
		wait := poll
		if remaining := time.Until(deadline); wait > remaining {
			wait = remaining
		}
		if wait <= 0 {
			break
		}
		select {
		case <-ctx.Done():
		case <-time.After(wait):
		}
		if ctx.Err() != nil {
			break
		}
	}
	return map[string]any{
		"ok": false, "error": "git_repository_missing_after_reconcile",
		"base_dir": baseDir, "repo_id": repoID, "stack_id": stackID,
		"repo_attempts": tailAny(repoAttempts, 3), "stack_attempts": tailAny(stackAttempts, 3),
		"actions": actions,
	}
}

func tailAny(values []any, limit int) []any {
	if limit <= 0 || len(values) <= limit {
		return append([]any{}, values...)
	}
	return append([]any{}, values[len(values)-limit:]...)
}

// previewLauncher ports _cloudif_preview_launcher (4052).
func (s *Server) previewLauncher(root string) (string, string, error) {
	launcher := filepath.Join(root, "preview-launcher.js")
	if err := os.WriteFile(launcher, []byte(previewLauncherJS), 0o644); err != nil {
		return "", "", err
	}
	_ = os.Chmod(launcher, 0o644)
	apache := filepath.Join(root, "preview-security.conf")
	if err := os.WriteFile(apache, []byte(previewApacheSecurity), 0o644); err != nil {
		return "", "", err
	}
	_ = os.Chmod(apache, 0o644)
	return launcher, apache, nil
}

type previewPersistentMount struct {
	Name   string
	Source string
	Target string
}

// previewPersistentMounts ports _cloudif_v144_preview_persistent_mounts (6077).
func (s *Server) previewPersistentMounts(baseDir string, publicNumber int) ([]previewPersistentMount, error) {
	manifest := filepath.Join(baseDir, ".cloudif", "runtime.json")
	fi, err := os.Stat(manifest)
	if err != nil || fi.IsDir() {
		return nil, nil
	}
	raw, err := os.ReadFile(manifest)
	if err != nil {
		return nil, errPreviewRuntimeManifestInvalid
	}
	data := map[string]any{}
	if strings.TrimSpace(string(raw)) != "" {
		if err := json.Unmarshal(raw, &data); err != nil || data == nil {
			return nil, errPreviewRuntimeManifestInvalid
		}
	}
	var preview map[string]any
	switch value := data["preview"].(type) {
	case nil:
		preview = map[string]any{}
	case map[string]any:
		preview = value
	default:
		if !pyTruthy(value) {
			preview = map[string]any{}
		} else {
			return nil, errPreviewRuntimeManifestInvalid
		}
	}
	rawEntries := preview["persistentStorage"]
	if !pyTruthy(rawEntries) {
		return nil, nil
	}
	entries, ok := rawEntries.([]any)
	if !ok || len(entries) > 4 {
		return nil, errPreviewPersistentStorageInvalid
	}
	root := strings.TrimSpace(s.previewDataRoot)
	if root == "" || !filepath.IsAbs(root) {
		return nil, errPreviewPersistentStorageRootInvalid
	}
	if info, err := os.Lstat(root); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return nil, errPreviewPersistentStorageRootInvalid
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, errPreviewPersistentStorageRootInvalid
	}
	_ = os.Chmod(root, 0o700)
	if info, err := os.Stat(root); err != nil || !info.IsDir() {
		return nil, errPreviewPersistentStorageRootInvalid
	}
	stage := filepath.Join(root, fmt.Sprintf("p%d", publicNumber), "w1")
	if info, err := os.Lstat(stage); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return nil, errPreviewPersistentStorageRootInvalid
	}
	if err := os.MkdirAll(stage, 0o700); err != nil {
		return nil, errPreviewPersistentStorageRootInvalid
	}
	_ = os.Chmod(stage, 0o700)
	if info, err := os.Stat(stage); err != nil || !info.IsDir() {
		return nil, errPreviewPersistentStorageRootInvalid
	}
	seen := map[string]bool{}
	result := make([]previewPersistentMount, 0, len(entries))
	for _, rawEntry := range entries {
		entry, ok := rawEntry.(map[string]any)
		if !ok || len(entry) != 1 {
			return nil, errPreviewPersistentStorageInvalid
		}
		if _, ok := entry["name"]; !ok {
			return nil, errPreviewPersistentStorageInvalid
		}
		name := ""
		if rawName, ok := entry["name"]; ok && pyTruthy(rawName) {
			name = strVal(rawName)
		}
		if !rePersistentName.MatchString(name) || seen[name] {
			return nil, errPreviewPersistentStorageInvalid
		}
		seen[name] = true
		source := filepath.Join(stage, name)
		if info, err := os.Lstat(source); err == nil {
			if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
				return nil, errPreviewPersistentStoragePathInvalid
			}
		}
		if err := os.MkdirAll(source, 0o700); err != nil {
			return nil, errPreviewPersistentStoragePathInvalid
		}
		_ = os.Chmod(source, 0o700)
		if info, err := os.Stat(source); err != nil || !info.IsDir() {
			return nil, errPreviewPersistentStoragePathInvalid
		}
		result = append(result, previewPersistentMount{
			Name:   name,
			Source: source,
			Target: "/var/lib/cloudif-data/" + name,
		})
	}
	return result, nil
}

// previewStack ports _cloudif_v144_preview_stack (6104).
func (s *Server) previewStack(ctx context.Context, ops dockerops.DockerOps, project string, publicNumber int, sourceImage string, cfg map[string]any, baseDir, envPath, launcher, apache string) (map[string]any, *lookupFailure) {
	project = state.NormalizeProject(project)
	name := fmt.Sprintf("cloudif-p%d-preview", publicNumber)
	container := fmt.Sprintf("cloudif-p%d-preview-web", publicNumber)
	stackDir := filepath.Join(s.stackRoot, name)
	if err := os.MkdirAll(stackDir, 0o700); err != nil {
		return map[string]any{
			"ok": false, "error": "preview_compose_write_failed",
			"detail": clipRunes(redactError(err), 300),
		}, nil
	}
	_ = os.Chmod(stackDir, 0o700)

	persistent, err := s.previewPersistentMounts(baseDir, publicNumber)
	if err != nil {
		return map[string]any{"ok": false, "error": err.Error(), "persistentStorage": []any{}}, nil
	}
	apacheOK := false
	probe := s.hostRun(ctx, "docker", []string{
		"run", "--rm", "--entrypoint", "sh", sourceImage,
		"-lc", "test -d /etc/apache2/conf-enabled",
	}, "", 30*time.Second)
	apacheOK = probe.OK()

	compose := buildPreviewCompose(project, publicNumber, sourceImage, cfg, baseDir, envPath, launcher, apache, persistent, apacheOK)
	composePath := filepath.Join(stackDir, "docker-compose.yml")
	if err := writeFileAtomic(composePath, compose, 0o600); err != nil {
		return map[string]any{
			"ok": false, "error": "preview_compose_write_failed",
			"detail": clipRunes(redactError(err), 300),
		}, nil
	}

	serverID, fail := s.serverIDFor(ctx, project)
	if fail != nil {
		return nil, fail
	}
	if serverID == "" {
		return map[string]any{"ok": false, "error": "preview_server_missing"}, nil
	}
	stackCfg := map[string]any{
		"server_id":       serverID,
		"files_on_host":   true,
		"run_build":       false,
		"auto_pull":       false,
		"file_contents":   "",
		"file_paths":      []string{"docker-compose.yml"},
		"env_file_path":   "",
		"project_name":    strings.ReplaceAll(name, "-", "_"),
		"linked_repo":     "",
		"repo":            "",
		"branch":          "",
		"commit":          "",
		"git_provider":    "",
		"git_https":       true,
		"run_directory":   stackDir,
		"webhook_enabled": false,
		"reclone":         false,
		"send_alerts":     false,
	}
	item := s.stackItemByName(ctx, name)
	stackID := ""
	if item != nil {
		stackID = normalizeResourceID(oidFromMap(item))
		params := map[string]any{"id": stackID, "config": stackCfg}
		res := s.komodoCall(ctx, komodo.Write, "UpdateStack", params)
		if !res.OK {
			return map[string]any{
				"ok": false, "error": "preview_stack_update_failed",
				"result": v131Envelope(res, komodo.Write, "UpdateStack", params),
			}, nil
		}
	} else {
		params := map[string]any{"name": name, "config": stackCfg}
		res := s.komodoCall(ctx, komodo.Write, "CreateStack", params)
		if !res.OK {
			return map[string]any{
				"ok": false, "error": "preview_stack_create_failed",
				"result": v131Envelope(res, komodo.Write, "CreateStack", params),
			}, nil
		}
		if data, ok := decodeMap(res.Data); ok {
			stackID = normalizeResourceID(oidFromMap(data))
		}
		if stackID == "" {
			delay := legacyTimeout(s.stackPollDelay, time.Second)
			if delay > 0 {
				select {
				case <-ctx.Done():
				case <-time.After(delay):
				}
			}
			if again := s.stackItemByName(ctx, name); again != nil {
				stackID = normalizeResourceID(oidFromMap(again))
			}
		}
	}
	if stackID == "" {
		return map[string]any{"ok": false, "error": "preview_stack_id_missing"}, nil
	}
	deployParams := map[string]any{"stack": stackID}
	deploy := s.komodoCall(ctx, komodo.Execute, "DeployStack", deployParams)
	if !deploy.OK {
		return map[string]any{
			"ok": false, "error": "preview_stack_deploy_failed",
			"result": v131Envelope(deploy, komodo.Execute, "DeployStack", deployParams),
		}, nil
	}
	health := s.waitHealth(ctx, container, 75)
	return map[string]any{
		"ok": pyTruthy(health["ok"]), "stack_id": stackID, "stack_name": name,
		"container": container, "server_id": serverID, "health": health,
		"persistentStorage": persistentStorageView(persistent),
	}, nil
}

func persistentStorageView(items []previewPersistentMount) []any {
	out := make([]any, 0, len(items))
	for _, item := range items {
		out = append(out, map[string]any{
			"name": item.Name, "source": item.Source, "target": item.Target,
		})
	}
	return out
}

func (s *Server) stackItemByName(ctx context.Context, name string) map[string]any {
	listed := s.komodoCall(ctx, komodo.Read, "ListStacks", map[string]any{"limit": 0})
	for _, raw := range listItems(listed.Data) {
		if item, ok := raw.(map[string]any); ok && strVal(item["name"]) == name {
			return item
		}
	}
	return nil
}

// buildPreviewCompose renders the deterministic compose file written by
// _cloudif_v144_preview_stack. Every interpolated value is JSON-quoted.
func buildPreviewCompose(project string, publicNumber int, sourceImage string, cfg map[string]any, baseDir, envPath, launcher, apache string, persistent []previewPersistentMount, apacheOK bool) string {
	container := fmt.Sprintf("cloudif-p%d-preview-web", publicNumber)
	type mount struct {
		Target   string
		Source   string
		ReadOnly bool
	}
	mounts := []mount{
		{"/var/www/html", baseDir, false},
		{"/run/cloudif/runtime.env", envPath, true},
		{"/opt/cloudif/preview-launcher.js", launcher, true},
	}
	for _, item := range persistent {
		mounts = append(mounts, mount{item.Target, item.Source, false})
	}
	if apacheOK {
		mounts = append(mounts, mount{"/etc/apache2/conf-enabled/cloudif-preview-security.conf", apache, true})
	}
	lines := []string{
		"services:",
		"  web:",
		"    image: " + jsonQuote(sourceImage),
		"    container_name: " + container,
		"    restart: unless-stopped",
		`    entrypoint: ["node","/opt/cloudif/preview-launcher.js"]`,
		"    command: " + compactJSON(stringSlice(cfg["startup"])),
		"    labels:",
		"      cloudif.project: " + jsonQuote(project),
		`      cloudif.stage: "preview"`,
		`      cloudif.stage-number: "1"`,
		"      org.cloudiff.project: " + jsonQuote(project),
		"      org.cloudiff.public-number: " + jsonQuote(strconv.Itoa(publicNumber)),
		`      org.cloudiff.stage: "preview"`,
		`      org.cloudiff.stage-number: "1"`,
		`      org.cloudiff.source-preview-bridge: "true"`,
		"    volumes:",
	}
	for _, mount := range mounts {
		readOnly := "false"
		if mount.ReadOnly {
			readOnly = "true"
		}
		lines = append(lines,
			"      - type: bind",
			"        source: "+jsonQuote(mount.Source),
			"        target: "+jsonQuote(mount.Target),
			"        read_only: "+readOnly,
			"        bind:",
			"          create_host_path: false",
		)
	}
	lines = append(lines,
		"    healthcheck:",
		`      test: ["CMD-SHELL","curl -fsS http://127.0.0.1/.cloudif-health >/dev/null"]`,
		"      interval: 5s",
		"      timeout: 4s",
		"      retries: 18",
		"      start_period: 15s",
		"    networks:",
		"      cloudif-publications:",
		"        aliases:",
		fmt.Sprintf("          - cloudif-p%d-w1-preview-web", publicNumber),
		"networks:",
		"  cloudif-publications:",
		"    external: true",
		"",
	)
	return strings.Join(lines, "\n")
}

func writeFileAtomic(path, content string, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp := filepath.Join(dir, "."+filepath.Base(path)+".tmp")
	if err := os.WriteFile(tmp, []byte(content), perm); err != nil {
		return err
	}
	_ = os.Chmod(tmp, perm)
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	_ = os.Chmod(path, perm)
	return nil
}
