package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"cloudiff.local/agents/komodo-agent/internal/dockerops"
	"cloudiff.local/agents/komodo-agent/internal/komodo"
	"cloudiff.local/agents/komodo-agent/internal/state"
)

// handlePublicationDeploy ports the effective v144 cloudif_publication_deploy
// (cloudif-komodo-agent.py:5614). It materializes an immutable deploy snapshot
// from a Git commit, freezes base + environment identity in the snapshot, builds
// the derived publication image through DockerOps, stages the Komodo stack
// config (compose + runtime.env atomic replace), deploys via Komodo, waits for
// container health on the exact expected image and records publication_runtimes.

type gitFile struct {
	Src string
	Dst string
}

const publicationEnvLoaderJS = `'use strict';
const fs=require('fs');
const {spawn}=require('child_process');
const env={...process.env};
const file='/run/cloudif/runtime.env';
try {
  if (fs.existsSync(file)) {
    for (const raw of fs.readFileSync(file,'utf8').split(/\r?\n/)) {
      if (!raw) continue;
      const pos=raw.indexOf('=');
      if (pos<=0) throw new Error('invalid_runtime_environment_line');
      const name=raw.slice(0,pos);
      if (!/^[A-Za-z_][A-Za-z0-9_]*$/.test(name)) throw new Error('invalid_runtime_environment_name');
      const value=JSON.parse(raw.slice(pos+1));
      env[name]=String(value);
    }
  }
} catch (_) {
  console.error('CloudIFF: falha ao carregar configuração de runtime.');
  process.exit(78);
}
const argv=process.argv.slice(2);
if (!argv.length) { console.error('CloudIFF: comando base ausente.'); process.exit(127); }
const child=spawn(argv[0],argv.slice(1),{stdio:'inherit',env});
for (const signal of ['SIGTERM','SIGINT','SIGHUP','SIGQUIT']) process.on(signal,()=>{try{child.kill(signal)}catch(_){}});
child.on('error',()=>process.exit(127));
child.on('exit',(code)=>process.exit(Number.isInteger(code)?code:1));
`

func firstTruthyPayload(payload map[string]any, keys ...string) string {
	for _, key := range keys {
		if v, ok := payload[key]; ok && pyTruthy(v) {
			return strVal(v)
		}
	}
	return ""
}

func payloadActor(payload map[string]any, def string) string {
	if v, ok := payload["actor"]; ok && pyTruthy(v) {
		return strVal(v)
	}
	return def
}

func pyIntOrZeroStrict(v any) (int, bool) {
	if !pyTruthy(v) {
		return 0, true
	}
	return pyIntStrict(v)
}

func payloadTimeoutSeconds(payload map[string]any, keys ...string) int {
	for _, key := range keys {
		if v, ok := payload[key]; ok && pyTruthy(v) {
			if n, ok := pyIntStrict(v); ok {
				return n
			}
		}
	}
	return 300
}

func jsonIntValue(v any) int {
	n, _ := pyIntOrZeroStrict(v)
	return n
}

func stringListValue(v any) []string {
	out := []string{}
	switch t := v.(type) {
	case []any:
		for _, raw := range t {
			out = append(out, strVal(raw))
		}
	case []string:
		out = append(out, t...)
	}
	return out
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

func dirExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

func jsonCompactNoEscape(v any) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return "[]"
	}
	return strings.TrimSuffix(buf.String(), "\n")
}

func sleepContext(ctx context.Context, d time.Duration) {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
}

func lastN(items []any, n int) []any {
	if len(items) <= n {
		return items
	}
	return items[len(items)-n:]
}

func (s *Server) handlePublicationDeploy(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	payload, ok := s.readPublicationPayload(w, r)
	if !ok {
		return
	}
	project := state.NormalizeProject(firstTruthyPayload(payload, "project", "project_slug", "slug"))
	num, okNum := pyIntStrict(payload["public_number"])
	dep, okDep := pyIntStrict(payload["deploy_number"])
	if !okNum || !okDep {
		writeJSON(w, http.StatusBadRequest, errorEnvelope("invalid_numbers", nil))
		return
	}
	if project == "" || num < 1 || dep < 1 {
		writeJSON(w, http.StatusBadRequest, errorEnvelope("invalid_payload", nil))
		return
	}
	if !s.runtimeStateReady(w) {
		return
	}
	ops, err := s.publicationDockerOps()
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, errorEnvelope("docker_unavailable", map[string]any{"detail": clipRunes(err.Error(), 300)}))
		return
	}
	baseDir := filepath.Join(s.stackRoot, "cloudif-"+project)
	checkout, storeErr := s.v143EnsureCheckout(ctx, project, baseDir)
	if storeErr != nil {
		writeJSON(w, http.StatusServiceUnavailable, storeErrorBody(s, storeErr))
		return
	}
	if checkout["ok"] != true {
		writeJSON(w, http.StatusUnprocessableEntity, checkout)
		return
	}
	_ = s.hostRun(ctx, "git", []string{"-C", baseDir, "fetch", "--quiet", "origin", "main"}, "", 90*time.Second)
	requested := strings.TrimSpace(strVal(payload["commit"]))
	commit := ""
	for _, candidate := range []string{requested, "origin/main", "HEAD"} {
		if candidate == "" {
			continue
		}
		res := s.hostRun(ctx, "git", []string{"-C", baseDir, "rev-parse", "--verify", candidate + "^{commit}"}, "", 30*time.Second)
		if res.OK() {
			commit = strings.TrimSpace(res.Stdout)
			break
		}
	}
	if len(commit) != 40 {
		writeJSON(w, http.StatusUnprocessableEntity, errorEnvelope("valid_git_commit_not_found", nil))
		return
	}
	runtime := s.v143RuntimeSettings(project)
	php, node := runtime.PHP, runtime.Node
	files, sourceKind := s.v143GitFiles(ctx, baseDir, commit)
	snap := filepath.Join(s.publicationRoot, fmt.Sprintf("p%d", num), fmt.Sprintf("d%d", dep))
	marker := filepath.Join(snap, ".cloudif-commit")
	snapshotFile := filepath.Join(snap, ".cloudif-runtime-snapshot.json")

	runtimes, err := s.store.ListPublicationRuntimes(ctx, project)
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, storeErrorBody(s, err))
		return
	}
	runtimeImmutable := false
	for _, rt := range runtimes {
		if rt.DeployNumber == dep {
			runtimeImmutable = rt.Status == "ready" || rt.IsActive != 0
			break
		}
	}
	requestedBaseRev, okBR := pyIntOrZeroStrict(payload["base_revision"])
	requestedEnvRev, okER := pyIntOrZeroStrict(payload["environment_revision"])
	if !okBR || !okER {
		writeJSON(w, http.StatusBadRequest, errorEnvelope("invalid_snapshot_revision", nil))
		return
	}
	requestedBaseImageID := strings.TrimSpace(strVal(payload["base_image_id"]))
	requestedEnvDigest := strings.ToLower(strings.TrimSpace(strVal(payload["environment_digest"])))

	markerExists := fileExists(marker)
	markerCommit := ""
	if markerExists {
		raw, _ := os.ReadFile(marker)
		markerCommit = strings.TrimSpace(string(raw))
	}
	if markerExists && markerCommit != commit {
		if runtimeImmutable {
			writeJSON(w, http.StatusConflict, map[string]any{
				"ok": false, "error": "immutable_deploy_conflict",
				"existing_commit": markerCommit, "requested_commit": commit,
			})
			return
		}
		_ = os.RemoveAll(snap)
		markerExists = false
		markerCommit = ""
	}
	snapshotExists := fileExists(snapshotFile)
	_, hasEnvRevKey := payload["environment_revision"]
	_, hasEnvDigestKey := payload["environment_digest"]
	if markerExists && snapshotExists && (requestedBaseImageID != "" || hasEnvRevKey || hasEnvDigestKey) {
		existingSnapshot := map[string]any{}
		if raw, err := os.ReadFile(snapshotFile); err == nil {
			_ = json.Unmarshal(raw, &existingSnapshot)
		}
		mismatch := (requestedBaseImageID != "" && strVal(existingSnapshot["baseImageId"]) != requestedBaseImageID) ||
			(requestedBaseRev > 0 && jsonIntValue(existingSnapshot["baseRevision"]) != requestedBaseRev) ||
			(hasEnvRevKey && jsonIntValue(existingSnapshot["environmentRevision"]) != requestedEnvRev) ||
			(hasEnvDigestKey && strings.ToLower(strVal(existingSnapshot["environmentDigest"])) != requestedEnvDigest)
		if mismatch {
			if runtimeImmutable {
				writeJSON(w, http.StatusConflict, map[string]any{
					"ok": false, "error": "immutable_runtime_snapshot_conflict",
					"message": "A versão já está pronta e não pode trocar a revisão da base ou do ambiente.",
				})
				return
			}
			_ = os.RemoveAll(snap)
			markerExists = false
			snapshotExists = false
		}
	}

	var (
		base          map[string]any
		envValues     = map[string]string{}
		envRev        int
		envDigest     string
		variableNames = []string{}
		snapshot      = map[string]any{}
	)
	if markerExists && snapshotExists {
		raw, err := os.ReadFile(snapshotFile)
		if err != nil {
			writeJSON(w, http.StatusUnprocessableEntity, errorEnvelope("runtime_snapshot_invalid", nil))
			return
		}
		if err := json.Unmarshal(raw, &snapshot); err != nil || snapshot == nil {
			writeJSON(w, http.StatusUnprocessableEntity, errorEnvelope("runtime_snapshot_invalid", nil))
			return
		}
		if strVal(snapshot["commit"]) != commit {
			writeJSON(w, http.StatusUnprocessableEntity, errorEnvelope("runtime_snapshot_invalid", nil))
			return
		}
		baseImageID := strVal(snapshot["baseImageId"])
		if !reSha256Digest.MatchString(baseImageID) {
			writeJSON(w, http.StatusUnprocessableEntity, errorEnvelope("runtime_snapshot_base_missing", nil))
			return
		}
		base = map[string]any{
			"ok": true, "image": strVal(snapshot["baseImage"]), "image_id": baseImageID,
			"base_revision": jsonIntValue(snapshot["baseRevision"]), "snapshot": true,
		}
		envRev = jsonIntValue(snapshot["environmentRevision"])
		envDigest = strVal(snapshot["environmentDigest"])
		variableNames = stringListValue(snapshot["variableNames"])
	} else {
		legacyExisting := markerExists && !snapshotExists
		envRaw := payload["environment_variables"]
		if !pyTruthy(envRaw) {
			envRaw = map[string]any{}
		}
		var envErr string
		envValues, envErr = validatePublicationEnvironment(envRaw)
		if envErr != "" {
			writeJSON(w, http.StatusUnprocessableEntity, errorEnvelope(envErr, nil))
			return
		}
		var ok1, ok2 bool
		envRev, ok1 = pyIntOrZeroStrict(payload["environment_revision"])
		baseRev, ok2 := pyIntOrZeroStrict(payload["base_revision"])
		if !ok1 || !ok2 {
			writeJSON(w, http.StatusBadRequest, errorEnvelope("invalid_snapshot_revision", nil))
			return
		}
		envDigest = strings.ToLower(strings.TrimSpace(strVal(payload["environment_digest"])))
		if envDigest != "" && !reHex64.MatchString(envDigest) {
			writeJSON(w, http.StatusBadRequest, errorEnvelope("invalid_environment_digest", nil))
			return
		}
		baseImageID := strings.TrimSpace(strVal(payload["base_image_id"]))
		baseImage := strings.TrimSpace(strVal(payload["base_image"]))
		if baseImageID != "" {
			actualBaseID := s.dockerImageIDHost(ctx, baseImageID, 30*time.Second)
			if subtle.ConstantTimeCompare([]byte(actualBaseID), []byte(baseImageID)) != 1 {
				writeJSON(w, http.StatusUnprocessableEntity, errorEnvelope("base_image_not_found", nil))
				return
			}
			if baseRev < 1 {
				writeJSON(w, http.StatusBadRequest, errorEnvelope("invalid_base_revision", nil))
				return
			}
			base = map[string]any{"ok": true, "image": baseImage, "image_id": baseImageID, "base_revision": baseRev, "snapshot": true}
		} else if legacyExisting {
			shared := s.v143EnsureBaseImage(ctx, ops, php, node, false)
			if shared["ok"] != true {
				writeJSON(w, http.StatusUnprocessableEntity, errorEnvelope("runtime_base_build_failed", nil))
				return
			}
			actualBaseID := s.dockerImageIDHost(ctx, strVal(shared["image"]), 30*time.Second)
			if !reSha256Digest.MatchString(actualBaseID) {
				writeJSON(w, http.StatusUnprocessableEntity, errorEnvelope("runtime_base_digest_missing", nil))
				return
			}
			baseImageID = actualBaseID
			baseImage = strVal(shared["image"])
			base = map[string]any{
				"ok": true, "image": baseImage, "image_id": baseImageID,
				"base_revision": 0, "snapshot": true, "legacy": true,
			}
		} else {
			snapBase := s.projectBaseSnapshotWithOps(ctx, ops, project, num, payloadActor(payload, "publication"))
			if snapBase["ok"] != true {
				if strVal(snapBase["error"]) == "state_unavailable" {
					writeJSON(w, http.StatusServiceUnavailable, snapBase)
					return
				}
				writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
					"ok": false, "error": "project_base_snapshot_failed", "base": baseSnapshotPublicFailure(snapBase),
				})
				return
			}
			baseImageID = strVal(snapBase["base_image_id"])
			baseRev = jsonIntValue(snapBase["base_revision"])
			baseImage = strVal(snapBase["base_image"])
			base = map[string]any{"ok": true, "image": baseImage, "image_id": baseImageID, "base_revision": baseRev, "snapshot": true}
		}
		if !fileExists(marker) {
			if _, err := os.Stat(snap); err == nil {
				_ = os.RemoveAll(snap)
			}
			sourceDir := filepath.Join(snap, "source")
			if err := os.MkdirAll(sourceDir, 0o755); err != nil {
				writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"ok": false, "error": "publication_source_snapshot_failed", "detail": clipRunes(err.Error(), 300)})
				return
			}
			for _, file := range files {
				target, ok := safeSnapshotPath(sourceDir, file.Dst)
				if !ok {
					continue
				}
				if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
					writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"ok": false, "error": "publication_source_snapshot_failed", "detail": clipRunes(err.Error(), 300)})
					return
				}
				if err := os.WriteFile(target, s.v143GitBlob(ctx, baseDir, commit, file.Src), 0o644); err != nil {
					writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"ok": false, "error": "publication_source_snapshot_failed", "detail": clipRunes(err.Error(), 300)})
					return
				}
			}
			if len(files) == 0 {
				_ = os.WriteFile(filepath.Join(sourceDir, "index.php"),
					[]byte("<?php echo '<h1>CloudIFF</h1><p>Projeto sem código publicado.</p>';"), 0o644)
			}
			_ = os.WriteFile(marker, []byte(commit+"\n"), 0o640)
			_ = os.Chmod(marker, 0o640)
			markerExists = true
		}
		if _, err := writePublicationEnvironment(s.publicationSecretsRoot, num, dep, envValues); err != nil {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
				"ok": false, "error": "publication_environment_write_failed", "detail": clipRunes(err.Error(), 300),
			})
			return
		}
		names := make([]string, 0, len(envValues))
		for name := range envValues {
			names = append(names, name)
		}
		sort.Strings(names)
		variableNames = names
		snapshot = map[string]any{
			"schemaVersion": 1, "project": project, "publicNumber": num, "deployNumber": dep,
			"commit": commit, "baseRevision": baseRev, "baseImage": baseImage,
			"baseImageId": strVal(base["image_id"]), "environmentRevision": envRev,
			"environmentDigest": envDigest, "variableNames": variableNames, "createdAt": state.Now(),
		}
		if raw, err := json.Marshal(snapshot); err == nil {
			_ = os.WriteFile(snapshotFile, append(raw, '\n'), 0o640)
			_ = os.Chmod(snapshotFile, 0o640)
		}
	}
	if !fileExists(marker) {
		writeJSON(w, http.StatusUnprocessableEntity, errorEnvelope("publication_source_snapshot_missing", nil))
		return
	}
	envPath, err := publicationEnvironmentPath(s.publicationSecretsRoot, num, dep)
	if err != nil {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
			"ok": false, "error": "publication_environment_write_failed", "detail": clipRunes(err.Error(), 300),
		})
		return
	}
	if !fileExists(envPath) {
		if _, err := writePublicationEnvironment(s.publicationSecretsRoot, num, dep, map[string]string{}); err != nil {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
				"ok": false, "error": "publication_environment_write_failed", "detail": clipRunes(err.Error(), 300),
			})
			return
		}
	}
	source := filepath.Join(snap, "source")
	baseReference := strings.TrimSpace(strVal(base["image"]))
	frozenBaseID := strings.TrimSpace(strVal(base["image_id"]))
	if baseReference == "" || !reSha256Digest.MatchString(frozenBaseID) {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
			"ok": false, "error": "publication_base_reference_invalid",
			"message":              "A revisão base congelada não possui referência local válida.",
			"secretValuesIncluded": false,
		})
		return
	}
	resolvedBaseID := s.dockerImageIDHost(ctx, baseReference, 30*time.Second)
	if subtle.ConstantTimeCompare([]byte(resolvedBaseID), []byte(frozenBaseID)) != 1 {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
			"ok": false, "error": "publication_base_identity_mismatch",
			"message":              "A imagem-base local não corresponde à revisão congelada da publicação.",
			"baseRevision":         baseRevisionValue(snapshot, base),
			"secretValuesIncluded": false,
		})
		return
	}
	startup := s.dockerImageStartupHost(ctx, baseReference, 30*time.Second)
	if len(startup) == 0 {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
			"ok": false, "error": "publication_base_startup_missing",
			"message":              "A imagem-base congelada não possui comando de inicialização.",
			"secretValuesIncluded": false,
		})
		return
	}
	if err := os.MkdirAll(snap, 0o755); err != nil {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"ok": false, "error": "publication_image_build_failed", "detail": clipRunes(err.Error(), 500), "secretValuesIncluded": false})
		return
	}
	_ = os.WriteFile(filepath.Join(snap, "cloudif-publication-env-loader.js"), []byte(publicationEnvLoaderJS), 0o644)
	_ = os.Chmod(filepath.Join(snap, "cloudif-publication-env-loader.js"), 0o644)
	startupJSON := jsonCompactNoEscape(startup)
	dockerfile := fmt.Sprintf(`FROM %s
COPY --chown=www-data:www-data source/ /var/www/html/
COPY cloudif-publication-env-loader.js /opt/cloudif/publication-env-loader.js
WORKDIR /var/www/html
RUN rm -f /run/apache2/apache2.pid /var/run/apache2/apache2.pid /run/supervisord.pid /var/run/supervisord.pid \
 && if [ -f api/package-lock.json ]; then cd api && npm ci --omit=dev; elif [ -f api/package.json ]; then cd api && npm install --omit=dev; fi \
 && chown -R www-data:www-data /var/www/html
ENTRYPOINT ["node","/opt/cloudif/publication-env-loader.js"]
CMD %s
`, baseReference, startupJSON)
	_ = os.WriteFile(filepath.Join(snap, "Dockerfile.runtime"), []byte(dockerfile), 0o644)
	image := fmt.Sprintf("cloudif/publication-p%d-d%d:php%s-node%s", num, dep, php, node)
	buildTimeout := payloadTimeoutSeconds(payload, "build_timeout", "timeout")
	buildCtx, cancelBuild := context.WithTimeout(ctx, time.Duration(buildTimeout)*time.Second)
	buildID, buildErr := ops.Build(buildCtx, dockerops.BuildSpec{
		Tag: image, ContextDir: snap, Dockerfile: "Dockerfile.runtime", Pull: false,
	})
	cancelBuild()
	if buildErr != nil {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
			"ok": false, "error": "publication_image_build_failed",
			"message":              "A imagem da publicação não pôde ser materializada a partir da base versionada.",
			"baseRevision":         baseRevisionValue(snapshot, base),
			"detail":               clipTailRunes(opsErrorDetail(buildErr, 4000), 4000),
			"secretValuesIncluded": false,
		})
		return
	}
	_ = buildID
	publicationImageID := ""
	if img, err := ops.InspectImage(ctx, image); err == nil {
		publicationImageID = img.ID
	}
	if !reSha256Digest.MatchString(publicationImageID) {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
			"ok": false, "error": "publication_image_digest_missing",
			"message":              "A imagem derivada da base foi criada sem digest verificável.",
			"secretValuesIncluded": false,
		})
		return
	}
	compose := fmt.Sprintf(`services:
  web:
    image: %s
    container_name: cloudif-p%d-d%d-web
    restart: unless-stopped
    volumes:
      - type: bind
        source: ./runtime-config
        target: /run/cloudif
        read_only: true
        bind:
          create_host_path: false
    healthcheck:
      test: ["CMD-SHELL", "curl -fsS http://127.0.0.1/.cloudif-health >/dev/null"]
      interval: 15s
      timeout: 5s
      retries: 12
      start_period: 30s
    networks: [cloudif-publications]
networks:
  cloudif-publications:
    external: true
`, image, num, dep)
	contentDigest, err := v143ContentDigest(source)
	if err != nil {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"ok": false, "error": "publication_source_snapshot_failed", "detail": clipRunes(err.Error(), 300)})
		return
	}
	_ = os.WriteFile(filepath.Join(snap, ".cloudif-content-sha256"), []byte(contentDigest+"\n"), 0o644)
	var republishedFrom any
	if prior := v143RepublishedFrom(snap, dep, contentDigest); prior != nil {
		republishedFrom = *prior
	}
	serverID := s.resolveDeployServerID(ctx, project)
	if serverID == "" {
		writeJSON(w, http.StatusUnprocessableEntity, errorEnvelope("server_id_missing", nil))
		return
	}
	name := fmt.Sprintf("cloudif-p%d-d%d", num, dep)
	stackDir := filepath.Join(s.stackRoot, name)
	if err := s.stageVersionRuntime(ctx, stackDir, source, snap, compose, num, dep); err != nil {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
			"ok": false, "error": "version_runtime_stage_failed", "detail": clipRunes(err.Error(), 500),
		})
		return
	}
	cfg := map[string]any{
		"server_id": serverID, "files_on_host": true, "run_build": false, "auto_pull": false,
		"file_contents": "", "file_paths": []any{"docker-compose.yml"}, "env_file_path": "",
		"project_name": strings.ReplaceAll(name, "-", "_"), "linked_repo": "", "repo": "",
		"branch": "", "commit": commit, "git_provider": "", "git_https": true,
		"run_directory": stackDir, "webhook_enabled": false, "reclone": false, "send_alerts": false,
	}
	stacksRes := s.komodoCall(ctx, komodo.Read, "ListStacks", map[string]any{})
	var existing map[string]any
	for _, raw := range listItems(stacksRes.Data) {
		item, _ := raw.(map[string]any)
		if item != nil && strVal(item["name"]) == name {
			existing = item
			break
		}
	}
	var stackID string
	created := false
	updateOK := false
	if existing != nil {
		stackID = oidFromMap(existing)
		up := s.komodoCall(ctx, komodo.Write, "UpdateStack", map[string]any{"id": stackID, "config": cfg})
		updateOK = up.OK
	} else {
		params := map[string]any{"name": name, "config": cfg}
		createRes := s.komodoCall(ctx, komodo.Write, "CreateStack", params)
		if !createRes.OK {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
				"ok": false, "error": "create_stack_failed",
				"create": v131Envelope(createRes, komodo.Write, "CreateStack", params),
			})
			return
		}
		if m, ok := decodeMap(createRes.Data); ok {
			stackID = oidFromMap(m)
		}
		created = true
		updateOK = true
		if stackID == "" {
			sleepContext(ctx, 2*time.Second)
			stacksRes = s.komodoCall(ctx, komodo.Read, "ListStacks", map[string]any{})
			for _, raw := range listItems(stacksRes.Data) {
				item, _ := raw.(map[string]any)
				if item != nil && strVal(item["name"]) == name {
					stackID = oidFromMap(item)
					break
				}
			}
		}
	}
	if stackID == "" {
		writeJSON(w, http.StatusUnprocessableEntity, errorEnvelope("stack_id_missing", nil))
		return
	}
	deployParams := map[string]any{"stack": stackID}
	deployRes := s.komodoCall(ctx, komodo.Execute, "DeployStack", deployParams)
	deployEnvelope := v131Envelope(deployRes, komodo.Execute, "DeployStack", deployParams)
	opid := ""
	if m, ok := decodeMap(deployRes.Data); ok {
		opid = oidFromMap(m)
	}
	container := name + "-web"
	timeout := payloadTimeoutSeconds(payload, "timeout")
	healthy, actualImage := s.waitDeployHealthy(ctx, ops, container, image, timeout)
	terminal := map[string]any{"ok": false, "error": "container_not_ready"}
	if healthy {
		terminal = s.ensureContainerTerminal(ctx, serverID, container)
	}
	ok = updateOK && deployRes.OK && healthy && terminal["ok"] == true
	failureCode, failureMessage := "", ""
	if !ok {
		switch {
		case !updateOK:
			failureCode = "publication_stack_update_failed"
			failureMessage = "A configuração da versão não pôde ser atualizada no Komodo."
		case !deployRes.OK:
			failureCode = "publication_stack_deploy_failed"
			failureMessage = "O Komodo recusou a inicialização da nova versão."
		case !healthy:
			failureCode = "publication_container_not_healthy"
			failureMessage = "A nova versão foi criada, mas o container não ficou saudável no tempo esperado."
		default:
			failureCode = "publication_terminal_unavailable"
			failureMessage = "A versão subiu, mas o terminal de diagnóstico não ficou disponível."
		}
	}
	status := "failed"
	if ok {
		status = "ready"
	}
	if s.store != nil {
		rt := state.PublicationRuntime{
			Project: project, PublicNumber: num, DeployNumber: dep,
			StackID: stackID, StackName: name, Container: container,
			Status: status, IsActive: 0, UpdatedAt: time.Now(),
		}
		if err := s.store.UpsertPublicationRuntime(ctx, rt); err != nil {
			writeJSON(w, http.StatusServiceUnavailable, storeErrorBody(s, err))
			return
		}
	}
	response := map[string]any{
		"ok": ok, "project": project, "public_number": num, "deploy_number": dep, "commit": commit,
		"stack_id": stackID, "stack_name": name, "container": container, "created": created,
		"deploy": deployEnvelope, "operation_id": opid, "operation_final": map[string]any{},
		"healthy": healthy, "terminal": terminal, "expected_image": image, "actual_image": actualImage,
		"publicationImageId": publicationImageID, "runtime": runtime.mapValue(), "runtime_base": base,
		"baseRevision":        baseRevisionValue(snapshot, base),
		"baseImageId":         baseImageIDValue(snapshot, base),
		"materialization":     "local_base_derived",
		"environmentRevision": envRev, "environmentDigest": envDigest,
		"variableNames": variableNames, "variableValuesReturned": false, "secretValuesIncluded": false,
		"content_digest": contentDigest, "source": "git_commit", "publication_source": sourceKind,
		"infrastructure_in_git": false, "republished": republishedFrom != nil, "republished_from": republishedFrom,
	}
	if failureCode != "" {
		response["error"] = failureCode
		response["message"] = failureMessage
	}
	code := http.StatusOK
	if !ok {
		code = http.StatusUnprocessableEntity
	}
	writeJSON(w, code, response)
}

func baseRevisionValue(snapshot, base map[string]any) int {
	if v := jsonIntValue(snapshot["baseRevision"]); v != 0 {
		return v
	}
	return jsonIntValue(base["base_revision"])
}

func baseImageIDValue(snapshot, base map[string]any) string {
	if v := strVal(snapshot["baseImageId"]); v != "" {
		return v
	}
	return strVal(base["image_id"])
}

// waitDeployHealthy ports the deploy polling loop: running|healthy on the exact
// expected image tag, polling every <=2s until the payload timeout.
func (s *Server) waitDeployHealthy(ctx context.Context, ops dockerops.DockerOps, container, image string, timeoutSeconds int) (bool, string) {
	deadline := time.Now().Add(time.Duration(timeoutSeconds) * time.Second)
	actual := ""
	healthy := false
	for time.Now().Before(deadline) {
		if insp, err := ops.InspectContainer(ctx, container); err == nil {
			status, health := containerStatusHealth(insp)
			actual = insp.Config.Image
			healthy = status == "running" && health == "healthy" && actual == image
		} else {
			actual = ""
			healthy = false
		}
		if healthy {
			break
		}
		rem := time.Until(deadline)
		if rem <= 0 {
			break
		}
		if rem > 2*time.Second {
			rem = 2 * time.Second
		}
		select {
		case <-ctx.Done():
			return healthy, actual
		case <-time.After(rem):
		}
	}
	return healthy, actual
}

// v143EnsureCheckout ports _cloudif_v143_ensure_checkout: reuse an existing
// clone or ask Komodo to CloneRepo/PullStack and wait for .git to appear.
func (s *Server) v143EnsureCheckout(ctx context.Context, project, baseDir string) (map[string]any, error) {
	if dirExists(filepath.Join(baseDir, ".git")) {
		return map[string]any{"ok": true, "created": false, "base_dir": baseDir}, nil
	}
	var integration state.Integration
	if s.store != nil {
		got, err := s.store.GetIntegration(ctx, project)
		switch {
		case err == nil:
			integration = got
		case errors.Is(err, state.ErrNotFound):
		default:
			return nil, err
		}
	}
	_, repoID, repoAttempts := s.v131Repo(ctx, integration.RepoID, project)
	_, stackID, stackAttempts := s.v131Stack(ctx, integration.StackID, project)
	actions := []any{}
	if repoID != "" {
		params := map[string]any{"repo": repoID}
		res := s.komodoCall(ctx, komodo.Execute, "CloneRepo", params)
		actions = append(actions, map[string]any{
			"operation": "CloneRepo", "result": v131Envelope(res, komodo.Execute, "CloneRepo", params),
		})
	}
	if stackID != "" {
		params := map[string]any{"stack": stackID}
		res := s.komodoCall(ctx, komodo.Execute, "PullStack", params)
		actions = append(actions, map[string]any{
			"operation": "PullStack", "result": v131Envelope(res, komodo.Execute, "PullStack", params),
		})
	}
	wait := s.deployCheckoutWait
	deadline := time.Now().Add(wait)
	for {
		if dirExists(filepath.Join(baseDir, ".git")) {
			return map[string]any{
				"ok": true, "created": true, "base_dir": baseDir,
				"repo_id": repoID, "stack_id": stackID, "actions": actions,
			}, nil
		}
		if wait <= 0 || !time.Now().Before(deadline) || ctx.Err() != nil {
			break
		}
		sleepContext(ctx, 3*time.Second)
	}
	return map[string]any{
		"ok": false, "error": "git_repository_missing_after_reconcile",
		"base_dir": baseDir, "repo_id": repoID, "stack_id": stackID,
		"repo_attempts": lastN(repoAttempts, 3), "stack_attempts": lastN(stackAttempts, 3), "actions": actions,
	}, nil
}

// v143GitFiles ports _cloudif_v143_git_files.
func (s *Server) v143GitFiles(ctx context.Context, baseDir, commit string) ([]gitFile, string) {
	res := s.hostRun(ctx, "git", []string{"-C", baseDir, "ls-tree", "-r", "--name-only", commit}, "", 60*time.Second)
	names := []string{}
	if res.OK() {
		for _, line := range strings.Split(res.Stdout, "\n") {
			if name := strings.TrimSpace(line); name != "" {
				names = append(names, name)
			}
		}
	}
	site := []gitFile{}
	for _, name := range names {
		if strings.HasPrefix(name, "site/") && len(name) > len("site/") {
			site = append(site, gitFile{Src: name, Dst: name[len("site/"):]})
		}
	}
	if len(site) > 0 {
		return site, "site"
	}
	blocked := map[string]bool{
		"README.md": true, "docker-compose.yml": true, "docker-compose.yaml": true,
		"compose.yml": true, "compose.yaml": true, "Dockerfile": true,
		"Dockerfile.runtime": true, "nginx.conf": true, ".env": true,
	}
	out := []gitFile{}
	for _, name := range names {
		if blocked[name] || strings.HasPrefix(name, ".cloudif/") || strings.HasPrefix(name, ".git") {
			continue
		}
		if strings.Contains(name, "/.git") || strings.HasPrefix(name, "../") || strings.Contains(name, "/..") {
			continue
		}
		out = append(out, gitFile{Src: name, Dst: name})
	}
	return out, "root"
}

func (s *Server) v143GitBlob(ctx context.Context, baseDir, commit, path string) []byte {
	res := s.hostRun(ctx, "git", []string{"-C", baseDir, "show", commit + ":" + path}, "", 60*time.Second)
	if !res.OK() {
		return []byte{}
	}
	return []byte(res.Stdout)
}

func v143ContentDigest(source string) (string, error) {
	type entry struct {
		rel  string
		path string
	}
	entries := []entry{}
	err := filepath.WalkDir(source, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(source, path)
		if err != nil {
			return err
		}
		entries = append(entries, entry{rel: filepath.ToSlash(rel), path: path})
		return nil
	})
	if err != nil {
		return "", err
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].rel < entries[j].rel })
	h := sha256.New()
	for _, item := range entries {
		content, err := os.ReadFile(item.path)
		if err != nil {
			return "", err
		}
		h.Write([]byte(item.rel))
		h.Write([]byte{0})
		h.Write(content)
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func v143RepublishedFrom(snap string, deployNumber int, digest string) *int {
	parent := filepath.Dir(snap)
	entries, err := os.ReadDir(parent)
	if err != nil {
		return nil
	}
	prior := []int{}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.HasPrefix(name, "d") {
			continue
		}
		n, err := strconv.Atoi(name[1:])
		if err != nil || n >= deployNumber {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(parent, name, ".cloudif-content-sha256"))
		if err == nil && strings.TrimSpace(string(raw)) == digest {
			prior = append(prior, n)
		}
	}
	if len(prior) == 0 {
		return nil
	}
	sort.Ints(prior)
	max := prior[len(prior)-1]
	return &max
}

// stageVersionRuntime ports the stack directory staging block of
// cloudif_publication_deploy (source tree, Dockerfile.runtime, atomic
// runtime-config/runtime.env and docker-compose.yml).
func (s *Server) stageVersionRuntime(ctx context.Context, stackDir, source, snap, compose string, publicNumber, deployNumber int) error {
	if err := os.MkdirAll(stackDir, 0o700); err != nil {
		return err
	}
	_ = os.Chmod(stackDir, 0o700)
	staged := filepath.Join(stackDir, "source")
	if _, err := os.Stat(staged); err == nil {
		if err := os.RemoveAll(staged); err != nil {
			return err
		}
	}
	if err := copyTree(source, staged); err != nil {
		return err
	}
	dockerfile, err := os.ReadFile(filepath.Join(snap, "Dockerfile.runtime"))
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(stackDir, "Dockerfile.runtime"), dockerfile, 0o644); err != nil {
		return err
	}
	sourceEnvPath := filepath.Join(s.publicationSecretsRoot, fmt.Sprintf("p%d", publicNumber), fmt.Sprintf("d%d", deployNumber), "runtime.env")
	sourceEnv, err := os.ReadFile(sourceEnvPath)
	if err != nil {
		return err
	}
	runtimeDir := filepath.Join(stackDir, "runtime-config")
	if err := os.MkdirAll(runtimeDir, 0o700); err != nil {
		return err
	}
	_ = os.Chmod(runtimeDir, 0o700)
	runtimeTmp := filepath.Join(runtimeDir, ".runtime.env.tmp")
	runtimePath := filepath.Join(runtimeDir, "runtime.env")
	if err := os.WriteFile(runtimeTmp, sourceEnv, 0o600); err != nil {
		return err
	}
	_ = os.Chmod(runtimeTmp, 0o600)
	if err := os.Rename(runtimeTmp, runtimePath); err != nil {
		_ = os.Remove(runtimeTmp)
		return err
	}
	_ = os.Chmod(runtimePath, 0o600)
	composeTmp := filepath.Join(stackDir, ".docker-compose.yml.tmp")
	composePath := filepath.Join(stackDir, "docker-compose.yml")
	if err := os.WriteFile(composeTmp, []byte(compose), 0o600); err != nil {
		return err
	}
	_ = os.Chmod(composeTmp, 0o600)
	if err := os.Rename(composeTmp, composePath); err != nil {
		_ = os.Remove(composeTmp)
		return err
	}
	_ = os.Chmod(composePath, 0o600)
	_ = ctx
	return nil
}

func copyTree(src, dst string) error {
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		in, err := os.Open(path)
		if err != nil {
			return err
		}
		defer in.Close()
		out, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
		if err != nil {
			return err
		}
		if _, err := io.Copy(out, in); err != nil {
			out.Close()
			return err
		}
		return out.Close()
	})
}
