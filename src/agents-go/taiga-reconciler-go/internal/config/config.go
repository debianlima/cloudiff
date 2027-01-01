// Package config reads the environment of the former Python
// cloudif-taiga-reconciler (v0.4.1). The four legacy variables keep their
// exact names, defaults and empty-string semantics; the remaining knobs are
// additive and default to the values hard-coded in the Python source.
package config

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// ErrMissingToken is returned when TAIGA_RECONCILER_TOKEN is empty. The
// Python service refuses to start with "TAIGA_RECONCILER_TOKEN missing".
var ErrMissingToken = errors.New("TAIGA_RECONCILER_TOKEN missing")

// Defaults from taiga-reconciler.py (lines 5-8) and its subprocess timeouts.
const (
	DefaultHost             = "10.62.91.5"
	DefaultPort             = 19010
	DefaultContainer        = "taiga-current-taiga-back-1"
	DefaultDockerBinary     = "docker"
	DefaultReconcileTimeout = 120 * time.Second
	DefaultGrantTimeout     = 60 * time.Second
	DefaultDeleteTimeout    = 120 * time.Second
	DefaultSummaryTimeout   = 120 * time.Second
	DefaultShutdownTimeout  = 10 * time.Second
)

// Config is the resolved runtime configuration.
type Config struct {
	Host             string
	Port             int
	Token            string
	Container        string
	DockerBinary     string
	ReconcileTimeout time.Duration
	GrantTimeout     time.Duration
	DeleteTimeout    time.Duration
	SummaryTimeout   time.Duration
	ShutdownTimeout  time.Duration
}

// Load resolves the configuration from the process environment.
func Load() (Config, error) {
	host := envOr("TAIGA_RECONCILER_HOST", DefaultHost)

	portRaw := envOr("TAIGA_RECONCILER_PORT", strconv.Itoa(DefaultPort))
	port, err := strconv.Atoi(strings.TrimSpace(portRaw))
	if err != nil {
		return Config{}, fmt.Errorf("invalid TAIGA_RECONCILER_PORT %q: must be an integer", portRaw)
	}

	// Python checks `if not TOKEN` after binding the constants; an empty
	// variable and an unset variable are both rejected.
	token := envOr("TAIGA_RECONCILER_TOKEN", "")
	if token == "" {
		return Config{}, ErrMissingToken
	}

	cfg := Config{
		Host:             host,
		Port:             port,
		Token:            token,
		Container:        envOr("TAIGA_BACK_CONTAINER", DefaultContainer),
		DockerBinary:     envOr("TAIGA_RECONCILER_DOCKER", DefaultDockerBinary),
		ReconcileTimeout: DefaultReconcileTimeout,
		GrantTimeout:     DefaultGrantTimeout,
		DeleteTimeout:    DefaultDeleteTimeout,
		SummaryTimeout:   DefaultSummaryTimeout,
		ShutdownTimeout:  DefaultShutdownTimeout,
	}

	timeouts := []struct {
		name     string
		target   *time.Duration
		fallback time.Duration
	}{
		{"TAIGA_RECONCILER_RECONCILE_TIMEOUT", &cfg.ReconcileTimeout, DefaultReconcileTimeout},
		{"TAIGA_RECONCILER_GRANT_TIMEOUT", &cfg.GrantTimeout, DefaultGrantTimeout},
		{"TAIGA_RECONCILER_DELETE_TIMEOUT", &cfg.DeleteTimeout, DefaultDeleteTimeout},
		{"TAIGA_RECONCILER_SUMMARY_TIMEOUT", &cfg.SummaryTimeout, DefaultSummaryTimeout},
		{"TAIGA_RECONCILER_SHUTDOWN_TIMEOUT", &cfg.ShutdownTimeout, DefaultShutdownTimeout},
	}
	for _, t := range timeouts {
		raw, ok := os.LookupEnv(t.name)
		if !ok {
			continue
		}
		d, err := time.ParseDuration(strings.TrimSpace(raw))
		if err != nil || d <= 0 {
			return Config{}, fmt.Errorf("invalid %s %q: must be a positive duration", t.name, raw)
		}
		*t.target = d
	}

	return cfg, nil
}

// envOr mirrors os.environ.get(name, fallback): an explicitly set empty value
// is returned as empty instead of falling back.
func envOr(name, fallback string) string {
	if v, ok := os.LookupEnv(name); ok {
		return v
	}
	return fallback
}
