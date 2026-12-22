package artifact

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// buildStatic runs the classic static-v1 pipeline (POST /v1/artifacts and
// POST /v1/build profile=static-v1).
func (e *Engine) buildStatic(ctx context.Context, payload map[string]any) (map[string]any, error) {
	return e.buildStaticPipeline(ctx, payload, false)
}

// buildClassicV2 runs profile=classic-static-v2: the site tree comes from the
// Forja archive (`site/`) instead of the hardcoded SITES map.
func (e *Engine) buildClassicV2(ctx context.Context, payload map[string]any) (map[string]any, error) {
	return e.buildStaticPipeline(ctx, payload, true)
}

func (e *Engine) buildStaticPipeline(ctx context.Context, payload map[string]any, archiveMode bool) (map[string]any, error) {
	slug := strings.TrimSpace(textValue(payload["project_slug"]))
	buildID := strings.TrimSpace(textValue(payload["build_id"]))
	if archiveMode {
		if !slugRe.MatchString(slug) {
			return nil, valueError("project_not_allowed")
		}
		ref := strings.TrimSpace(textValue(payload["ref"]))
		archiveSHA := strings.ToLower(strings.TrimSpace(textValue(payload["archive_sha256"])))
		if !refRe.MatchString(ref) || strings.Contains(ref, "..") || !shaRe.MatchString(archiveSHA) {
			return nil, valueError("invalid_archive_source")
		}
	} else if _, allowed := e.opts.Sites[slug]; !allowed {
		return nil, valueError("project_not_allowed")
	}
	if !uuidRe.MatchString(buildID) {
		return nil, valueError("invalid_build_id")
	}

	release, err := e.acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	unlock := e.lockBuild(buildID)
	defer unlock()

	if record, found, err := e.store.Get(ctx, buildID); err != nil {
		return nil, err
	} else if found && record.Status == "succeeded" && len(record.Result) > 0 {
		var previous map[string]any
		if err := json.Unmarshal(record.Result, &previous); err == nil {
			previous["idempotent"] = true
			return previous, nil
		}
	}
	startedAt := e.now()
	if err := e.store.Reserve(ctx, buildID, slug, startedAt); err != nil {
		return nil, err
	}
	e.metrics.BuildStarted()
	defer e.metrics.BuildFinished()

	logs := []string{}
	fail := func(cause error) (map[string]any, error) {
		failure := map[string]any{"ok": false, "error": "artifact_pipeline_failed", "secrets_exposed": false}
		logText := sanitize(strings.Join(logs, "") + "\n" + errorName(cause))
		_ = e.store.Finish(ctx, buildID, "failed", failure, logText, e.now())
		e.metrics.ObserveBuild("failed", e.now().Sub(startedAt).Seconds())
		return nil, cause
	}

	outDir := filepath.Join(e.opts.ArtifactRoot, slug, buildID)
	contextDir := filepath.Join(outDir, "context")
	if err := os.MkdirAll(filepath.Join(contextDir, "site"), 0o755); err != nil {
		return fail(err)
	}
	if err := os.RemoveAll(filepath.Join(contextDir, "site")); err != nil {
		return fail(err)
	}
	if err := os.MkdirAll(filepath.Join(contextDir, "site"), 0o755); err != nil {
		return fail(err)
	}
	sourceMode := "static-map"
	archiveSHA := ""
	if archiveMode {
		ref := strings.TrimSpace(textValue(payload["ref"]))
		expectedSHA := strings.ToLower(strings.TrimSpace(textValue(payload["archive_sha256"])))
		raw, err := e.fetcher.Fetch(ctx, slug, ref, expectedSHA)
		if err != nil {
			return fail(err)
		}
		extracted := filepath.Join(outDir, "source")
		if err := os.RemoveAll(extracted); err != nil {
			return fail(err)
		}
		if _, err := safeExtract(raw, extracted); err != nil {
			return fail(err)
		}
		site := filepath.Join(extracted, "site")
		info, err := os.Stat(site)
		if err != nil || !info.IsDir() {
			return fail(valueError("static_site_missing"))
		}
		if err := copyTree(site, filepath.Join(contextDir, "site")); err != nil {
			return fail(err)
		}
		_ = os.RemoveAll(extracted)
		sourceMode = "forja-archive"
		archiveSHA = sha256Hex(raw)
	} else {
		if err := copyTree(e.opts.Sites[slug], filepath.Join(contextDir, "site")); err != nil {
			return fail(err)
		}
	}
	if err := os.WriteFile(filepath.Join(contextDir, "nginx.conf"), []byte(NginxConfig), 0o644); err != nil {
		return fail(err)
	}
	dockerfile := "FROM " + BaseImage + "\nCOPY --chown=65532:65532 site/ /usr/share/nginx/html/\nCOPY --chown=65532:65532 nginx.conf /etc/nginx/nginx.conf\nEXPOSE 8080\n"
	if err := os.WriteFile(filepath.Join(contextDir, "Dockerfile"), []byte(dockerfile), 0o644); err != nil {
		return fail(err)
	}

	tag := e.opts.TagPrefix + "/" + slug + ":build-" + buildID[:12]
	if _, err := e.runLogged(ctx, []string{"docker", "build", "--pull=false", "--network=none", "-t", tag, contextDir}, defaultCommandTimeout, &logs); err != nil {
		return fail(err)
	}
	inspectResult, err := e.runLogged(ctx, []string{"docker", "image", "inspect", tag, "--format", "{{.Id}}"}, defaultShortTimeout, &logs)
	if err != nil {
		return fail(err)
	}
	imageID := strings.TrimSpace(string(inspectResult.Stdout))
	proofName := "cloudiff-artifact-proof-" + buildID[:8]
	_, _ = e.runner.Run(ctx, []string{"docker", "rm", "-f", proofName}, defaultShortTimeout)
	if _, err := e.runLogged(ctx, []string{
		"docker", "run", "-d", "--name", proofName, "--network", "none", "--read-only",
		"--user", "65532:65532", "--tmpfs", "/tmp:rw,noexec,nosuid,size=16m,mode=1777",
		"--memory", "128m", "--pids-limit", "128", "--cap-drop", "ALL",
		"--security-opt", "no-new-privileges", tag,
	}, 120*time.Second, &logs); err != nil {
		return fail(err)
	}
	e.sleep(2 * time.Second)
	runningResult, err := e.runLogged(ctx, []string{"docker", "inspect", "-f", "{{.State.Running}}", proofName}, defaultShortTimeout, &logs)
	if err != nil {
		return fail(err)
	}
	running := strings.TrimSpace(string(runningResult.Stdout)) == "true"
	if _, err := e.runLogged(ctx, []string{"docker", "rm", "-f", proofName}, defaultShortTimeout, &logs); err != nil {
		return fail(err)
	}
	if !running {
		return fail(proofFailure{})
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return fail(err)
	}
	if _, err := e.runLogged(ctx, []string{
		"docker", "run", "--rm", "--network", "none", "--read-only",
		"--tmpfs", "/tmp:rw,noexec,nosuid,size=256m,mode=1777",
		"--tmpfs", "/.cache:rw,noexec,nosuid,size=64m,mode=1777",
		"--cap-drop", "ALL", "--security-opt", "no-new-privileges",
		"--memory", "768m", "--pids-limit", "256",
		"-e", "SYFT_CHECK_FOR_APP_UPDATE=false",
		"-v", "/var/run/docker.sock:/var/run/docker.sock:ro",
		"-v", outDir + ":/out", e.opts.SyftImage, tag, "-o", "cyclonedx-json=/out/sbom.cdx.json",
	}, defaultCommandTimeout, &logs); err != nil {
		return fail(err)
	}
	if _, err := e.runLogged(ctx, []string{
		"docker", "run", "--rm", "--network", "none",
		"--tmpfs", "/tmp:rw,noexec,nosuid,size=256m,mode=1777",
		"--cap-drop", "ALL", "--security-opt", "no-new-privileges",
		"--memory", "1g", "--pids-limit", "256",
		"-v", "/var/run/docker.sock:/var/run/docker.sock:ro",
		"-v", e.opts.TrivyCache + ":/root/.cache/trivy",
		"-v", outDir + ":/out", e.opts.TrivyImage, "image", "--skip-db-update",
		"--format", "json", "--output", "/out/trivy.json", tag,
	}, defaultCommandTimeout, &logs); err != nil {
		return fail(err)
	}

	sbomRaw, err := os.ReadFile(filepath.Join(outDir, "sbom.cdx.json"))
	if err != nil {
		return fail(err)
	}
	scanRaw, err := os.ReadFile(filepath.Join(outDir, "trivy.json"))
	if err != nil {
		return fail(err)
	}
	var sbom map[string]any
	if err := decodeJSONBytes(sbomRaw, &sbom); err != nil {
		return fail(err)
	}
	var scan map[string]any
	if err := decodeJSONBytes(scanRaw, &scan); err != nil {
		return fail(err)
	}
	counts := scannerCounts(scan)
	blocked := counts["HIGH"]+counts["CRITICAL"] > 0
	result := map[string]any{
		"ok":                !blocked,
		"build_id":          buildID,
		"project_slug":      slug,
		"artifact_tag":      tag,
		"artifact_image_id": imageID,
		"base_image":        BaseImage,
		"sbom_ready":        true,
		"sbom_format":       textValue(sbom["bomFormat"]),
		"sbom_spec_version": sbom["specVersion"],
		"sbom_components":   arrayLength(sbom["components"]),
		"sbom_sha256":       sha256Hex(sbomRaw),
		"scanner_ready":     true,
		"scanner_policy":    "block HIGH/CRITICAL",
		"scanner_counts":    countsJSON(counts),
		"scanner_sha256":    sha256Hex(scanRaw),
		"scanner_blocked":   blocked,
		"runtime_proof":     runtimeProof(),
		"production_ready":  !blocked,
		"secrets_exposed":   false,
		"idempotent":        false,
	}
	if archiveMode {
		result["ref"] = strings.TrimSpace(textValue(payload["ref"]))
		result["archive_sha256"] = archiveSHA
		result["source_mode"] = sourceMode
	}
	status := "succeeded"
	if blocked {
		status = "blocked"
	}
	if err := e.store.Finish(ctx, buildID, status, result, sanitize(strings.Join(logs, "")), e.now()); err != nil {
		return fail(err)
	}
	e.metrics.ObserveBuild(status, e.now().Sub(startedAt).Seconds())
	e.logger.Info("artifact built", "build_id", buildID, "project", slug, "status", status, "blocked", blocked)
	return result, nil
}

// runLogged executes a command and appends its sanitized output to the build
// log, exactly like the Python run() helper.
func (e *Engine) runLogged(ctx context.Context, argv []string, timeout time.Duration, logs *[]string) (Result, error) {
	result, err := e.runner.Run(ctx, argv, timeout)
	preview := argv
	if len(preview) > 4 {
		preview = preview[:4]
	}
	entry := "$ " + strings.Join(preview, " ") + " ...\n" + sanitize(string(result.Stdout)) + sanitize(string(result.Stderr))
	*logs = append(*logs, entry)
	if err != nil || result.ExitCode != 0 {
		return result, &commandFailure{cause: err}
	}
	return result, nil
}

func runtimeProof() map[string]any {
	return map[string]any{
		"user":            "65532:65532",
		"read_only":       true,
		"cap_drop":        []any{"ALL"},
		"published_ports": []any{},
		"listen_port":     8080,
	}
}

func decodeJSONBytes(raw []byte, target any) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	return decoder.Decode(target)
}

func arrayLength(value any) int {
	items, ok := arrValue(value)
	if !ok {
		return 0
	}
	return len(items)
}

func scannerCounts(scan map[string]any) map[string]int {
	counts := map[string]int{}
	results, _ := arrValue(scan["Results"])
	for _, rawResult := range results {
		result, ok := objValue(rawResult)
		if !ok {
			continue
		}
		vulnerabilities, _ := arrValue(result["Vulnerabilities"])
		for _, rawVulnerability := range vulnerabilities {
			vulnerability, ok := objValue(rawVulnerability)
			if !ok {
				continue
			}
			severity := strings.ToUpper(textValue(vulnerability["Severity"]))
			if severity == "" {
				severity = "UNKNOWN"
			}
			counts[severity]++
		}
	}
	return counts
}

func countsJSON(counts map[string]int) map[string]any {
	out := make(map[string]any, len(counts))
	for severity, count := range counts {
		out[severity] = count
	}
	return out
}
