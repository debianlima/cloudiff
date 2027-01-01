package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Environment validation and runtime.env writers ported from the effective
// v143/v144 handlers in cloudif-komodo-agent.py:
//
//	_cloudif_validate_publication_environment   (5488)
//	_cloudif_publication_environment_path       (5505)
//	_cloudif_write_publication_environment      (5512)
//	_cloudif_stage_env_root / _stage_write_environment (4025/4031)
//	_cloudif_v144_runtime_env_replace           (6341)
//
// Secret values only ever go to files created with mode 0600 inside 0700
// directories; no helper returns or logs a value.

var (
	rePublicationEnvName = regexp.MustCompile(`^[A-Z_][A-Z0-9_]{0,127}$`)
	reStageEnvName       = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	reHomologationStack  = regexp.MustCompile(`^cloudif-p\d+-d\d+$`)
	reSha256Digest       = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
)

// Publication environment validation error codes (ValueError in legacy).
const (
	errInvalidEnvironmentVariables   = "invalid_environment_variables"
	errInvalidEnvironmentVariable    = "invalid_environment_variable_name"
	errInvalidEnvironmentValue       = "invalid_environment_variable_value"
	errEnvironmentVariablesTooLarge  = "environment_variables_too_large"
	errInvalidStageEnvironmentName   = "invalid_environment_name"
	errRuntimeEnvironmentPathMissing = "runtime_environment_path_missing"
)

// pyStringValue approximates Python str(value) for JSON-decoded scalars.
func pyStringValue(v any) string {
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
		return strconv.FormatFloat(t, 'g', -1, 64)
	case int:
		return strconv.Itoa(t)
	case int64:
		return strconv.FormatInt(t, 10)
	default:
		return fmt.Sprintf("%v", t)
	}
}

// pyStringValueEmptyNil is Python str(value) with the deploy validator's
// `if value is None: value=”` rule applied first.
func pyStringValueEmptyNil(v any) string {
	if v == nil {
		return ""
	}
	return pyStringValue(v)
}

// validatePublicationEnvironment ports _cloudif_validate_publication_environment.
// A nil/empty input yields an empty map. Error return is the legacy ValueError
// code, never a value.
func validatePublicationEnvironment(raw any) (map[string]string, string) {
	out := map[string]string{}
	if raw == nil {
		return out, ""
	}
	values, ok := raw.(map[string]any)
	if !ok {
		if m, ok := raw.(map[string]string); ok {
			values = make(map[string]any, len(m))
			for k, v := range m {
				values[k] = v
			}
		} else {
			return nil, errInvalidEnvironmentVariables
		}
	}
	if len(values) == 0 {
		return out, ""
	}
	if len(values) > 256 {
		return nil, errInvalidEnvironmentVariables
	}
	total := 0
	for key, value := range values {
		name := strings.ToUpper(strings.TrimSpace(key))
		if !rePublicationEnvName.MatchString(name) {
			return nil, errInvalidEnvironmentVariable
		}
		switch value.(type) {
		case map[string]any, []any:
			return nil, errInvalidEnvironmentValue
		}
		str := pyStringValueEmptyNil(value)
		if strings.ContainsAny(str, "\x00\n\r") || len(str) > 16384 {
			return nil, errInvalidEnvironmentValue
		}
		total += len(name) + len(str)
		if total > 262144 {
			return nil, errEnvironmentVariablesTooLarge
		}
		out[name] = str
	}
	return out, ""
}

// stageEnvironmentValues converts a JSON object for _cloudif_stage_write_environment.
// Non-object input yields an empty map (legacy `isinstance(dict)` guard).
func stageEnvironmentValues(raw any) map[string]string {
	out := map[string]string{}
	values, ok := raw.(map[string]any)
	if !ok {
		return out
	}
	for key, value := range values {
		out[key] = pyStringValue(value)
	}
	return out
}

// validateStageEnvironmentNames enforces the stage writer's regexp before any
// directory or file is touched.
func validateStageEnvironmentNames(values map[string]string) error {
	for name := range values {
		if !reStageEnvName.MatchString(name) {
			return errors.New(errInvalidStageEnvironmentName)
		}
	}
	return nil
}

// jsonQuotePython mirrors json.dumps(str(value), ensure_ascii=False): compact,
// no HTML escaping, no surrounding whitespace.
func jsonQuotePython(value string) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(value); err != nil {
		return `""`
	}
	return strings.TrimSuffix(buf.String(), "\n")
}

func encodeRuntimeEnv(values map[string]string) string {
	names := make([]string, 0, len(values))
	for name := range values {
		names = append(names, name)
	}
	sort.Strings(names)
	lines := make([]string, 0, len(names))
	for _, name := range names {
		lines = append(lines, name+"="+jsonQuotePython(values[name]))
	}
	if len(lines) == 0 {
		return ""
	}
	return strings.Join(lines, "\n") + "\n"
}

func ensurePrivateDir(path string) error {
	if err := os.MkdirAll(path, 0o700); err != nil {
		return err
	}
	_ = os.Chmod(path, 0o700)
	return nil
}

func writePrivateFileAtomic(dir, tmpName, finalName, content string) (string, error) {
	if err := ensurePrivateDir(dir); err != nil {
		return "", err
	}
	tmp := filepath.Join(dir, tmpName)
	target := filepath.Join(dir, finalName)
	if err := os.WriteFile(tmp, []byte(content), 0o600); err != nil {
		return "", err
	}
	_ = os.Chmod(tmp, 0o600)
	if err := os.Rename(tmp, target); err != nil {
		_ = os.Remove(tmp)
		return "", err
	}
	_ = os.Chmod(target, 0o600)
	return target, nil
}

// stageEnvRoot is _cloudif_stage_env_root:
// <root>/p<public_number>/<stage><number>.
func stageEnvRoot(root string, publicNumber int, stage string, number int) string {
	return filepath.Join(root, fmt.Sprintf("p%d", publicNumber), fmt.Sprintf("%s%d", stage, number))
}

// writeStageEnvironment ports _cloudif_stage_write_environment.
func writeStageEnvironment(root string, publicNumber int, stage string, number int, values map[string]string) (string, error) {
	if err := validateStageEnvironmentNames(values); err != nil {
		return "", err
	}
	dir := stageEnvRoot(root, publicNumber, stage, number)
	return writePrivateFileAtomic(dir, ".runtime.env.tmp", "runtime.env", encodeRuntimeEnv(values))
}

// publicationEnvironmentPath ports _cloudif_publication_environment_path: it
// creates the 0700 directory chain and returns the runtime.env path without
// touching an existing file.
func publicationEnvironmentPath(root string, publicNumber, deployNumber int) (string, error) {
	if err := ensurePrivateDir(root); err != nil {
		return "", err
	}
	projectDir := filepath.Join(root, fmt.Sprintf("p%d", publicNumber))
	if err := ensurePrivateDir(projectDir); err != nil {
		return "", err
	}
	deployDir := filepath.Join(projectDir, fmt.Sprintf("d%d", deployNumber))
	if err := ensurePrivateDir(deployDir); err != nil {
		return "", err
	}
	return filepath.Join(deployDir, "runtime.env"), nil
}

// writePublicationEnvironment ports _cloudif_write_publication_environment:
// <root>/p<public_number>/d<deploy_number>/runtime.env.
func writePublicationEnvironment(root string, publicNumber, deployNumber int, values map[string]string) (string, error) {
	target, err := publicationEnvironmentPath(root, publicNumber, deployNumber)
	if err != nil {
		return "", err
	}
	return writePrivateFileAtomic(filepath.Dir(target), ".runtime.env.tmp", "runtime.env", encodeRuntimeEnv(values))
}

// runtimeEnvReplace ports _cloudif_v144_runtime_env_replace: replace the
// stack's runtime-config/runtime.env atomically from the staged source file.
func runtimeEnvReplace(stackRoot, stackName, sourcePath string) (string, error) {
	if !reHomologationStack.MatchString(stackName) {
		return "", errors.New("invalid_homologation_stack_name")
	}
	stackDir := filepath.Join(stackRoot, stackName)
	runtimeDir := filepath.Join(stackDir, "runtime-config")
	target := filepath.Join(runtimeDir, "runtime.env")
	dirInfo, err := os.Stat(runtimeDir)
	if err != nil || !dirInfo.IsDir() {
		return "", errors.New(errRuntimeEnvironmentPathMissing)
	}
	srcInfo, err := os.Stat(sourcePath)
	if err != nil || !srcInfo.Mode().IsRegular() {
		return "", errors.New(errRuntimeEnvironmentPathMissing)
	}
	content, err := os.ReadFile(sourcePath)
	if err != nil {
		return "", err
	}
	tmp := filepath.Join(runtimeDir, ".runtime.env.promote.tmp")
	if err := os.WriteFile(tmp, content, 0o600); err != nil {
		return "", err
	}
	_ = os.Chmod(tmp, 0o600)
	if err := os.Rename(tmp, target); err != nil {
		_ = os.Remove(tmp)
		return "", err
	}
	_ = os.Chmod(target, 0o600)
	return target, nil
}

// safeSnapshotPath joins a git relative path under root, rejecting traversal.
func safeSnapshotPath(root, rel string) (string, bool) {
	rel = strings.TrimPrefix(rel, "/")
	if rel == "" || strings.Contains(rel, "\x00") {
		return "", false
	}
	clean := filepath.Clean(filepath.FromSlash(rel))
	if clean == "." || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) || filepath.IsAbs(clean) {
		return "", false
	}
	joined := filepath.Join(root, clean)
	relCheck, err := filepath.Rel(root, joined)
	if err != nil || relCheck == ".." || strings.HasPrefix(relCheck, ".."+string(filepath.Separator)) {
		return "", false
	}
	return joined, true
}
