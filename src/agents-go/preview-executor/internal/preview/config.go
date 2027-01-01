package preview

import (
	"errors"
	"flag"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// ServiceName is the identifier used by every response and metric.
const ServiceName = "preview-executor"

// Defaults mirror the literal constants and unit file of the Python service.
const (
	DefaultAddr                  = "10.62.91.2:18215"
	DefaultDockerEndpoint        = "unix:///var/run/docker.sock"
	DefaultNetwork               = "cloudif-publications"
	DefaultPublicBaseURL         = "https://cloudiff.duckdns.org"
	DefaultMaxBodyBytes          = 64 << 10
	DefaultMaxConcurrentPreviews = 8
	DefaultShutdownTimeout       = 30 * time.Second
	DefaultReadHeaderTimeout     = 5 * time.Second
	DefaultDockerCreateTimeout   = 90 * time.Second
	DefaultDockerQueryTimeout    = 10 * time.Second

	// LegacyStatePath is documented for migration only. The Go service never
	// opens SQLite; see MIGRATION.md for the one-shot JSON import.
	LegacyStatePath = "/var/lib/cloudif/preview-executor/previews.sqlite3"

	minBodyBytes = 1 << 10
	maxBodyBytes = 4 << 20
)

// DefaultProjects is the hardcoded allowlist of the Python service, preserved
// as the default and overridable with CLOUDIFF_PREVIEW_EXECUTOR_PROJECTS.
var DefaultProjects = []string{
	"atalhos-cloudif-iff1860746",
	"primeiros-passos-cloudif-iff1860746",
	"validacao-botao-cloudif-iff1860746",
}

// Version is overridable at link time:
//
//	go build -ldflags "-X cloudiff.local/agents/preview-executor/internal/preview.Version=<v>"
var Version = "0.1.0"

// Config is the runtime configuration. Use ConfigFromEnv and then let flags
// override individual values.
type Config struct {
	Addr                  string
	Token                 string
	DockerEndpoint        string
	Network               string
	PublicBaseURL         string
	StateFile             string
	Projects              []string
	MaxBodyBytes          int64
	MaxConcurrentPreviews int
	ShutdownTimeout       time.Duration
	ReadHeaderTimeout     time.Duration
	DockerCreateTimeout   time.Duration
	DockerQueryTimeout    time.Duration
}

// ConfigFromEnv resolves configuration, preferring the legacy environment
// names where they exist (CLOUDIF_PREVIEW_EXECUTOR_TOKEN uses one F).
func ConfigFromEnv(getenv func(string) string) (Config, error) {
	token := strings.TrimSpace(getenv("CLOUDIF_PREVIEW_EXECUTOR_TOKEN"))
	if token == "" {
		token = strings.TrimSpace(getenv("CLOUDIFF_PREVIEW_EXECUTOR_TOKEN"))
	}
	cfg := Config{
		Addr:           envOr(getenv, "CLOUDIFF_PREVIEW_EXECUTOR_ADDR", DefaultAddr),
		Token:          token,
		DockerEndpoint: envOr(getenv, "CLOUDIFF_PREVIEW_EXECUTOR_DOCKER_ENDPOINT", DefaultDockerEndpoint),
		Network:        envOr(getenv, "CLOUDIFF_PREVIEW_EXECUTOR_NETWORK", DefaultNetwork),
		PublicBaseURL:  envOr(getenv, "CLOUDIFF_PREVIEW_EXECUTOR_PUBLIC_BASE_URL", DefaultPublicBaseURL),
		StateFile:      strings.TrimSpace(getenv("CLOUDIFF_PREVIEW_EXECUTOR_STATE_FILE")),
		Projects:       envList(getenv, "CLOUDIFF_PREVIEW_EXECUTOR_PROJECTS", DefaultProjects),
	}

	var err error
	if cfg.MaxBodyBytes, err = envInt64(getenv, "CLOUDIFF_PREVIEW_EXECUTOR_MAX_BODY_BYTES", DefaultMaxBodyBytes); err != nil {
		return Config{}, err
	}
	maxConcurrent, err := envInt64(getenv, "CLOUDIFF_PREVIEW_EXECUTOR_MAX_CONCURRENT", DefaultMaxConcurrentPreviews)
	if err != nil {
		return Config{}, err
	}
	cfg.MaxConcurrentPreviews = int(maxConcurrent)

	for _, item := range []struct {
		key  string
		def  time.Duration
		dest *time.Duration
	}{
		{"CLOUDIFF_PREVIEW_EXECUTOR_SHUTDOWN_TIMEOUT", DefaultShutdownTimeout, &cfg.ShutdownTimeout},
		{"CLOUDIFF_PREVIEW_EXECUTOR_READ_HEADER_TIMEOUT", DefaultReadHeaderTimeout, &cfg.ReadHeaderTimeout},
		{"CLOUDIFF_PREVIEW_EXECUTOR_DOCKER_CREATE_TIMEOUT", DefaultDockerCreateTimeout, &cfg.DockerCreateTimeout},
		{"CLOUDIFF_PREVIEW_EXECUTOR_DOCKER_QUERY_TIMEOUT", DefaultDockerQueryTimeout, &cfg.DockerQueryTimeout},
	} {
		if *item.dest, err = envDuration(getenv, item.key, item.def); err != nil {
			return Config{}, err
		}
	}
	return cfg, cfg.Validate()
}

// RegisterFlags binds the configuration to a flag set. Values already loaded
// from the environment remain the defaults.
func (c *Config) RegisterFlags(fs *flag.FlagSet) {
	fs.StringVar(&c.Addr, "addr", c.Addr, "TCP listen address (env CLOUDIFF_PREVIEW_EXECUTOR_ADDR)")
	fs.StringVar(&c.Token, "token", c.Token, "bearer token (env CLOUDIF_PREVIEW_EXECUTOR_TOKEN)")
	fs.StringVar(&c.DockerEndpoint, "docker", c.DockerEndpoint, "Docker API endpoint: unix:// or tcp:// or http:// (env CLOUDIFF_PREVIEW_EXECUTOR_DOCKER_ENDPOINT)")
	fs.StringVar(&c.Network, "network", c.Network, "Docker network for previews (env CLOUDIFF_PREVIEW_EXECUTOR_NETWORK)")
	fs.StringVar(&c.PublicBaseURL, "public-base-url", c.PublicBaseURL, "public URL base (env CLOUDIFF_PREVIEW_EXECUTOR_PUBLIC_BASE_URL)")
	fs.StringVar(&c.StateFile, "state-file", c.StateFile, "JSON state file; empty means in-memory (env CLOUDIFF_PREVIEW_EXECUTOR_STATE_FILE)")
	fs.Int64Var(&c.MaxBodyBytes, "max-body-bytes", c.MaxBodyBytes, "request body limit (env CLOUDIFF_PREVIEW_EXECUTOR_MAX_BODY_BYTES)")
	fs.IntVar(&c.MaxConcurrentPreviews, "max-concurrent", c.MaxConcurrentPreviews, "concurrent creates before 503 busy (env CLOUDIFF_PREVIEW_EXECUTOR_MAX_CONCURRENT)")
	fs.DurationVar(&c.ShutdownTimeout, "shutdown-timeout", c.ShutdownTimeout, "graceful drain deadline (env CLOUDIFF_PREVIEW_EXECUTOR_SHUTDOWN_TIMEOUT)")
	fs.DurationVar(&c.ReadHeaderTimeout, "read-header-timeout", c.ReadHeaderTimeout, "HTTP header read deadline (env CLOUDIFF_PREVIEW_EXECUTOR_READ_HEADER_TIMEOUT)")
	fs.DurationVar(&c.DockerCreateTimeout, "docker-create-timeout", c.DockerCreateTimeout, "docker create+start deadline (env CLOUDIFF_PREVIEW_EXECUTOR_DOCKER_CREATE_TIMEOUT)")
	fs.DurationVar(&c.DockerQueryTimeout, "docker-query-timeout", c.DockerQueryTimeout, "docker inspect/remove/ping deadline (env CLOUDIFF_PREVIEW_EXECUTOR_DOCKER_QUERY_TIMEOUT)")
}

// Validate rejects configurations that would silently change the contract.
func (c Config) Validate() error {
	if strings.TrimSpace(c.Addr) == "" {
		return errors.New("preview: empty listen address")
	}
	if _, _, err := net.SplitHostPort(c.Addr); err != nil {
		return fmt.Errorf("preview: invalid listen address %q: %w", c.Addr, err)
	}
	if strings.TrimSpace(c.DockerEndpoint) == "" {
		return errors.New("preview: empty Docker endpoint")
	}
	if strings.TrimSpace(c.Network) == "" {
		return errors.New("preview: empty Docker network")
	}
	base, err := url.Parse(c.PublicBaseURL)
	if err != nil || base.Host == "" || (base.Scheme != "http" && base.Scheme != "https") {
		return fmt.Errorf("preview: invalid public base URL %q", c.PublicBaseURL)
	}
	if len(c.Projects) == 0 {
		return errors.New("preview: empty project allowlist")
	}
	for _, slug := range c.Projects {
		if !ValidSlug(slug) {
			return fmt.Errorf("preview: invalid project slug %q", slug)
		}
	}
	if c.MaxBodyBytes < minBodyBytes || c.MaxBodyBytes > maxBodyBytes {
		return fmt.Errorf("preview: max body bytes must be between %d and %d, got %d", minBodyBytes, maxBodyBytes, c.MaxBodyBytes)
	}
	if c.MaxConcurrentPreviews < 1 || c.MaxConcurrentPreviews > 1024 {
		return fmt.Errorf("preview: max concurrent previews must be between 1 and 1024, got %d", c.MaxConcurrentPreviews)
	}
	for name, d := range map[string]time.Duration{
		"shutdown timeout":      c.ShutdownTimeout,
		"read header timeout":   c.ReadHeaderTimeout,
		"docker create timeout": c.DockerCreateTimeout,
		"docker query timeout":  c.DockerQueryTimeout,
	} {
		if d <= 0 {
			return fmt.Errorf("preview: %s must be positive, got %s", name, d)
		}
	}
	return nil
}

func envOr(getenv func(string) string, key, def string) string {
	if v := strings.TrimSpace(getenv(key)); v != "" {
		return v
	}
	return def
}

func envList(getenv func(string) string, key string, def []string) []string {
	raw := strings.TrimSpace(getenv(key))
	if raw == "" {
		return append([]string(nil), def...)
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func envInt64(getenv func(string) string, key string, def int64) (int64, error) {
	raw := strings.TrimSpace(getenv(key))
	if raw == "" {
		return def, nil
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("preview: invalid %s=%q: %w", key, raw, err)
	}
	return n, nil
}

func envDuration(getenv func(string) string, key string, def time.Duration) (time.Duration, error) {
	raw := strings.TrimSpace(getenv(key))
	if raw == "" {
		return def, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("preview: invalid %s=%q: %w", key, raw, err)
	}
	return d, nil
}
