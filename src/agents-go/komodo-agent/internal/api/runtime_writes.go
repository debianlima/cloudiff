package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"cloudiff.local/agents/komodo-agent/internal/dockerops"
	"cloudiff.local/agents/komodo-agent/internal/hostcmd"
	"cloudiff.local/agents/komodo-agent/internal/komodo"
	"cloudiff.local/agents/komodo-agent/internal/state"
)

// Shared helpers for the base/preview write routes ported from the effective
// Python definitions (`_cloudif_project_base_*` 5418/5453 and
// `cloudif_preview_request` 6169 + `_cloudif_preview_create` 6142).
//
// Docker writes go through `dockerops.DockerOps` (allowlisted argv, no shell);
// git/probes go through `hostcmd` with fixed argv and bounded timeouts; state
// goes through the sql/0003 surface (`state.ProjectRuntimeStore`).

var (
	reSHA256ImageID      = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
	rePHPResolvedVersion = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)
	reTerminalUnsafe     = regexp.MustCompile(`[^a-zA-Z0-9_.-]+`)
	rePersistentName     = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)
)

var (
	errInvalidEnvironmentName              = errors.New("invalid_environment_name")
	errPreviewRuntimeManifestInvalid       = errors.New("preview_runtime_manifest_invalid")
	errPreviewPersistentStorageInvalid     = errors.New("preview_persistent_storage_invalid")
	errPreviewPersistentStorageRootInvalid = errors.New("preview_persistent_storage_root_invalid")
	errPreviewPersistentStoragePathInvalid = errors.New("preview_persistent_storage_path_invalid")
)

func (s *Server) dockerPolicy() (dockerops.Policy, error) {
	return dockerops.CompilePolicy(dockerops.PolicySpec{
		ContainerNames: []string{`cloudif-[A-Za-z0-9][A-Za-z0-9_.-]*`},
		ImageRepos:     []string{`cloudif/[a-z0-9][a-z0-9._-]*`, `cloudif-[a-z0-9][a-z0-9._-]*`},
		Networks:       []string{`cloudif[-_][A-Za-z0-9_.-]+`},
		BuildRoots:     []string{s.stackRoot, filepath.Join(s.baseStateDir, "runtime-bases")},
		HostPathRoots:  []string{s.stackRoot, s.stageRuntimeRoot, s.previewDataRoot},
	})
}

// dockerOpsClient returns the injected DockerOps or builds the allowlisted
// host-backed implementation from the current server configuration/runner.
func (s *Server) dockerOpsClient() dockerops.DockerOps {
	if s.dockerOps != nil {
		return s.dockerOps
	}
	policy, err := s.dockerPolicy()
	if err != nil {
		return nil
	}
	runner := s.host
	if runner == nil {
		runner = hostcmd.Exec{}
	}
	timeouts := dockerops.DefaultTimeouts()
	timeouts.Build = 2400 * time.Second
	timeouts.Stop = 60 * time.Second
	ops, err := dockerops.NewHost(dockerops.HostOptions{
		Runner: runner, Policy: policy, Logger: s.log, Timeouts: timeouts,
	})
	if err != nil {
		return nil
	}
	return ops
}

func (s *Server) requireStore() *lookupFailure {
	if s.store == nil {
		return &lookupFailure{Status: http.StatusServiceUnavailable, Code: "state_unavailable", Extra: map[string]any{"mode": "none"}}
	}
	return nil
}

func (s *Server) stateFailure(err error) *lookupFailure {
	if err == nil {
		err = state.ErrUnsupported
	}
	return &lookupFailure{
		Status: http.StatusServiceUnavailable,
		Code:   "state_unavailable",
		Extra: map[string]any{
			"mode":   s.storeMode(),
			"class":  state.Classify(err),
			"detail": redactError(err),
		},
	}
}

func dockerOpsFailure(s *Server) *lookupFailure {
	return &lookupFailure{
		Status: http.StatusServiceUnavailable,
		Code:   "docker_ops_unavailable",
		Extra:  map[string]any{"mode": s.storeMode()},
	}
}

func legacyActor(actor, fallback string) string {
	if actor == "" {
		return fallback
	}
	return actor
}

type legacyRuntimeSettings struct {
	Layout          string
	RuntimeTemplate string
	Node            string
	PHP             string
}

// runtimeSettings ports _cloudif_v143_runtime_settings (5270): reads the
// PROJECT_STATE snapshot and falls back to the legacy defaults.
func (s *Server) runtimeSettings(project string) legacyRuntimeSettings {
	project = state.NormalizeProject(project)
	stateObj := map[string]any{}
	if s.projectStateDir != "" {
		if raw, err := os.ReadFile(filepath.Join(s.projectStateDir, project+".json")); err == nil {
			_ = json.Unmarshal(raw, &stateObj)
		}
	}
	runtime, _ := stateObj["runtime"].(map[string]any)
	if runtime == nil {
		runtime = map[string]any{}
	}
	template := ""
	if pyTruthy(runtime["runtime_template"]) {
		template = strVal(runtime["runtime_template"])
	} else if pyTruthy(stateObj["runtime_template"]) {
		template = strVal(stateObj["runtime_template"])
	}
	template = strings.ToLower(strings.TrimSpace(template))
	if template == "" {
		template = "node22"
	}
	switch template {
	case "node20", "node22", "node24":
	default:
		template = "node22"
	}
	php := ""
	if pyTruthy(runtime["php_version"]) {
		php = strVal(runtime["php_version"])
	} else if pyTruthy(stateObj["php_version"]) {
		php = strVal(stateObj["php_version"])
	}
	php = strings.ToLower(strings.TrimSpace(php))
	if php == "" {
		php = "latest"
	}
	switch php {
	case "latest", "8.2", "8.3", "8.4", "8.5":
	default:
		php = "latest"
	}
	node := strings.TrimPrefix(template, "node")
	return legacyRuntimeSettings{Layout: "managed-root-v1", RuntimeTemplate: template, Node: node, PHP: php}
}

func validateStageEnvironment(values map[string]any) error {
	for name := range values {
		if !reStageEnvName.MatchString(name) {
			return errInvalidEnvironmentName
		}
	}
	return nil
}

// stageEnvRoot ports _cloudif_stage_env_root (4025).
func (s *Server) stageEnvRoot(publicNumber int, stage string, number int) (string, error) {
	root := filepath.Join(s.stageRuntimeRoot, fmt.Sprintf("p%d", publicNumber), fmt.Sprintf("%s%d", stage, number))
	if err := os.MkdirAll(root, 0o700); err != nil {
		return "", err
	}
	_ = os.Chmod(root, 0o700)
	if fi, err := os.Stat(root); err != nil || !fi.IsDir() {
		return "", fmt.Errorf("stage environment root is not a directory")
	}
	return root, nil
}

// stageWriteEnvironment ports _cloudif_stage_write_environment (4031). Values
// are JSON-encoded per line, so newlines/quotes cannot inject env entries.
func (s *Server) stageWriteEnvironment(publicNumber int, stage string, number int, values map[string]any) (string, error) {
	root, err := s.stageEnvRoot(publicNumber, stage, number)
	if err != nil {
		return "", err
	}
	names := make([]string, 0, len(values))
	for name := range values {
		if !reStageEnvName.MatchString(name) {
			return "", errInvalidEnvironmentName
		}
		names = append(names, name)
	}
	sort.Strings(names)
	lines := make([]string, 0, len(names))
	for _, name := range names {
		lines = append(lines, name+"="+jsonQuote(pythonStr(values[name])))
	}
	content := strings.Join(lines, "\n")
	if len(lines) > 0 {
		content += "\n"
	}
	path := filepath.Join(root, "runtime.env")
	tmp := filepath.Join(root, ".runtime.env.tmp")
	if err := os.WriteFile(tmp, []byte(content), 0o600); err != nil {
		return "", err
	}
	_ = os.Chmod(tmp, 0o600)
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return "", err
	}
	_ = os.Chmod(path, 0o600)
	return path, nil
}

func pythonStr(v any) string {
	switch t := v.(type) {
	case nil:
		return "None"
	case string:
		return t
	case bool:
		if t {
			return "True"
		}
		return "False"
	case json.Number:
		return t.String()
	case float64:
		return fmt.Sprintf("%v", t)
	default:
		return fmt.Sprintf("%v", t)
	}
}

func jsonQuote(s string) string {
	var buf strings.Builder
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(s)
	return strings.TrimSuffix(buf.String(), "\n")
}

func compactJSON(v any) string {
	var buf strings.Builder
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	return strings.TrimSuffix(buf.String(), "\n")
}

func stringSlice(v any) []string {
	switch t := v.(type) {
	case []string:
		return append([]string{}, t...)
	case []any:
		out := make([]string, 0, len(t))
		for _, raw := range t {
			if s := strVal(raw); s != "" {
				out = append(out, s)
			}
		}
		return out
	default:
		return []string{}
	}
}

// inspectImageConfig ports _cloudif_image_config (4040) on top of DockerOps.
// Only Id, Entrypoint and Cmd are read; environment values are never exposed.
func (s *Server) inspectImageConfig(ctx context.Context, ops dockerops.DockerOps, image string) map[string]any {
	img, err := ops.InspectImage(ctx, strings.TrimSpace(image))
	if err != nil {
		if errors.Is(err, dockerops.ErrNotFound) {
			return map[string]any{"ok": false, "error": "image_not_found"}
		}
		return map[string]any{"ok": false, "error": "image_inspect_invalid"}
	}
	entry := make([]string, 0, len(img.Config.Entrypoint))
	for _, value := range img.Config.Entrypoint {
		if value != "" {
			entry = append(entry, value)
		}
	}
	cmd := make([]string, 0, len(img.Config.Cmd))
	for _, value := range img.Config.Cmd {
		if value != "" {
			cmd = append(cmd, value)
		}
	}
	startup := make([]string, 0, len(entry)+len(cmd))
	startup = append(startup, entry...)
	startup = append(startup, cmd...)
	imageID := strings.TrimSpace(img.ID)
	ok := len(startup) > 0 && reSHA256ImageID.MatchString(imageID)
	return map[string]any{
		"ok": ok, "image_id": imageID, "entrypoint": entry, "cmd": cmd, "startup": startup,
	}
}

// ensureContainerTerminal ports _cloudif_ensure_container_terminal (3583).
// serverIDFor ports _cloudif_v143_server_id (4207): integration.server_id first,
// then Komodo ListServers preferring the server named "Local".
func (s *Server) serverIDFor(ctx context.Context, project string) (string, *lookupFailure) {
	if s.store != nil {
		integration, fail := s.integrationFor(ctx, project)
		if fail != nil {
			return "", fail
		}
		if sid := normalizeResourceID(integration.ServerID); sid != "" {
			return sid, nil
		}
	}
	listed := s.komodoCall(ctx, komodo.Read, "ListServers", map[string]any{})
	var preferred map[string]any
	for _, raw := range listItems(listed.Data) {
		item, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if strVal(item["name"]) == "Local" {
			preferred = item
			break
		}
		if preferred == nil {
			preferred = item
		}
	}
	if preferred == nil {
		return "", nil
	}
	return normalizeResourceID(oidFromMap(preferred)), nil
}

func dockerErrorDetail(err error, limit int) string {
	if err == nil {
		return ""
	}
	var ce *dockerops.CommandError
	if errors.As(err, &ce) {
		if ce.Detail != "" {
			return clipTailRunes(ce.Detail, limit)
		}
		return clipTailRunes(ce.Error(), limit)
	}
	return clipTailRunes(redactError(err), limit)
}

func legacyTimeout(value, fallback time.Duration) time.Duration {
	if value <= 0 {
		return fallback
	}
	return value
}
