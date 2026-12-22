// Package config resolves the executor configuration from the environment.
//
// Every default reproduces the constants of the Python original
// (cloudif-production-canary-executor.py, lines 4 and 56-68):
//
//	HOST='10.62.91.2', PORT=18219
//	NETWORK='cloudif-production-canary', ALIAS='cloudif-prod-canary'
//	SLUG='atalhos-cloudif-iff1860746'
//	DB='/var/lib/cloudif/production-canary/state.sqlite3'
//
// The state file name changes on purpose: the Go executor does not open SQLite.
// See MIGRATION.md ("state export") for the cutover procedure.
package config

import (
	"fmt"
	"log/slog"
	"net"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Defaults preserved from the Python source.
const (
	DefaultBind      = "10.62.91.2"
	DefaultPort      = 18219
	DefaultSlug      = "atalhos-cloudif-iff1860746"
	DefaultNetwork   = "cloudif-production-canary"
	DefaultAlias     = "cloudif-prod-canary"
	DefaultStatePath = "/var/lib/cloudif/production-canary/state.json"

	// DefaultDockerHost is the Linux socket used by the Python version through
	// the docker CLI. The Go executor talks to the Docker Engine API directly.
	DefaultDockerHost = "unix:///var/run/docker.sock"
)

// Defaults that are new in the Go executor (there is no Python equivalent).
const (
	DefaultMaxBodyBytes    = 1 << 20 // 1 MiB
	DefaultLockWait        = 30 * time.Second
	DefaultMutationTimeout = 120 * time.Second
	DefaultSettleDelay     = 2 * time.Second // Python: time.sleep(2) after docker start
	DefaultProbeTimeout    = 10 * time.Second
	DefaultShutdownTimeout = 30 * time.Second
	DefaultReadHeader      = 5 * time.Second
	DefaultReadTimeout     = 30 * time.Second
	DefaultWriteTimeout    = 150 * time.Second // > MutationTimeout, never truncates a deploy
	DefaultIdleTimeout     = 60 * time.Second
	DefaultReadyTimeout    = 2 * time.Second
	DefaultMaxHeaderBytes  = 16 << 10
)

var (
	slugRe    = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{1,62}$`)
	dockerRef = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)
)

// Config is the fully resolved executor configuration.
type Config struct {
	Bind    string
	Port    int
	Token   string
	Slug    string
	Network string
	Alias   string

	StatePath  string
	DockerHost string

	MaxBodyBytes    int64
	LockWait        time.Duration
	MutationTimeout time.Duration
	SettleDelay     time.Duration
	ProbeTimeout    time.Duration
	ReadyTimeout    time.Duration
	ShutdownTimeout time.Duration

	ReadHeaderTimeout time.Duration
	ReadTimeout       time.Duration
	WriteTimeout      time.Duration
	IdleTimeout       time.Duration
	MaxHeaderBytes    int

	LogLevel slog.Level
}

// Addr returns the listener address in host:port form.
func (c Config) Addr() string {
	return net.JoinHostPort(c.Bind, strconv.Itoa(c.Port))
}

// FromEnv builds a Config from getenv. An empty getenv behaves like os.Getenv.
// A missing or empty CLOUDIF_PRODUCTION_CANARY_TOKEN is not an error: the
// process stays up but every authenticated route fails closed (HTTP 401), which
// is exactly what the Python executor does when the variable is unset.
func FromEnv(getenv func(string) string) (Config, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	cfg := Config{
		Bind:              DefaultBind,
		Port:              DefaultPort,
		Token:             strings.TrimSpace(getenv("CLOUDIF_PRODUCTION_CANARY_TOKEN")),
		Slug:              DefaultSlug,
		Network:           DefaultNetwork,
		Alias:             DefaultAlias,
		StatePath:         DefaultStatePath,
		DockerHost:        DefaultDockerHost,
		MaxBodyBytes:      DefaultMaxBodyBytes,
		LockWait:          DefaultLockWait,
		MutationTimeout:   DefaultMutationTimeout,
		SettleDelay:       DefaultSettleDelay,
		ProbeTimeout:      DefaultProbeTimeout,
		ReadyTimeout:      DefaultReadyTimeout,
		ShutdownTimeout:   DefaultShutdownTimeout,
		ReadHeaderTimeout: DefaultReadHeader,
		ReadTimeout:       DefaultReadTimeout,
		WriteTimeout:      DefaultWriteTimeout,
		IdleTimeout:       DefaultIdleTimeout,
		MaxHeaderBytes:    DefaultMaxHeaderBytes,
		LogLevel:          slog.LevelInfo,
	}

	if v := strings.TrimSpace(getenv("CLOUDIF_PRODUCTION_CANARY_BIND")); v != "" {
		cfg.Bind = v
	}
	if v := strings.TrimSpace(getenv("CLOUDIF_PRODUCTION_CANARY_PORT")); v != "" {
		p, err := strconv.Atoi(v)
		if err != nil {
			return Config{}, fmt.Errorf("CLOUDIF_PRODUCTION_CANARY_PORT: %q is not an integer", v)
		}
		cfg.Port = p
	}
	if v := strings.TrimSpace(getenv("CLOUDIF_PRODUCTION_CANARY_SLUG")); v != "" {
		cfg.Slug = v
	}
	if v := strings.TrimSpace(getenv("CLOUDIF_PRODUCTION_CANARY_NETWORK")); v != "" {
		cfg.Network = v
	}
	if v := strings.TrimSpace(getenv("CLOUDIF_PRODUCTION_CANARY_ALIAS")); v != "" {
		cfg.Alias = v
	}
	if raw := getenv("CLOUDIF_PRODUCTION_CANARY_STATE"); raw != "" {
		v := strings.TrimSpace(raw)
		if v == "" {
			return Config{}, fmt.Errorf("CLOUDIF_PRODUCTION_CANARY_STATE: set but empty")
		}
		cfg.StatePath = v
	}
	if v := strings.TrimSpace(getenv("CLOUDIF_DOCKER_HOST")); v != "" {
		cfg.DockerHost = v
	} else if v := strings.TrimSpace(getenv("DOCKER_HOST")); v != "" {
		cfg.DockerHost = v
	}

	var err error
	if cfg.MaxBodyBytes, err = envInt64(getenv, "CLOUDIF_PRODUCTION_CANARY_MAX_BODY_BYTES", cfg.MaxBodyBytes); err != nil {
		return Config{}, err
	}
	for _, d := range []struct {
		key    string
		target *time.Duration
	}{
		{"CLOUDIF_PRODUCTION_CANARY_LOCK_WAIT", &cfg.LockWait},
		{"CLOUDIF_PRODUCTION_CANARY_MUTATION_TIMEOUT", &cfg.MutationTimeout},
		{"CLOUDIF_PRODUCTION_CANARY_SETTLE_DELAY", &cfg.SettleDelay},
		{"CLOUDIF_PRODUCTION_CANARY_PROBE_TIMEOUT", &cfg.ProbeTimeout},
		{"CLOUDIF_PRODUCTION_CANARY_READY_TIMEOUT", &cfg.ReadyTimeout},
		{"CLOUDIF_PRODUCTION_CANARY_SHUTDOWN_TIMEOUT", &cfg.ShutdownTimeout},
	} {
		if *d.target, err = envDuration(getenv, d.key, *d.target); err != nil {
			return Config{}, err
		}
	}
	if v := strings.TrimSpace(getenv("CLOUDIF_PRODUCTION_CANARY_LOG_LEVEL")); v != "" {
		lvl, err := parseLevel(v)
		if err != nil {
			return Config{}, err
		}
		cfg.LogLevel = lvl
	}

	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// Validate rejects values that would make the executor bind or address the
// wrong thing. It never requires the token to be present (fail-closed auth).
func (c Config) Validate() error {
	if c.Bind == "" {
		return fmt.Errorf("bind address is empty")
	}
	if ip := net.ParseIP(c.Bind); ip == nil && c.Bind != "localhost" {
		return fmt.Errorf("bind address %q is not an IP literal", c.Bind)
	}
	if c.Port < 1 || c.Port > 65535 {
		return fmt.Errorf("port %d is outside 1..65535", c.Port)
	}
	if !slugRe.MatchString(c.Slug) {
		return fmt.Errorf("slug %q does not match %s", c.Slug, slugRe)
	}
	if !dockerRef.MatchString(c.Network) {
		return fmt.Errorf("docker network %q is not a valid name", c.Network)
	}
	if !dockerRef.MatchString(c.Alias) {
		return fmt.Errorf("docker alias %q is not a valid name", c.Alias)
	}
	if strings.TrimSpace(c.StatePath) == "" {
		return fmt.Errorf("state path is empty")
	}
	if strings.TrimSpace(c.DockerHost) == "" {
		return fmt.Errorf("docker host is empty")
	}
	if c.MaxBodyBytes <= 0 {
		return fmt.Errorf("max body bytes must be positive")
	}
	if c.LockWait <= 0 {
		return fmt.Errorf("lock wait must be positive")
	}
	if c.MutationTimeout <= 0 {
		return fmt.Errorf("mutation timeout must be positive")
	}
	if c.SettleDelay < 0 {
		return fmt.Errorf("settle delay must not be negative")
	}
	if c.ProbeTimeout <= 0 {
		return fmt.Errorf("probe timeout must be positive")
	}
	if c.ReadyTimeout <= 0 {
		return fmt.Errorf("ready timeout must be positive")
	}
	if c.ShutdownTimeout <= 0 {
		return fmt.Errorf("shutdown timeout must be positive")
	}
	return nil
}

func envInt64(getenv func(string) string, key string, fallback int64) (int64, error) {
	raw := strings.TrimSpace(getenv(key))
	if raw == "" {
		return fallback, nil
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%s: %q is not an integer", key, raw)
	}
	return v, nil
}

func envDuration(getenv func(string) string, key string, fallback time.Duration) (time.Duration, error) {
	raw := strings.TrimSpace(getenv(key))
	if raw == "" {
		return fallback, nil
	}
	v, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("%s: %q is not a duration (use e.g. \"2s\")", key, raw)
	}
	return v, nil
}

func parseLevel(raw string) (slog.Level, error) {
	switch strings.ToLower(raw) {
	case "debug":
		return slog.LevelDebug, nil
	case "info":
		return slog.LevelInfo, nil
	case "warn", "warning":
		return slog.LevelWarn, nil
	case "error":
		return slog.LevelError, nil
	default:
		return 0, fmt.Errorf("CLOUDIF_PRODUCTION_CANARY_LOG_LEVEL: %q is not one of debug|info|warn|error", raw)
	}
}
