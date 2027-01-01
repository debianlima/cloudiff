// Package config resolves the runtime configuration of the Go forja-agent.
//
// The legacy Python agent (components/runtime/current-apps/forja-agent-current)
// reads /etc/cloudif/forja-agent.env and then lets process environment
// variables with the prefixes FORJA_, FORGEJO_, KOMODO_ and CLOUDIF_ win. This
// package keeps that resolution order so an operator can switch binaries
// without touching the environment files.
package config

import (
	"bufio"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	// DefaultHost is the legacy bind address (FORJA_AGENT_HOST default).
	DefaultHost = "0.0.0.0"
	// DefaultPort is the legacy port (FORJA_AGENT_PORT default).
	DefaultPort = 18095
	// DefaultEnvFile is where the legacy agent looks for its configuration.
	DefaultEnvFile = "/etc/cloudif/forja-agent.env"
	// DefaultStateDir holds one JSON document per project.
	DefaultStateDir = "/var/lib/cloudif/forja-agent/projects"
	// DefaultEventDir holds append-only event documents.
	DefaultEventDir = "/var/lib/cloudif/forja-agent/events"
	// DefaultArtifactDir holds staged change-set artifacts.
	DefaultArtifactDir = "/var/lib/cloudif/forja-agent/artifacts"
	// DefaultFileopsSubdir is the FileOps ledger directory, resolved next to
	// the project directory (the legacy SQLite file lived in the same root).
	DefaultFileopsSubdir = "fileops"
	// DefaultImportMaxBytes mirrors _CLOUDIF_V122_IMPORT_MAX_BYTES (256 MiB).
	DefaultImportMaxBytes = 256 << 20
	// DefaultTimeout is the per-request upstream deadline.
	DefaultTimeout = 30 * time.Second
	// DefaultShutdownTimeout is the drain deadline required by ADR-0001.
	DefaultShutdownTimeout = 30 * time.Second
	// DefaultMaxBody bounds JSON request bodies. The only larger body is the
	// change-set artifact upload, which has its own 64 MiB ceiling.
	DefaultMaxBody = 1 << 20
	// DefaultArtifactMaxBytes mirrors _CHANGESET_ARTIFACT_MAX_BYTES (64 MiB).
	DefaultArtifactMaxBytes = 64 << 20
	// DefaultArchiveMaxBytes mirrors CLOUDIF_ARCHIVE_MAX_BYTES (1 GiB).
	DefaultArchiveMaxBytes = 1 << 30
	// MinArchiveMaxBytes mirrors the 64 MiB floor of the Python clamp.
	MinArchiveMaxBytes = 64 << 20
	// MaxArchiveMaxBytes mirrors the 2 GiB ceiling of the Python clamp.
	MaxArchiveMaxBytes = 2 << 30
	// DefaultIntegrationTimeout mirrors CLOUDIF_INTEGRATION_TIMEOUT (8s).
	DefaultIntegrationTimeout = 8 * time.Second
	// DefaultUserAgent mirrors the legacy client banner.
	DefaultUserAgent = "CloudIF-Forja-Agent/4.0"
	// DefaultRepoPrefix mirrors FORGEJO_REPO_PREFIX.
	DefaultRepoPrefix = "cloudif-"
	// DefaultOwner mirrors the FORGEJO_OWNER fallback used by releases.
	DefaultOwner = "cloudif"
)

// Version is the build version, overridable at link time with
// -ldflags "-X cloudiff.local/agents/forja-agent/internal/config.Version=<v>".
var Version = "0.1.0"

// Forgejo holds the Git integration settings.
type Forgejo struct {
	URL         string
	Token       string
	Owner       string
	Prefix      string
	Private     bool
	AutoInit    bool
	ServiceUser string
}

// Komodo holds the direct Komodo API settings (status probe and webhooks).
type Komodo struct {
	URL      string
	Token    string
	APIBase  string
	Webhook  string
	AgentURL string
	AgentTok string
}

// Config is the complete runtime configuration.
type Config struct {
	Addr               string
	Token              string
	AllowedClients     []string
	PrivateURL         string
	StateDir           string
	EventDir           string
	ArtifactDir        string
	FileopsDir         string
	Forgejo            Forgejo
	Komodo             Komodo
	IdentityMode       string
	IdentityContainer  string
	AuthentikURL       string
	AuthentikToken     string
	AuthentikTimeout   time.Duration
	GitBinary          string
	RequestTimeout     time.Duration
	IntegrationTimeout time.Duration
	ShutdownTimeout    time.Duration
	MaxBodyBytes       int64
	ArtifactMaxBytes   int64
	ArchiveMaxBytes    int64
	ImportMaxBytes     int64
	UserAgent          string
}

// LoadEnvFile parses a KEY=VALUE file the way the legacy read_env() does:
// blank lines and # comments are skipped, values are trimmed and stripped of
// one layer of single or double quotes. A missing file is not an error.
func LoadEnvFile(path string) (map[string]string, error) {
	out := map[string]string{}
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return out, nil
		}
		return out, err
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 1<<20)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") || !strings.Contains(line, "=") {
			continue
		}
		key, value, _ := strings.Cut(line, "=")
		out[strings.TrimSpace(key)] = strings.Trim(strings.TrimSpace(value), `"'`)
	}
	return out, scanner.Err()
}

// FromEnv resolves the configuration. envFile may be empty to skip the file.
// Environment variables always win over the file, matching the Python agent.
func FromEnv(file map[string]string, environ func(string) string) (Config, error) {
	cfg := Config{
		Addr:              net.JoinHostPort(envOr(file, environ, "FORJA_AGENT_HOST", DefaultHost), strconv.Itoa(envInt(file, environ, "FORJA_AGENT_PORT", DefaultPort))),
		Token:             envOr(file, environ, "FORJA_AGENT_TOKEN", ""),
		StateDir:          envOr(file, environ, "FORJA_STATE_DIR", DefaultStateDir),
		EventDir:          envOr(file, environ, "FORJA_EVENT_DIR", DefaultEventDir),
		ArtifactDir:       envOr(file, environ, "FORJA_ARTIFACT_STAGE_DIR", DefaultArtifactDir),
		IdentityMode:      strings.ToLower(envOr(file, environ, "FORJA_IDENTITY_MODE", "docker-exec")),
		IdentityContainer: envOr(file, environ, "FORJA_IDENTITY_CONTAINER", "authentik-server-1"),
		UserAgent:         envOr(file, environ, "FORJA_USER_AGENT", DefaultUserAgent),
		Forgejo: Forgejo{
			URL:         strings.TrimRight(envOr(file, environ, "FORGEJO_URL", ""), "/"),
			Token:       envOr(file, environ, "FORGEJO_TOKEN", ""),
			Owner:       envOr(file, environ, "FORGEJO_OWNER", DefaultOwner),
			Prefix:      envOr(file, environ, "FORGEJO_REPO_PREFIX", DefaultRepoPrefix),
			Private:     envBool(file, environ, "FORGEJO_PRIVATE", true),
			AutoInit:    envBool(file, environ, "FORGEJO_AUTO_INIT", true),
			ServiceUser: envOr(file, environ, "FORGEJO_SERVICE_USER", "cloudif-bot"),
		},
		Komodo: Komodo{
			URL:      strings.TrimRight(envOr(file, environ, "KOMODO_URL", ""), "/"),
			Token:    envOr(file, environ, "KOMODO_TOKEN", ""),
			APIBase:  strings.TrimRight(envOr(file, environ, "KOMODO_API_BASE", ""), "/"),
			Webhook:  strings.TrimRight(envOr(file, environ, "KOMODO_WEBHOOK_URL", ""), "/"),
			AgentURL: strings.TrimRight(envOr(file, environ, "KOMODO_AGENT_URL", ""), "/"),
			AgentTok: envOr(file, environ, "KOMODO_AGENT_TOKEN", ""),
		},
	}
	cfg.PrivateURL = strings.TrimRight(envOr(file, environ, "FORJA_AGENT_PRIVATE_URL", "http://127.0.0.1:"+strconv.Itoa(portOf(cfg.Addr))), "/")
	cfg.FileopsDir = envOr(file, environ, "FORJA_FILEOPS_DIR", filepath.Join(filepath.Dir(cfg.StateDir), DefaultFileopsSubdir))
	cfg.AuthentikURL = strings.TrimRight(envOr(file, environ, "FORJA_AUTHENTIK_URL", ""), "/")
	cfg.AuthentikToken = envOr(file, environ, "FORJA_AUTHENTIK_TOKEN", "")
	cfg.GitBinary = envOr(file, environ, "FORJA_GIT_BINARY", "git")

	var err error
	if cfg.AuthentikTimeout, err = envDuration(file, environ, "FORJA_AUTHENTIK_TIMEOUT", 20*time.Second); err != nil {
		return Config{}, err
	}
	// _cloudif_komodo_agent_call falls back to KOMODO_WEBHOOK_URL when
	// KOMODO_AGENT_URL is empty.
	if cfg.Komodo.AgentURL == "" {
		cfg.Komodo.AgentURL = cfg.Komodo.Webhook
	}

	allowed := []string{"127.0.0.1", "::1"}
	for _, item := range strings.FieldsFunc(envOr(file, environ, "FORJA_ALLOWED_CLIENT", ""), func(r rune) bool {
		return r == ',' || r == ';' || r == '|'
	}) {
		if item = strings.TrimSpace(item); item != "" {
			allowed = append(allowed, item)
		}
	}
	cfg.AllowedClients = allowed

	if cfg.RequestTimeout, err = envDuration(file, environ, "FORJA_REQUEST_TIMEOUT", DefaultTimeout); err != nil {
		return Config{}, err
	}
	if cfg.IntegrationTimeout, err = envDuration(file, environ, "CLOUDIF_INTEGRATION_TIMEOUT", DefaultIntegrationTimeout); err != nil {
		return Config{}, err
	}
	if cfg.ShutdownTimeout, err = envDuration(file, environ, "FORJA_SHUTDOWN_TIMEOUT", DefaultShutdownTimeout); err != nil {
		return Config{}, err
	}
	cfg.MaxBodyBytes = int64(envInt(file, environ, "FORJA_MAX_BODY_BYTES", DefaultMaxBody))
	cfg.ArtifactMaxBytes = int64(envInt(file, environ, "FORJA_ARTIFACT_MAX_BYTES", DefaultArtifactMaxBytes))
	cfg.ImportMaxBytes = int64(envInt(file, environ, "FORJA_IMPORT_MAX_BYTES", DefaultImportMaxBytes))
	cfg.ArchiveMaxBytes = int64(envInt(file, environ, "CLOUDIF_ARCHIVE_MAX_BYTES", DefaultArchiveMaxBytes))
	if cfg.ArchiveMaxBytes < MinArchiveMaxBytes {
		cfg.ArchiveMaxBytes = MinArchiveMaxBytes
	}
	if cfg.ArchiveMaxBytes > MaxArchiveMaxBytes {
		cfg.ArchiveMaxBytes = MaxArchiveMaxBytes
	}
	return cfg, cfg.Validate()
}

// Validate rejects configurations that would silently weaken the contract.
func (c Config) Validate() error {
	if c.Addr == "" {
		return errors.New("forja-agent: empty listen address")
	}
	if _, _, err := net.SplitHostPort(c.Addr); err != nil {
		return fmt.Errorf("forja-agent: invalid listen address %q: %w", c.Addr, err)
	}
	// An empty token is not a startup error: the legacy agent starts, answers
	// /health and denies every authenticated route with 403 invalid_token.
	// main() logs a warning so the misconfiguration is visible.
	if c.RequestTimeout <= 0 || c.IntegrationTimeout <= 0 || c.ShutdownTimeout <= 0 {
		return errors.New("forja-agent: timeouts must be positive")
	}
	if c.MaxBodyBytes <= 0 || c.ArtifactMaxBytes <= 0 || c.ArchiveMaxBytes <= 0 || c.ImportMaxBytes <= 0 {
		return errors.New("forja-agent: body limits must be positive")
	}
	if strings.TrimSpace(c.FileopsDir) == "" {
		return errors.New("forja-agent: empty FileOps ledger directory")
	}
	switch c.IdentityMode {
	case "docker-exec", "disabled", "rest":
	default:
		return fmt.Errorf("forja-agent: unsupported FORJA_IDENTITY_MODE %q", c.IdentityMode)
	}
	return nil
}

func envOr(file map[string]string, environ func(string) string, key, def string) string {
	if v := strings.TrimSpace(environ(key)); v != "" {
		return v
	}
	if v := strings.TrimSpace(file[key]); v != "" {
		return v
	}
	return def
}

func envInt(file map[string]string, environ func(string) string, key string, def int) int {
	raw := envOr(file, environ, key, "")
	if raw == "" {
		return def
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return def
	}
	return n
}

func envBool(file map[string]string, environ func(string) string, key string, def bool) bool {
	raw := strings.ToLower(envOr(file, environ, key, ""))
	if raw == "" {
		return def
	}
	switch raw {
	case "1", "true", "yes", "sim", "on":
		return true
	}
	return false
}

func envDuration(file map[string]string, environ func(string) string, key string, def time.Duration) (time.Duration, error) {
	raw := envOr(file, environ, key, "")
	if raw == "" {
		return def, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("forja-agent: invalid %s=%q: %w", key, raw, err)
	}
	return d, nil
}

func portOf(addr string) int {
	if _, port, err := net.SplitHostPort(addr); err == nil {
		if n, err := strconv.Atoi(port); err == nil {
			return n
		}
	}
	return DefaultPort
}
