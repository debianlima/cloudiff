// Package config loads and validates the production-public-executor
// configuration. Every value has a contract-preserving default; only the
// bearer token is mandatory.
package config

import (
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Defaults mirror the Python implementation and its systemd unit.
const (
	DefaultListenAddr          = "10.62.91.2:18220"
	DefaultStateDir            = "/var/lib/cloudif/production-public"
	DefaultNetwork             = "cloudif-publications"
	DefaultAlias               = "cloudif-production-active"
	DefaultProjectSlug         = "atalhos-cloudif-iff1860746"
	DefaultPublicURL           = "https://cloudiff.duckdns.org/production/atalhos-cloudif-iff1860746/"
	DefaultExternalHealthURL   = "http://10.62.91.2:18150/production/atalhos-cloudif-iff1860746/"
	DefaultDockerBin           = "docker"
	DefaultInternalPort        = 8080
	DefaultReadinessDelay      = 2 * time.Second
	DefaultSwitchDelay         = 1 * time.Second
	DefaultInternalProbe       = 12 * time.Second
	DefaultExternalProbe       = 15 * time.Second
	DefaultDockerCommand       = 30 * time.Second
	DefaultOperationTimeout    = 120 * time.Second
	DefaultShutdownTimeout     = 150 * time.Second
	DefaultReadinessInterval   = 30 * time.Second
	DefaultMaxResponseBytes    = int64(32 << 20) // 32 MiB
	DefaultMaxRequestBodyBytes = int64(1 << 20)  // 1 MiB
)

// Environment variable names. The token name is the one used by the Python
// executor and must not change.
const (
	EnvToken          = "CLOUDIF_PRODUCTION_PUBLIC_TOKEN"
	EnvListen         = "CLOUDIF_PRODUCTION_PUBLIC_LISTEN"
	EnvStateDir       = "CLOUDIF_PRODUCTION_PUBLIC_STATE_DIR"
	EnvNetwork        = "CLOUDIF_PRODUCTION_PUBLIC_NETWORK"
	EnvAlias          = "CLOUDIF_PRODUCTION_PUBLIC_ALIAS"
	EnvSlug           = "CLOUDIF_PRODUCTION_PUBLIC_SLUG"
	EnvPublicURL      = "CLOUDIF_PRODUCTION_PUBLIC_URL"
	EnvExternalURL    = "CLOUDIF_PRODUCTION_PUBLIC_EXTERNAL_URL"
	EnvDockerBin      = "CLOUDIF_PRODUCTION_PUBLIC_DOCKER_BIN"
	EnvInternalPort   = "CLOUDIF_PRODUCTION_PUBLIC_INTERNAL_PORT"
	EnvLogLevel       = "CLOUDIF_LOG_LEVEL"
	EnvMaxRequestBody = "CLOUDIF_PRODUCTION_PUBLIC_MAX_REQUEST_BODY"

	// EnvStateAllowEmpty lets a genuine first deploy start with no ledger.
	// It is off by default: during a cutover a missing state.json means the
	// import did not run, and starting empty would renumber release history.
	EnvStateAllowEmpty = "CLOUDIF_PRODUCTION_PUBLIC_STATE_ALLOW_EMPTY"
)

// Config is the complete runtime configuration. It never holds secrets other
// than the bearer token supplied through the environment.
type Config struct {
	ListenAddr           string
	Token                string
	StateDir             string
	Network              string
	Alias                string
	ProjectSlug          string
	PublicURL            string
	ExternalHealthURL    string
	DockerBin            string
	InternalPort         int
	ReadinessDelay       time.Duration
	SwitchDelay          time.Duration
	InternalProbeTimeout time.Duration
	ExternalProbeTimeout time.Duration
	DockerCommandTimeout time.Duration
	OperationTimeout     time.Duration
	ShutdownTimeout      time.Duration
	ReadinessInterval    time.Duration
	MaxResponseBytes     int64
	MaxRequestBodyBytes  int64
	StateAllowEmpty      bool
	LogLevel             slog.Level
}

// Default returns the contract defaults without a token.
func Default() Config {
	return Config{
		ListenAddr:           DefaultListenAddr,
		StateDir:             DefaultStateDir,
		Network:              DefaultNetwork,
		Alias:                DefaultAlias,
		ProjectSlug:          DefaultProjectSlug,
		PublicURL:            DefaultPublicURL,
		ExternalHealthURL:    DefaultExternalHealthURL,
		DockerBin:            DefaultDockerBin,
		InternalPort:         DefaultInternalPort,
		ReadinessDelay:       DefaultReadinessDelay,
		SwitchDelay:          DefaultSwitchDelay,
		InternalProbeTimeout: DefaultInternalProbe,
		ExternalProbeTimeout: DefaultExternalProbe,
		DockerCommandTimeout: DefaultDockerCommand,
		OperationTimeout:     DefaultOperationTimeout,
		ShutdownTimeout:      DefaultShutdownTimeout,
		ReadinessInterval:    DefaultReadinessInterval,
		MaxResponseBytes:     DefaultMaxResponseBytes,
		MaxRequestBodyBytes:  DefaultMaxRequestBodyBytes,
		LogLevel:             slog.LevelInfo,
	}
}

// Load reads configuration from getenv. Missing optional values keep their
// defaults; a missing token is an error.
func Load(getenv func(string) string) (Config, error) {
	cfg := Default()

	cfg.Token = strings.TrimSpace(getenv(EnvToken))
	if cfg.Token == "" {
		return Config{}, fmt.Errorf("%s is required", EnvToken)
	}

	setString(getenv, EnvListen, &cfg.ListenAddr)
	setString(getenv, EnvStateDir, &cfg.StateDir)
	setString(getenv, EnvNetwork, &cfg.Network)
	setString(getenv, EnvAlias, &cfg.Alias)
	setString(getenv, EnvSlug, &cfg.ProjectSlug)
	setString(getenv, EnvPublicURL, &cfg.PublicURL)
	setString(getenv, EnvExternalURL, &cfg.ExternalHealthURL)
	setString(getenv, EnvDockerBin, &cfg.DockerBin)

	if raw := strings.TrimSpace(getenv(EnvInternalPort)); raw != "" {
		port, err := strconv.Atoi(raw)
		if err != nil {
			return Config{}, fmt.Errorf("%s: %q is not an integer", EnvInternalPort, raw)
		}
		cfg.InternalPort = port
	}
	if raw := strings.TrimSpace(getenv(EnvMaxRequestBody)); raw != "" {
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || n <= 0 {
			return Config{}, fmt.Errorf("%s: %q is not a positive integer", EnvMaxRequestBody, raw)
		}
		cfg.MaxRequestBodyBytes = n
	}
	if raw := strings.TrimSpace(getenv(EnvLogLevel)); raw != "" {
		lvl, err := parseLevel(raw)
		if err != nil {
			return Config{}, fmt.Errorf("%s: %w", EnvLogLevel, err)
		}
		cfg.LogLevel = lvl
	}
	if raw := strings.TrimSpace(getenv(EnvStateAllowEmpty)); raw != "" {
		allow, err := strconv.ParseBool(raw)
		if err != nil {
			return Config{}, fmt.Errorf("%s: %q is not a boolean", EnvStateAllowEmpty, raw)
		}
		cfg.StateAllowEmpty = allow
	}

	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func setString(getenv func(string) string, key string, dst *string) {
	if v := strings.TrimSpace(getenv(key)); v != "" {
		*dst = v
	}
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
		return 0, fmt.Errorf("unknown level %q (use debug, info, warn or error)", raw)
	}
}

// Validate rejects configurations that cannot preserve the contract.
func (c Config) Validate() error {
	var errs []error
	if strings.TrimSpace(c.Token) == "" {
		errs = append(errs, errors.New("token is empty"))
	}
	if _, _, err := net.SplitHostPort(c.ListenAddr); err != nil {
		errs = append(errs, fmt.Errorf("listen address %q: %w", c.ListenAddr, err))
	}
	if strings.TrimSpace(c.StateDir) == "" {
		errs = append(errs, errors.New("state directory is empty"))
	}
	if strings.TrimSpace(c.Network) == "" {
		errs = append(errs, errors.New("docker network is empty"))
	}
	if strings.TrimSpace(c.Alias) == "" {
		errs = append(errs, errors.New("docker network alias is empty"))
	}
	if strings.TrimSpace(c.ProjectSlug) == "" {
		errs = append(errs, errors.New("project slug is empty"))
	}
	if strings.TrimSpace(c.DockerBin) == "" {
		errs = append(errs, errors.New("docker binary is empty"))
	}
	if c.InternalPort < 1 || c.InternalPort > 65535 {
		errs = append(errs, fmt.Errorf("internal port %d is outside 1..65535", c.InternalPort))
	}
	if c.ReadinessDelay < 0 {
		errs = append(errs, errors.New("readiness delay is negative"))
	}
	if c.SwitchDelay < 0 {
		errs = append(errs, errors.New("switch delay is negative"))
	}
	for name, d := range map[string]time.Duration{
		"internal probe timeout": c.InternalProbeTimeout,
		"external probe timeout": c.ExternalProbeTimeout,
		"docker command timeout": c.DockerCommandTimeout,
		"operation timeout":      c.OperationTimeout,
		"shutdown timeout":       c.ShutdownTimeout,
		"readiness interval":     c.ReadinessInterval,
	} {
		if d <= 0 {
			errs = append(errs, fmt.Errorf("%s must be positive", name))
		}
	}
	if c.MaxResponseBytes <= 0 {
		errs = append(errs, errors.New("max response bytes must be positive"))
	}
	if c.MaxRequestBodyBytes <= 0 {
		errs = append(errs, errors.New("max request body bytes must be positive"))
	}
	if err := validateURL("public URL", c.PublicURL); err != nil {
		errs = append(errs, err)
	}
	if err := validateURL("external health URL", c.ExternalHealthURL); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func validateURL(label, raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("%s %q: %w", label, raw, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("%s %q: scheme must be http or https", label, raw)
	}
	if u.Host == "" {
		return fmt.Errorf("%s %q: host is empty", label, raw)
	}
	return nil
}
