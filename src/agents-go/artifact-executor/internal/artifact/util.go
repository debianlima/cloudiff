package artifact

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

const (
	// BaseImage is the immutable Chainguard nginx digest used by every static
	// artifact build. It is a frozen contract constant (see CONTRACT.md).
	BaseImage = "cgr.dev/chainguard/nginx@sha256:e4ff957080737c90a9ecfeaa40e3d19ea9d687e9cacda2f2a031c75ffcdd72b7"

	// StaticPolicyBase is the builder/runtime image reported by the service
	// runtime policy. The Python original defaults CLOUDIF_STATIC_BASE_IMAGE to
	// this digest, which differs from the classic pipeline BaseImage.
	StaticPolicyBase = "cgr.dev/chainguard/nginx@sha256:d36a7338ffc140bc1e3cd85e2eb9d3419cf8b03b848a2f26cc99db157f1f505d"

	// NginxConfig is copied verbatim into every static artifact context.
	NginxConfig = "worker_processes auto;\npid /tmp/nginx.pid;\nevents { worker_connections 1024; }\nhttp { include /etc/nginx/mime.types; default_type application/octet-stream; access_log off; error_log /dev/stderr warn; sendfile on; client_body_temp_path /tmp/client_temp; proxy_temp_path /tmp/proxy_temp; fastcgi_temp_path /tmp/fastcgi_temp; uwsgi_temp_path /tmp/uwsgi_temp; scgi_temp_path /tmp/scgi_temp; server { listen 8080; server_name _; root /usr/share/nginx/html; index index.html; location = /__cloudif_health { default_type application/json; return 200 '{\"ok\":true,\"service\":\"cloudif-static-artifact\"}'; } location / { try_files $uri $uri/ /index.html =404; } } }\n"

	maxLogChars = 20000
)

var (
	uuidRe        = regexp.MustCompile(`^[0-9a-f-]{36}$`)
	slugRe        = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
	serviceRe     = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)
	shaRe         = regexp.MustCompile(`^[a-f0-9]{64}$`)
	refRe         = regexp.MustCompile(`^[A-Za-z0-9._/-]{1,128}$`)
	jobRe         = regexp.MustCompile(`^(?:build|toolchain)_[a-f0-9]{24}$`)
	imageIDRe     = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
	pinnedImageRe = regexp.MustCompile(`@sha256:[a-f0-9]{64}$`)
	envNameRe     = regexp.MustCompile(`^[A-Z_][A-Z0-9_]{0,127}$`)
	secretRefRe   = regexp.MustCompile(`^[a-z][a-z0-9_.+:-]{1,31}://[^\s\x00]{3,240}$`)

	privatePathRe = regexp.MustCompile(`(?i)(?:^|/)(?:\.env(?:\..*)?|secrets?(?:\..*)?|credentials?(?:\..*)?|id_(?:rsa|ed25519)|.*\.(?:pem|key|p12|pfx|jks|keystore))$`)

	secretPatternRe = regexp.MustCompile(`(?i)(token|password|secret|authorization|api[_-]?key)\s*[:=]\s*\S+`)
	commandSecretRe = regexp.MustCompile(`(?i)(?:password|secret|token|api[_-]?key)=\S+|://[^/@:]+:[^/@]+@`)
)

// ignoredComponents are never copied into build contexts.
var ignoredComponents = map[string]struct{}{
	".git": {}, "node_modules": {}, "vendor": {}, "dist": {}, "build": {},
	"out": {}, ".next": {}, ".nuxt": {}, "coverage": {}, ".cache": {},
	"__pycache__": {}, ".venv": {}, "venv": {}, "tmp": {}, "logs": {}, "artifacts": {},
}

// metadataFiles are stripped from published static sites.
var metadataFiles = map[string]struct{}{
	"cloudiff.yaml": {}, "cloudiff.yml": {}, "Dockerfile": {},
	"docker-compose.yml": {}, "docker-compose.yaml": {},
	"compose.yml": {}, "compose.yaml": {},
}

// marshalJSON encodes compact JSON without HTML escaping, matching Python's
// json.dumps(separators=(',',':'), ensure_ascii=False).
func marshalJSON(value any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(value); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// canonicalJSON is the digest input: sorted keys, compact separators.
func canonicalJSON(value any) ([]byte, error) { return marshalJSON(value) }

func digestJSON(value any) (string, error) {
	raw, err := canonicalJSON(value)
	if err != nil {
		return "", err
	}
	return sha256Hex(raw), nil
}

func sha256Hex(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// textValue renders a JSON scalar the way Python's str() would for the values
// this agent accepts.
func textValue(value any) string {
	switch typed := value.(type) {
	case nil:
		return ""
	case string:
		return typed
	case json.Number:
		return typed.String()
	case float64:
		return strconv.FormatFloat(typed, 'f', -1, 64)
	case int:
		return strconv.Itoa(typed)
	case int64:
		return strconv.FormatInt(typed, 10)
	case bool:
		if typed {
			return "True"
		}
		return "False"
	default:
		return fmt.Sprint(typed)
	}
}

func objValue(value any) (map[string]any, bool) {
	typed, ok := value.(map[string]any)
	return typed, ok
}

func arrValue(value any) ([]any, bool) {
	typed, ok := value.([]any)
	return typed, ok
}

func boolValue(value any) bool {
	typed, _ := value.(bool)
	return typed
}

// intValue converts the JSON number/string shapes Python's int() accepts.
func intValue(value any) (int, bool) {
	switch typed := value.(type) {
	case json.Number:
		if i, err := typed.Int64(); err == nil {
			return int(i), true
		}
		if f, err := typed.Float64(); err == nil {
			return int(f), true
		}
	case float64:
		return int(typed), true
	case int:
		return typed, true
	case int64:
		return int(typed), true
	case string:
		if i, err := strconv.Atoi(strings.TrimSpace(typed)); err == nil {
			return i, true
		}
	}
	return 0, false
}

// optString renders an optional string as null or its value.
func optString(value *string) any {
	if value == nil {
		return nil
	}
	return *value
}

func strPtr(value string) *string { return &value }

// sanitize redacts secret-looking assignments and caps the text at 20k chars,
// mirroring the Python sanitize() helper.
func sanitize(text string) string {
	redacted := secretPatternRe.ReplaceAllString(text, "${1}=[redacted]")
	return truncateRunes(redacted, maxLogChars)
}

func truncateRunes(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	runes := []rune(text)
	if len(runes) <= limit {
		return text
	}
	return string(runes[:limit])
}

func isIgnoredComponent(name string) bool {
	_, found := ignoredComponents[name]
	return found
}

func isPrivatePath(rel string) bool { return privatePathRe.MatchString(rel) }

// safeRel validates a repository-relative path. Unlike the Python original it
// accepts "." (the original raised IndexError on it); every other rule is
// identical.
func safeRel(value any, field string, allowDot bool) (string, error) {
	text := strings.TrimSpace(textValue(value))
	text = strings.Trim(strings.ReplaceAll(text, "\\", "/"), "/")
	if text == "" && allowDot {
		return ".", nil
	}
	if text == "" || len(text) > 240 || strings.ContainsRune(text, 0) {
		return "", artifactError("invalid_path", "O caminho deve ser relativo e ter até 240 caracteres.", field, 422, nil)
	}
	cleaned := path.Clean(text)
	if cleaned == "." {
		if allowDot {
			return ".", nil
		}
		return "", artifactError("invalid_path", "O caminho deve ser relativo e ter até 240 caracteres.", field, 422, nil)
	}
	if path.IsAbs(cleaned) {
		return "", artifactError("unsafe_path", "O caminho não pode sair do repositório.", field, 422, nil)
	}
	parts := strings.Split(cleaned, "/")
	for _, part := range parts {
		if part == ".." {
			return "", artifactError("unsafe_path", "O caminho não pode sair do repositório.", field, 422, nil)
		}
	}
	if len(parts) == 0 || parts[0] == "" {
		return "", artifactError("unsafe_path", "O caminho não pode sair do repositório.", field, 422, nil)
	}
	if parts[0] == ".git" || isPrivatePath(text) {
		return "", artifactError("protected_path", "O caminho pertence a uma área protegida, privada ou gerada.", field, 422, nil)
	}
	for _, part := range parts[:len(parts)-1] {
		if isIgnoredComponent(part) {
			return "", artifactError("protected_path", "O caminho pertence a uma área protegida, privada ou gerada.", field, 422, nil)
		}
	}
	return strings.Join(parts, "/"), nil
}

// normalizeCommand validates argv arrays. Empty values become null.
func normalizeCommand(value any, field string) ([]string, error) {
	if value == nil {
		return nil, nil
	}
	if text, ok := value.(string); ok && text == "" {
		return nil, nil
	}
	raw, ok := arrValue(value)
	if !ok || len(raw) == 0 || len(raw) > 32 {
		return nil, artifactError("invalid_command", "Comandos de build devem ser arrays argv com até 32 itens.", field, 422, nil)
	}
	command := make([]string, 0, len(raw))
	for _, item := range raw {
		part, ok := item.(string)
		if !ok || part == "" || len(part) > 512 || strings.ContainsRune(part, 0) {
			return nil, artifactError("invalid_command", "O comando contém argumentos inválidos.", field, 422, nil)
		}
		command = append(command, part)
	}
	if commandSecretRe.MatchString(strings.Join(command, " ")) {
		return nil, artifactError("secret_value_not_allowed", "Comandos não podem conter valores secretos.", field, 422, nil)
	}
	return command, nil
}

// atomicWrite writes a file through a temporary sibling and a rename so that
// readers never observe a partial result.
func atomicWrite(filename string, data []byte, perm os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(filename), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(filename), "."+filepath.Base(filename)+".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, filename)
}

// copyFile copies one regular file, preserving the executable bit for scripts.
func copyFile(source, target string) error {
	info, err := os.Lstat(source)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("unsafe_source_entry")
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return err
	}
	in, err := os.Open(source)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, info.Mode().Perm())
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// copyTree copies a directory tree applying the Python `cp -a site/.` semantics
// used by the classic pipeline: symlinks are rejected, everything else copied.
func copyTree(source, target string) error {
	info, err := os.Stat(source)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("source_not_directory")
	}
	if err := os.MkdirAll(target, 0o755); err != nil {
		return err
	}
	return filepath.WalkDir(source, func(current string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(source, current)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		destination := filepath.Join(target, rel)
		if entry.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("unsafe_source_entry")
		}
		if entry.IsDir() {
			return os.MkdirAll(destination, 0o755)
		}
		return copyFile(current, destination)
	})
}
