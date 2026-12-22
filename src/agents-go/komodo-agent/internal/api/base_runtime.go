package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"cloudiff.local/agents/komodo-agent/internal/dockerops"
	"cloudiff.local/agents/komodo-agent/internal/state"
)

// This file ports the base lifecycle write routes:
//
//	POST /komodo/project/base/ensure    _cloudif_project_base_ensure (5418)
//	POST /komodo/project/base/snapshot  _cloudif_project_base_snapshot (5453)
//
// Both keep the legacy request validation/envelopes and publication auth class.
// Docker writes use DockerOps (allowlisted argv), the one-shot PHP version probe
// uses hostcmd, and runtime state uses the sql/0003 tables.

func (s *Server) handleProjectBaseEnsure(w http.ResponseWriter, r *http.Request) {
	s.handleProjectBaseRequest(w, r, "ensure")
}

func (s *Server) handleProjectBaseSnapshot(w http.ResponseWriter, r *http.Request) {
	s.handleProjectBaseRequest(w, r, "snapshot")
}

func (s *Server) handleProjectBaseRequest(w http.ResponseWriter, r *http.Request, operation string) {
	payload, ok := s.readPublicationPayload(w, r)
	if !ok {
		return
	}
	allowed := map[string]bool{"project": true, "project_slug": true, "public_number": true, "actor": true}
	for key := range payload {
		if !allowed[key] {
			writeJSON(w, http.StatusBadRequest, errorEnvelope("invalid_request", nil))
			return
		}
	}
	rawProject := payload["project"]
	if !pyTruthy(rawProject) {
		rawProject = payload["project_slug"]
	}
	project := state.NormalizeProject(strVal(rawProject))
	publicNumber := pyIntOrZero(payload["public_number"])
	defaultActor := "portal"
	if operation == "snapshot" {
		defaultActor = "publication"
	}
	actor := defaultActor
	if pyTruthy(payload["actor"]) {
		actor = strVal(payload["actor"])
	}

	var result map[string]any
	var fail *lookupFailure
	switch operation {
	case "ensure":
		result, fail = s.projectBaseEnsure(r.Context(), project, publicNumber, actor)
	case "snapshot":
		result, fail = s.projectBaseSnapshot(r.Context(), project, publicNumber, actor)
	default:
		result = map[string]any{"ok": false, "error": "not_found"}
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

// projectBaseEnsure ports _cloudif_project_base_ensure (5418).
func (s *Server) projectBaseEnsure(ctx context.Context, project string, publicNumber int, actor string) (map[string]any, *lookupFailure) {
	project = state.NormalizeProject(project)
	if project == "" || publicNumber < 1 {
		return map[string]any{"ok": false, "error": "invalid_project_base_request"}, nil
	}
	if fail := s.requireStore(); fail != nil {
		return nil, fail
	}
	ops := s.dockerOpsClient()
	if ops == nil {
		return nil, dockerOpsFailure(s)
	}
	// Probe the state row before any Docker effect so a backend that cannot
	// serve project_base_state fails closed with 503.
	_, rowErr := s.store.GetProjectBaseState(ctx, project)
	if rowErr != nil && !errors.Is(rowErr, state.ErrNotFound) {
		return nil, s.stateFailure(rowErr)
	}
	rowMissing := errors.Is(rowErr, state.ErrNotFound)

	runtime := s.runtimeSettings(project)
	shared := s.ensureBaseImage(ctx, ops, runtime.PHP, runtime.Node, false)
	if !pyTruthy(shared["ok"]) {
		return map[string]any{"ok": false, "error": "runtime_base_build_failed"}, nil
	}
	sharedImage := strVal(shared["image"])
	workspace := fmt.Sprintf("cloudif-p%d-base-editor", publicNumber)
	created := false
	if _, err := ops.InspectContainer(ctx, workspace); err != nil {
		spec := dockerops.RunSpec{
			Name:          workspace,
			Image:         sharedImage,
			RestartPolicy: dockerops.RestartUnlessStopped,
			Labels: map[string]string{
				"cloudif.project":       project,
				"cloudif.role":          "base-editor",
				"cloudif.public-number": fmt.Sprintf("%d", publicNumber),
			},
		}
		if _, runErr := ops.Run(ctx, spec); runErr != nil {
			return map[string]any{
				"ok": false, "error": "base_workspace_create_failed",
				"detail": dockerErrorDetail(runErr, 800),
			}, nil
		}
		created = true
	} else {
		// Legacy ignores `docker start` failures on an existing workspace.
		_ = ops.Start(ctx, workspace)
	}

	if rowMissing {
		observedPHP := runtime.PHP
		if pyTruthy(shared["resolved_php_version"]) {
			observedPHP = strVal(shared["resolved_php_version"])
		}
		newRow := state.ProjectBaseState{
			Project:            project,
			PublicNumber:       publicNumber,
			WorkspaceContainer: workspace,
			CurrentRevision:    0,
			CurrentImage:       "",
			CurrentImageID:     "",
			RuntimeTemplate:    runtime.RuntimeTemplate,
			PHPVersion:         observedPHP,
			UpdatedAt:          legacyNow(),
			UpdatedBy:          clipRunes(legacyActor(actor, "portal"), 128),
		}
		if _, _, ensureErr := s.store.EnsureProjectBaseState(ctx, newRow); ensureErr != nil {
			return nil, s.stateFailure(ensureErr)
		}
	}

	serverID, fail := s.serverIDFor(ctx, project)
	if fail != nil {
		return nil, fail
	}
	if serverID == "" {
		return map[string]any{"ok": false, "error": "base_workspace_server_missing"}, nil
	}
	terminal := s.ensureContainerTerminal(ctx, serverID, workspace)
	if !pyTruthy(terminal["ok"]) {
		return map[string]any{"ok": false, "error": "base_workspace_terminal_failed"}, nil
	}

	status := s.projectBaseStatusData(ctx, project, publicNumber)
	status["created"] = created
	status["shared_base"] = sharedImage
	status["php_requested"] = runtime.PHP
	resolved := strVal(shared["resolved_php_version"])
	if resolved == "" {
		resolved = strVal(status["php_version"])
	}
	status["php_resolved_version"] = resolved
	status["server_id"] = serverID
	status["terminal"] = terminal["terminal"]
	status["terminal_created"] = pyTruthy(terminal["created"])
	return status, nil
}

// projectBaseSnapshot ports _cloudif_project_base_snapshot (5453).
func (s *Server) projectBaseSnapshot(ctx context.Context, project string, publicNumber int, actor string) (map[string]any, *lookupFailure) {
	ensured, fail := s.projectBaseEnsure(ctx, project, publicNumber, actor)
	if fail != nil {
		return nil, fail
	}
	if okValue, _ := ensured["ok"].(bool); !okValue {
		return ensured, nil
	}
	project = state.NormalizeProject(project)
	workspace := strVal(ensured["workspace_container"])
	row, err := s.store.GetProjectBaseState(ctx, project)
	if err != nil && !errors.Is(err, state.ErrNotFound) {
		return nil, s.stateFailure(err)
	}
	revision := row.CurrentRevision + 1
	tag := fmt.Sprintf("cloudif/project-%d:base-r%d", publicNumber, revision)
	ops := s.dockerOpsClient()
	if ops == nil {
		return nil, dockerOpsFailure(s)
	}
	if _, err := ops.Commit(ctx, dockerops.CommitSpec{Container: workspace, Image: tag}); err != nil {
		return map[string]any{
			"ok": false, "error": "base_snapshot_failed",
			"detail": dockerErrorDetail(err, 800),
		}, nil
	}
	inspect, err := ops.InspectImage(ctx, tag)
	if err != nil || !reSHA256ImageID.MatchString(strings.TrimSpace(inspect.ID)) {
		return map[string]any{"ok": false, "error": "base_snapshot_digest_missing"}, nil
	}
	imageID := strings.TrimSpace(inspect.ID)
	runtime := s.runtimeSettings(project)
	created := legacyNow()
	actorValue := clipRunes(legacyActor(actor, "publication"), 128)
	observedPHP := row.PHPVersion
	if observedPHP == "" {
		observedPHP = runtime.PHP
	}
	rev := state.ProjectBaseRevision{
		Project:         project,
		Revision:        revision,
		Image:           tag,
		ImageID:         imageID,
		RuntimeTemplate: runtime.RuntimeTemplate,
		PHPVersion:      observedPHP,
		CreatedAt:       created,
		CreatedBy:       actorValue,
	}
	st := state.ProjectBaseState{
		Project:            project,
		PublicNumber:       publicNumber,
		WorkspaceContainer: workspace,
		CurrentRevision:    revision,
		CurrentImage:       tag,
		CurrentImageID:     imageID,
		RuntimeTemplate:    runtime.RuntimeTemplate,
		PHPVersion:         observedPHP,
		UpdatedAt:          created,
		UpdatedBy:          actorValue,
	}
	if err := s.store.SaveProjectBaseSnapshot(ctx, rev, st); err != nil {
		return nil, s.stateFailure(err)
	}
	return map[string]any{
		"ok":                        true,
		"project":                   project,
		"public_number":             publicNumber,
		"base_revision":             revision,
		"base_image":                tag,
		"base_image_id":             imageID,
		"workspace_container":       workspace,
		"created_at":                created,
		"secretValuesIncluded":      false,
		"environmentValuesIncluded": false,
	}, nil
}

// ensureBaseImage ports _cloudif_v143_ensure_base_image (5365). Build uses
// DockerOps.Build; the PHP version probe keeps the legacy one-shot
// `docker run --rm --entrypoint php ...` through hostcmd because DockerOps.Run
// only creates detached containers.
func (s *Server) ensureBaseImage(ctx context.Context, ops dockerops.DockerOps, php, node string, noCache bool) map[string]any {
	php = strings.ToLower(strings.TrimSpace(php))
	if php == "" {
		php = "latest"
	}
	tag := fmt.Sprintf("cloudif/runtime-apache-php%s-node%s:v2", php, node)
	if php != "latest" && !noCache {
		if _, err := ops.InspectImage(ctx, tag); err == nil {
			return map[string]any{
				"ok": true, "image": tag, "created": false, "resolved_php_version": php,
			}
		}
	}
	root := filepath.Join(s.baseStateDir, "runtime-bases", fmt.Sprintf("php%s-node%s", php, node))
	if err := s.writeBaseFiles(root, php, node); err != nil {
		return map[string]any{
			"ok": false, "image": tag, "created": false, "returncode": -1,
			"detail": clipTailRunes(redactError(err), 1600),
		}
	}
	if _, err := ops.Build(ctx, dockerops.BuildSpec{
		Tag: tag, ContextDir: root, Pull: php == "latest", NoCache: noCache,
	}); err != nil {
		code := -1
		detail := redactError(err)
		var ce *dockerops.CommandError
		if errors.As(err, &ce) {
			code = ce.ExitCode
			if ce.Detail != "" {
				detail = ce.Detail
			}
		}
		return map[string]any{
			"ok": false, "image": tag, "created": false, "returncode": code,
			"detail": clipTailRunes(detail, 1600),
		}
	}
	res := s.hostRun(ctx, "docker", []string{"run", "--rm", "--entrypoint", "php", tag, "-r", "echo PHP_VERSION;"}, "", 30*time.Second)
	version := strings.TrimSpace(res.Stdout)
	if !rePHPResolvedVersion.MatchString(version) {
		detail := strings.TrimSpace(res.Stderr)
		if detail == "" {
			detail = strings.TrimSpace(res.Stdout)
		}
		return map[string]any{
			"ok": false, "image": tag, "created": true, "returncode": res.ExitCode,
			"error": "php_version_resolution_failed", "detail": clipTailRunes(detail, 800),
		}
	}
	return map[string]any{
		"ok": true, "image": tag, "created": true, "returncode": 0,
		"resolved_php_version": version, "detail": "",
	}
}

func (s *Server) writeBaseFiles(root, php, node string) error {
	if fi, err := os.Lstat(root); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("base runtime root is a symlink")
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return err
	}
	phpFrom := "php:apache"
	if php != "latest" {
		phpFrom = fmt.Sprintf("php:%s-apache", php)
	}
	dockerfile := strings.ReplaceAll(baseDockerfileTemplate, "{{PHP_FROM}}", phpFrom)
	dockerfile = strings.ReplaceAll(dockerfile, "{{NODE_ARG}}", node)
	files := []struct {
		name    string
		content string
		mode    os.FileMode
	}{
		{"Dockerfile", dockerfile, 0o644},
		{"apache-vhost.conf", baseApacheVhost, 0o644},
		{"supervisor.conf", baseSupervisorConf, 0o644},
		{"node-runner.sh", baseNodeRunner, 0o755},
		{"health.php", baseHealthPHP, 0o644},
	}
	for _, file := range files {
		path := filepath.Join(root, file.name)
		if err := os.WriteFile(path, []byte(file.content), file.mode); err != nil {
			return err
		}
		_ = os.Chmod(path, file.mode)
	}
	return nil
}
