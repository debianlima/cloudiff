package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"cloudiff.local/agents/komodo-agent/internal/dockerops"
	"cloudiff.local/agents/komodo-agent/internal/state"
)

// Base runtime helpers ported from the effective v143/v144 handlers:
// _cloudif_v143_runtime_settings, _cloudif_v143_base_files,
// _cloudif_v143_ensure_base_image, _cloudif_project_base_status,
// _cloudif_project_base_ensure and _cloudif_project_base_snapshot.

type runtimeSettings struct {
	Layout          string
	RuntimeTemplate string
	Node            string
	PHP             string
}

func (r runtimeSettings) mapValue() map[string]any {
	return map[string]any{
		"layout":           r.Layout,
		"runtime_template": r.RuntimeTemplate,
		"node":             r.Node,
		"php":              r.PHP,
	}
}

// v143RuntimeSettings ports _cloudif_v143_runtime_settings: the project's
// PROJECT_STATE/<slug>.json may pin runtime_template/php_version.
func (s *Server) v143RuntimeSettings(project string) runtimeSettings {
	stateDoc := map[string]any{}
	if raw, err := os.ReadFile(filepath.Join(s.projectStateDir, project+".json")); err == nil {
		_ = json.Unmarshal(raw, &stateDoc)
	}
	runtime := mapField(stateDoc, "runtime")
	pickStr := func(a, b, def string) string {
		for _, v := range []string{a, b} {
			if strings.TrimSpace(v) != "" {
				return strings.TrimSpace(v)
			}
		}
		return def
	}
	template := strings.ToLower(pickStr(strVal(runtime["runtime_template"]), strVal(stateDoc["runtime_template"]), "node22"))
	php := strings.ToLower(pickStr(strVal(runtime["php_version"]), strVal(stateDoc["php_version"]), "latest"))
	switch template {
	case "node20", "node22", "node24":
	default:
		template = "node22"
	}
	switch php {
	case "latest", "8.2", "8.3", "8.4", "8.5":
	default:
		php = "latest"
	}
	return runtimeSettings{
		Layout:          "managed-root-v1",
		RuntimeTemplate: template,
		Node:            strings.TrimPrefix(template, "node"),
		PHP:             php,
	}
}

var rePHPVersion = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)

// v143BaseFiles returns the shared runtime base build context files.
func v143BaseFiles(php, node string) map[string]string {
	phpFrom := "php:apache"
	if php != "latest" {
		phpFrom = "php:" + php + "-apache"
	}
	apache := `<VirtualHost *:80>
  DocumentRoot /var/www/html
  DirectoryIndex index.php index.html
  <Directory /var/www/html>
    AllowOverride All
    Options FollowSymLinks
    Require all granted
  </Directory>
  Alias /.cloudif-health /opt/cloudif/health.php
  <Location /.cloudif-health>
    Require all granted
  </Location>
  ProxyPreserveHost On
  ProxyPass /api/ http://127.0.0.1:3000/
  ProxyPassReverse /api/ http://127.0.0.1:3000/
  SetEnvIf X-Forwarded-Proto https HTTPS=on
  ErrorLog ${APACHE_LOG_DIR}/error.log
  CustomLog ${APACHE_LOG_DIR}/access.log combined
</VirtualHost>
`
	supervisor := `[supervisord]
nodaemon=true
user=root

[program:apache]
command=/usr/sbin/apache2ctl -D FOREGROUND
autostart=true
autorestart=true
priority=10
stdout_logfile=/dev/fd/1
stdout_logfile_maxbytes=0
stderr_logfile=/dev/fd/2
stderr_logfile_maxbytes=0

[program:node]
command=/usr/local/bin/cloudif-node-runner
autostart=true
autorestart=true
startsecs=2
priority=20
stdout_logfile=/dev/fd/1
stdout_logfile_maxbytes=0
stderr_logfile=/dev/fd/2
stderr_logfile_maxbytes=0
`
	runner := `#!/bin/sh
set -eu
cd /var/www/html
if [ -f api/server.js ]; then
  cd api
  export HOST=127.0.0.1 PORT=3000 NODE_ENV=${NODE_ENV:-production}
  exec node server.js
fi
exec sh -c 'while :; do sleep 3600; done'
`
	dockerfile := fmt.Sprintf(`FROM %s
ARG NODE_MAJOR=%s
RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates curl gnupg supervisor libpq-dev libpng-dev libjpeg62-turbo-dev libfreetype6-dev libzip-dev libicu-dev default-mysql-client postgresql-client unzip git \
 && curl -fsSL https://deb.nodesource.com/setup_${NODE_MAJOR}.x | bash - \
 && apt-get install -y --no-install-recommends nodejs \
 && docker-php-ext-configure gd --with-freetype --with-jpeg \
 && docker-php-ext-install -j"$(nproc)" pdo pdo_mysql mysqli pdo_pgsql pgsql gd intl zip \
 && (php -m | grep -Fqx 'Zend OPcache' || docker-php-ext-install -j"$(nproc)" opcache) \
 && a2enmod rewrite headers proxy proxy_http expires \
 && rm -rf /var/lib/apt/lists/*
COPY apache-vhost.conf /etc/apache2/sites-available/000-default.conf
COPY supervisor.conf /etc/supervisor/conf.d/cloudif.conf
COPY node-runner.sh /usr/local/bin/cloudif-node-runner
COPY health.php /opt/cloudif/health.php
RUN chmod 0755 /usr/local/bin/cloudif-node-runner
EXPOSE 80
CMD ["/usr/bin/supervisord","-n","-c","/etc/supervisor/supervisord.conf"]
`, phpFrom, node)
	health := `<?php header('Content-Type: application/json'); echo json_encode(['ok'=>true,'php'=>PHP_VERSION]);`
	return map[string]string{
		"Dockerfile":        dockerfile,
		"apache-vhost.conf": apache,
		"supervisor.conf":   supervisor,
		"node-runner.sh":    runner,
		"health.php":        health,
	}
}

// v143EnsureBaseImage ports _cloudif_v143_ensure_base_image.
func (s *Server) v143EnsureBaseImage(ctx context.Context, ops dockerops.DockerOps, php, node string, noCache bool) map[string]any {
	php = strings.ToLower(strings.TrimSpace(php))
	if php == "" {
		php = "latest"
	}
	tag := fmt.Sprintf("cloudif/runtime-apache-php%s-node%s:v2", php, node)
	if php != "latest" && !noCache {
		if _, err := ops.InspectImage(ctx, tag); err == nil {
			return map[string]any{"ok": true, "image": tag, "created": false, "resolved_php_version": php}
		}
	}
	root := filepath.Join(s.baseStateDir, "runtime-bases", fmt.Sprintf("php%s-node%s", php, node))
	if err := os.MkdirAll(root, 0o755); err != nil {
		return map[string]any{"ok": false, "image": tag, "created": false, "detail": clipRunes(err.Error(), 1600)}
	}
	for name, content := range v143BaseFiles(php, node) {
		path := filepath.Join(root, name)
		mode := os.FileMode(0o644)
		if name == "node-runner.sh" {
			mode = 0o755
		}
		if err := os.WriteFile(path, []byte(content), mode); err != nil {
			return map[string]any{"ok": false, "image": tag, "created": false, "detail": clipRunes(err.Error(), 1600)}
		}
		_ = os.Chmod(path, mode)
	}
	buildID, err := ops.Build(ctx, dockerops.BuildSpec{
		Tag: tag, ContextDir: root, Pull: php == "latest", NoCache: noCache,
	})
	if err != nil {
		return map[string]any{
			"ok": false, "image": tag, "created": false,
			"detail": clipRunes(opsErrorDetail(err, 1600), 1600),
		}
	}
	_ = buildID
	probe := s.hostRun(ctx, "docker", []string{"run", "--rm", "--entrypoint", "php", tag, "-r", "echo PHP_VERSION;"}, "", 30*time.Second)
	resolved := strings.TrimSpace(probe.Stdout)
	if !probe.OK() || !rePHPVersion.MatchString(resolved) {
		return map[string]any{
			"ok": false, "image": tag, "created": true, "returncode": probe.ExitCode,
			"error": "php_version_resolution_failed", "detail": clipTailRunes(probe.DetailTail(800), 800),
		}
	}
	return map[string]any{
		"ok": true, "image": tag, "created": true, "returncode": 0, "resolved_php_version": resolved,
	}
}

// projectBaseStatusOps ports _cloudif_project_base_status using DockerOps.
func (s *Server) projectBaseStatusOps(ctx context.Context, ops dockerops.DockerOps, project string, publicNumber int) map[string]any {
	workspace := fmt.Sprintf("cloudif-p%d-base-editor", publicNumber)
	statusName := "missing"
	sourceImage := ""
	present := false
	if insp, err := ops.InspectContainer(ctx, workspace); err == nil {
		present = true
		statusName = insp.State.Status
		sourceImage = insp.Config.Image
	}
	var row state.ProjectBaseState
	if s.store != nil {
		if got, err := s.store.GetProjectBaseState(ctx, project); err == nil {
			row = got
		}
	}
	return map[string]any{
		"ok": true, "project": project, "public_number": publicNumber,
		"workspace_container": workspace, "workspace_status": statusName,
		"workspace_present": present, "workspace_image": sourceImage,
		"base_revision": row.CurrentRevision, "base_image": row.CurrentImage,
		"base_image_id": row.CurrentImageID, "runtime_template": row.RuntimeTemplate,
		"php_version": row.PHPVersion, "updated_at": row.UpdatedAt,
		"secretValuesIncluded": false, "environmentValuesIncluded": false,
	}
}

// projectBaseEnsure ports _cloudif_project_base_ensure.
func (s *Server) projectBaseEnsureWithOps(ctx context.Context, ops dockerops.DockerOps, project string, publicNumber int, actor string) map[string]any {
	runtime := s.v143RuntimeSettings(project)
	shared := s.v143EnsureBaseImage(ctx, ops, runtime.PHP, runtime.Node, false)
	if shared["ok"] != true {
		return map[string]any{"ok": false, "error": "runtime_base_build_failed"}
	}
	workspace := fmt.Sprintf("cloudif-p%d-base-editor", publicNumber)
	created := false
	if _, err := ops.InspectContainer(ctx, workspace); err != nil {
		res, runErr := ops.Run(ctx, dockerops.RunSpec{
			Name: workspace, Image: strVal(shared["image"]), RestartPolicy: dockerops.RestartUnlessStopped,
			Labels: map[string]string{
				"cloudif.project":       project,
				"cloudif.role":          "base-editor",
				"cloudif.public-number": itoa(publicNumber),
			},
		})
		if runErr != nil {
			return map[string]any{"ok": false, "error": "base_workspace_create_failed", "detail": clipRunes(opsErrorDetail(runErr, 800), 800)}
		}
		_ = res
		created = true
	} else {
		_ = ops.Start(ctx, workspace)
	}
	if s.store == nil {
		return map[string]any{"ok": false, "error": "state_unavailable"}
	}
	row, err := s.store.GetProjectBaseState(ctx, project)
	if errors.Is(err, state.ErrNotFound) {
		observedPHP := strVal(shared["resolved_php_version"])
		if observedPHP == "" {
			observedPHP = runtime.PHP
		}
		inserted, _, insertErr := s.store.EnsureProjectBaseState(ctx, state.ProjectBaseState{
			Project: project, PublicNumber: publicNumber, WorkspaceContainer: workspace,
			RuntimeTemplate: runtime.RuntimeTemplate, PHPVersion: observedPHP,
			UpdatedAt: state.Now(), UpdatedBy: clipRunes(actor, 128),
		})
		if insertErr != nil {
			return stateErrorResult(s, insertErr)
		}
		row = inserted
	} else if err != nil {
		return stateErrorResult(s, err)
	}
	_ = row
	serverID := ""
	if integration, fail := s.integrationFor(ctx, project); fail == nil {
		serverID = normalizeResourceID(integration.ServerID)
	}
	if serverID == "" {
		serverID = s.resolveDeployServerID(ctx, project)
	}
	if serverID == "" {
		return map[string]any{"ok": false, "error": "base_workspace_server_missing"}
	}
	terminal := s.ensureContainerTerminal(ctx, serverID, workspace)
	if terminal["ok"] != true {
		return map[string]any{"ok": false, "error": "base_workspace_terminal_failed"}
	}
	status := s.projectBaseStatusOps(ctx, ops, project, publicNumber)
	status["created"] = created
	status["shared_base"] = shared["image"]
	status["php_requested"] = runtime.PHP
	phpResolved := strVal(shared["resolved_php_version"])
	if phpResolved == "" {
		phpResolved = strVal(status["php_version"])
	}
	status["php_resolved_version"] = phpResolved
	status["server_id"] = serverID
	status["terminal"] = terminal["terminal"]
	status["terminal_created"] = pyTruthy(terminal["created"])
	return status
}

// projectBaseSnapshot ports _cloudif_project_base_snapshot.
func (s *Server) projectBaseSnapshotWithOps(ctx context.Context, ops dockerops.DockerOps, project string, publicNumber int, actor string) map[string]any {
	ensured := s.projectBaseEnsureWithOps(ctx, ops, project, publicNumber, actor)
	if ensured["ok"] != true {
		return ensured
	}
	workspace := strVal(ensured["workspace_container"])
	var row state.ProjectBaseState
	if s.store != nil {
		got, err := s.store.GetProjectBaseState(ctx, project)
		if err == nil {
			row = got
		} else if !errors.Is(err, state.ErrNotFound) {
			return stateErrorResult(s, err)
		}
	}
	revision := row.CurrentRevision + 1
	tag := fmt.Sprintf("cloudif/project-%d:base-r%d", publicNumber, revision)
	imageID, err := ops.Commit(ctx, dockerops.CommitSpec{Container: workspace, Image: tag})
	if err != nil {
		return map[string]any{"ok": false, "error": "base_snapshot_failed", "detail": clipRunes(opsErrorDetail(err, 800), 800)}
	}
	if !reSha256Digest.MatchString(imageID) {
		return map[string]any{"ok": false, "error": "base_snapshot_digest_missing"}
	}
	runtime := s.v143RuntimeSettings(project)
	created := state.Now()
	actor = clipRunes(actor, 128)
	observedPHP := row.PHPVersion
	if observedPHP == "" {
		observedPHP = runtime.PHP
	}
	rev := state.ProjectBaseRevision{
		Project: project, Revision: revision, Image: tag, ImageID: imageID,
		RuntimeTemplate: runtime.RuntimeTemplate, PHPVersion: observedPHP,
		CreatedAt: created, CreatedBy: actor,
	}
	st := state.ProjectBaseState{
		Project: project, PublicNumber: publicNumber, WorkspaceContainer: workspace,
		CurrentRevision: revision, CurrentImage: tag, CurrentImageID: imageID,
		RuntimeTemplate: runtime.RuntimeTemplate, PHPVersion: observedPHP,
		UpdatedAt: created, UpdatedBy: actor,
	}
	if err := s.store.SaveProjectBaseSnapshot(ctx, rev, st); err != nil {
		return stateErrorResult(s, err)
	}
	return map[string]any{
		"ok": true, "project": project, "public_number": publicNumber,
		"base_revision": revision, "base_image": tag, "base_image_id": imageID,
		"workspace_container": workspace, "created_at": created,
		"secretValuesIncluded": false, "environmentValuesIncluded": false,
	}
}

// baseSnapshotPublicFailure filters a failed projectBaseSnapshot result for
// the publication_deploy 422 envelope: `detail` is intentionally dropped.
func baseSnapshotPublicFailure(base map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range base {
		if k == "detail" {
			continue
		}
		out[k] = v
	}
	return out
}
