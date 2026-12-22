// Package config loads the executor configuration from the environment.
// Secrets are read from env only and never logged.
package config

import (
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	"cloudiff.dev/agents/production-homologation-executor/internal/domain"
)

// Environment variable names. Only the token is secret.
const (
	EnvToken              = "CLOUDIF_PRODUCTION_HOMOLOGATION_TOKEN"
	EnvBind               = "CLOUDIF_HOMOLOGATION_BIND"
	EnvStatePath          = "CLOUDIF_HOMOLOGATION_STATE_PATH"
	EnvProjectSlug        = "CLOUDIF_HOMOLOGATION_PROJECT_SLUG"
	EnvNetwork            = "CLOUDIF_HOMOLOGATION_NETWORK"
	EnvAlias              = "CLOUDIF_HOMOLOGATION_ALIAS"
	EnvDockerBin          = "CLOUDIF_HOMOLOGATION_DOCKER_BIN"
	EnvDeployTimeout      = "CLOUDIF_HOMOLOGATION_DEPLOY_TIMEOUT"
	EnvRollbackTimeout    = "CLOUDIF_HOMOLOGATION_ROLLBACK_TIMEOUT"
	EnvDockerTimeout      = "CLOUDIF_HOMOLOGATION_DOCKER_TIMEOUT"
	EnvSmokeTimeout       = "CLOUDIF_HOMOLOGATION_SMOKE_TIMEOUT"
	EnvSettleAfterStart   = "CLOUDIF_HOMOLOGATION_SETTLE_AFTER_START"
	EnvSettleAfterSwitch  = "CLOUDIF_HOMOLOGATION_SETTLE_AFTER_SWITCH"
	EnvShutdownTimeout    = "CLOUDIF_HOMOLOGATION_SHUTDOWN_TIMEOUT"
	EnvMaxBodyBytes       = "CLOUDIF_HOMOLOGATION_MAX_BODY_BYTES"
	EnvReadyTimeout       = "CLOUDIF_HOMOLOGATION_READY_TIMEOUT"
	EnvSmokePort          = "CLOUDIF_HOMOLOGATION_SMOKE_PORT"
	EnvLogLevel           = "CLOUDIF_HOMOLOGATION_LOG_LEVEL"
	defaultBind           = "10.62.91.2:18217"
	defaultStatePath      = "/var/lib/cloudif/production-homologation/state.json"
	defaultSmokePort      = "8080"
	defaultMaxBodyBytes   = int64(64 << 10)
	defaultLogLevelString = "info"
)

// Config is the fully validated runtime configuration.
type Config struct {
	Bind              string
	Token             string
	StatePath         string
	ProjectSlug       string
	Network           string
	Alias             string
	DockerBin         string
	DeployTimeout     time.Duration
	RollbackTimeout   time.Duration
	DockerTimeout     time.Duration
	SmokeTimeout      time.Duration
	SettleAfterStart  time.Duration
	SettleAfterSwitch time.Duration
	ShutdownTimeout   time.Duration
	ReadyTimeout      time.Duration
	MaxBodyBytes      int64
	SmokePort         string
	LogLevel          string
}

// TokenConfigured reports whether an auth token was provided. An empty token
// is allowed at startup but makes every protected route return 401.
func (c Config) TokenConfigured() bool { return c.Token != "" }

// DefaultStatePath returns the production state.json location.
func DefaultStatePath() string { return defaultStatePath }

// Redacted describes the config for logs without the token.
func (c Config) Redacted() string {
	return fmt.Sprintf(
		"bind=%s state_path=%s project_slug=%s network=%s alias=%s token_configured=%t deploy_timeout=%s",
		c.Bind, c.StatePath, c.ProjectSlug, c.Network, c.Alias, c.TokenConfigured(), c.DeployTimeout,
	)
}

// Load reads and validates the configuration. getenv is normally
// os.Getenv; tests inject a map lookup.
func Load(getenv func(string) string) (Config, error) {
	if getenv == nil {
		return Config{}, errors.New("config: nil getenv")
	}
	cfg := Config{
		Bind:        value(getenv, EnvBind, defaultBind),
		Token:       getenv(EnvToken),
		StatePath:   value(getenv, EnvStatePath, defaultStatePath),
		ProjectSlug: value(getenv, EnvProjectSlug, domain.DefaultProjectSlug),
		Network:     value(getenv, EnvNetwork, domain.DefaultNetwork),
		Alias:       value(getenv, EnvAlias, domain.DefaultAlias),
		DockerBin:   value(getenv, EnvDockerBin, "docker"),
		SmokePort:   value(getenv, EnvSmokePort, defaultSmokePort),
		LogLevel:    strings.ToLower(value(getenv, EnvLogLevel, defaultLogLevelString)),
	}

	var err error
	if cfg.DeployTimeout, err = duration(getenv, EnvDeployTimeout, 3*time.Minute); err != nil {
		return Config{}, err
	}
	if cfg.RollbackTimeout, err = duration(getenv, EnvRollbackTimeout, 2*time.Minute); err != nil {
		return Config{}, err
	}
	if cfg.DockerTimeout, err = duration(getenv, EnvDockerTimeout, 45*time.Second); err != nil {
		return Config{}, err
	}
	if cfg.SmokeTimeout, err = duration(getenv, EnvSmokeTimeout, 10*time.Second); err != nil {
		return Config{}, err
	}
	if cfg.SettleAfterStart, err = duration(getenv, EnvSettleAfterStart, 2*time.Second); err != nil {
		return Config{}, err
	}
	if cfg.SettleAfterSwitch, err = duration(getenv, EnvSettleAfterSwitch, time.Second); err != nil {
		return Config{}, err
	}
	if cfg.ShutdownTimeout, err = duration(getenv, EnvShutdownTimeout, 20*time.Second); err != nil {
		return Config{}, err
	}
	if cfg.ReadyTimeout, err = duration(getenv, EnvReadyTimeout, 3*time.Second); err != nil {
		return Config{}, err
	}
	if cfg.MaxBodyBytes, err = int64Value(getenv, EnvMaxBodyBytes, defaultMaxBodyBytes); err != nil {
		return Config{}, err
	}
	if err := cfg.validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func (c Config) validate() error {
	if host, port, err := net.SplitHostPort(c.Bind); err != nil {
		return fmt.Errorf("%s=%q is not host:port: %w", EnvBind, c.Bind, err)
	} else if host == "" || port == "" {
		return fmt.Errorf("%s=%q must include a host and a port", EnvBind, c.Bind)
	}
	if strings.TrimSpace(c.StatePath) == "" {
		return fmt.Errorf("%s must not be empty", EnvStatePath)
	}
	if strings.TrimSpace(c.ProjectSlug) == "" {
		return fmt.Errorf("%s must not be empty", EnvProjectSlug)
	}
	if strings.TrimSpace(c.Network) == "" {
		return fmt.Errorf("%s must not be empty", EnvNetwork)
	}
	if strings.TrimSpace(c.Alias) == "" {
		return fmt.Errorf("%s must not be empty", EnvAlias)
	}
	if strings.TrimSpace(c.DockerBin) == "" {
		return fmt.Errorf("%s must not be empty", EnvDockerBin)
	}
	if strings.TrimSpace(c.SmokePort) == "" {
		return fmt.Errorf("%s must not be empty", EnvSmokePort)
	}
	if port, err := strconv.Atoi(c.SmokePort); err != nil || port < 1 || port > 65535 {
		return fmt.Errorf("%s=%q must be a TCP port", EnvSmokePort, c.SmokePort)
	}
	for _, d := range []struct {
		name string
		v    time.Duration
	}{
		{EnvDeployTimeout, c.DeployTimeout},
		{EnvRollbackTimeout, c.RollbackTimeout},
		{EnvDockerTimeout, c.DockerTimeout},
		{EnvSmokeTimeout, c.SmokeTimeout},
		{EnvSettleAfterStart, c.SettleAfterStart},
		{EnvSettleAfterSwitch, c.SettleAfterSwitch},
		{EnvShutdownTimeout, c.ShutdownTimeout},
		{EnvReadyTimeout, c.ReadyTimeout},
	} {
		if d.v < 0 {
			return fmt.Errorf("%s must not be negative", d.name)
		}
	}
	if c.MaxBodyBytes <= 0 {
		return fmt.Errorf("%s must be positive", EnvMaxBodyBytes)
	}
	switch c.LogLevel {
	case "debug", "info", "warn", "error":
	default:
		return fmt.Errorf("%s must be one of debug|info|warn|error", EnvLogLevel)
	}
	return nil
}

func value(getenv func(string) string, key, fallback string) string {
	// An unset/empty variable falls back; a whitespace-only value is kept so
	// validation reports it instead of silently substituting the default.
	if v := getenv(key); v != "" {
		return v
	}
	return fallback
}

func duration(getenv func(string) string, key string, fallback time.Duration) (time.Duration, error) {
	raw := strings.TrimSpace(getenv(key))
	if raw == "" {
		return fallback, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("%s=%q: %w", key, raw, err)
	}
	return d, nil
}

func int64Value(getenv func(string) string, key string, fallback int64) (int64, error) {
	raw := strings.TrimSpace(getenv(key))
	if raw == "" {
		return fallback, nil
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%s=%q: %w", key, raw, err)
	}
	return v, nil
}
