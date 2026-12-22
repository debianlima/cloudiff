// Package config resolves the executor's runtime configuration from the
// environment. No secret ever lives in code: the bearer token is read from
// CLOUDIF_MULTISERVICE_DEPLOYMENT_EXECUTOR_TOKEN and the process refuses to
// start without it, matching the reference implementation.
package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// Config is the resolved process configuration.
type Config struct {
	Host string
	Port int
	// Token is the internal bearer secret. Never logged, never serialised.
	Token string
	// StatePath is the JSON state document (no SQLite in this migration).
	StatePath string
	// StateDSN, when set, selects the shared Postgres backend instead of the
	// JSON document. The wire contract does not change.
	StateDSN string
	// TLSCert/TLSKey, when both are set, make the server terminate TLS 1.2+.
	TLSCert string
	TLSKey  string
	// RunDir receives short-lived env files (0700, files 0600).
	RunDir string
	// BridgeRoot holds rendered nginx.conf files per bridge container.
	BridgeRoot string
	// SnapshotRoot holds compose/preview snapshot payloads.
	SnapshotRoot string
	// RuntimeRoot holds restored bind mounts per deployment.
	RuntimeRoot string
	// PreviewDataRoot is one of the authorised preview bind roots.
	PreviewDataRoot string

	SnapshotMaxBytes     int64
	ArchiveAttempts      int
	ArchiveRetryDelay    time.Duration
	HealthTimeout        time.Duration
	HealthPollInterval   time.Duration
	ReconfigureTimeout   time.Duration
	MaxConcurrentDeploys int
}

const (
	defaultHost           = "10.62.91.2"
	defaultPort           = 18230
	defaultStateDir       = "/var/lib/cloudif/multiservice-deployment-executor"
	defaultRunDir         = "/run/cloudif-multiservice-deployment"
	defaultBridgeDir      = "/var/lib/cloudif/multiservice-deployment-executor/bridges"
	defaultSnapshotDir    = "/var/lib/cloudif/multiservice-deployment-executor/compose-snapshots"
	defaultRuntimeDir     = "/var/lib/cloudif/multiservice-deployment-executor/compose-runtime"
	defaultPreviewDataDir = "/srv/cloudif/preview-data"
)

// Load reads the process environment and validates mandatory values.
func Load() (Config, error) { return LoadFrom(os.Getenv) }

// LoadFrom resolves the configuration from an explicit lookup, so tests and the
// boot/shutdown suite can exercise the refusal paths without touching the real
// environment.
func LoadFrom(getenv func(string) string) (Config, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	lookup := func(key string) string { return strings.TrimSpace(getenv(key)) }
	cfg := Config{
		Host:                 envString(lookup, "CLOUDIF_MULTISERVICE_DEPLOYMENT_EXECUTOR_HOST", defaultHost),
		Port:                 envInt(lookup, "CLOUDIF_MULTISERVICE_DEPLOYMENT_EXECUTOR_PORT", defaultPort),
		Token:                lookup("CLOUDIF_MULTISERVICE_DEPLOYMENT_EXECUTOR_TOKEN"),
		StatePath:            envString(lookup, "CLOUDIF_MULTISERVICE_DEPLOYMENT_STATE_PATH", defaultStateDir+"/state.json"),
		StateDSN:             lookup("CLOUDIF_MULTISERVICE_DEPLOYMENT_STATE_DSN"),
		TLSCert:              lookup("CLOUDIF_MULTISERVICE_DEPLOYMENT_TLS_CERT"),
		TLSKey:               lookup("CLOUDIF_MULTISERVICE_DEPLOYMENT_TLS_KEY"),
		RunDir:               envString(lookup, "CLOUDIF_MULTISERVICE_DEPLOYMENT_RUN_DIR", defaultRunDir),
		BridgeRoot:           envString(lookup, "CLOUDIF_MULTISERVICE_DEPLOYMENT_BRIDGE_DIR", defaultBridgeDir),
		SnapshotRoot:         envString(lookup, "CLOUDIF_COMPOSE_SNAPSHOT_ROOT", defaultSnapshotDir),
		RuntimeRoot:          envString(lookup, "CLOUDIF_COMPOSE_RUNTIME_ROOT", defaultRuntimeDir),
		PreviewDataRoot:      envString(lookup, "CLOUDIF_PREVIEW_DATA_ROOT", defaultPreviewDataDir),
		SnapshotMaxBytes:     envInt64(lookup, "CLOUDIF_COMPOSE_SNAPSHOT_MAX_BYTES", 16*1024*1024*1024),
		ArchiveAttempts:      clampInt(envInt(lookup, "CLOUDIF_SNAPSHOT_ARCHIVE_ATTEMPTS", 3), 1, 5),
		ArchiveRetryDelay:    time.Duration(clampFloat(envFloat(lookup, "CLOUDIF_SNAPSHOT_ARCHIVE_RETRY_DELAY_SECONDS", 1.0), 0, 5) * float64(time.Second)),
		HealthTimeout:        time.Duration(envInt(lookup, "CLOUDIF_DEPLOYMENT_HEALTH_TIMEOUT_SECONDS", 900)) * time.Second,
		HealthPollInterval:   time.Duration(envInt(lookup, "CLOUDIF_DEPLOYMENT_HEALTH_POLL_MILLISECONDS", 2000)) * time.Millisecond,
		ReconfigureTimeout:   time.Duration(envInt(lookup, "CLOUDIF_DEPLOYMENT_RECONFIGURE_TIMEOUT_SECONDS", 900)) * time.Second,
		MaxConcurrentDeploys: clampInt(envInt(lookup, "CLOUDIF_DEPLOYMENT_MAX_CONCURRENT", 2), 1, 16),
	}
	if cfg.Token == "" {
		return Config{}, fmt.Errorf("missing CLOUDIF_MULTISERVICE_DEPLOYMENT_EXECUTOR_TOKEN")
	}
	if cfg.Port < 1 || cfg.Port > 65535 {
		return Config{}, fmt.Errorf("invalid port %d", cfg.Port)
	}
	if cfg.StatePath == "" && cfg.StateDSN == "" {
		return Config{}, fmt.Errorf("invalid empty state path")
	}
	if (cfg.TLSCert == "") != (cfg.TLSKey == "") {
		return Config{}, fmt.Errorf("TLS requires both CLOUDIF_MULTISERVICE_DEPLOYMENT_TLS_CERT and CLOUDIF_MULTISERVICE_DEPLOYMENT_TLS_KEY")
	}
	return cfg, nil
}

// Addr is the listen address for http.Server.
func (c Config) Addr() string {
	return fmt.Sprintf("%s:%d", c.Host, c.Port)
}

func envString(lookup func(string) string, key, fallback string) string {
	if value := lookup(key); value != "" {
		return value
	}
	return fallback
}

func envInt(lookup func(string) string, key string, fallback int) int {
	raw := lookup(key)
	if raw == "" {
		return fallback
	}
	value, err := strconv.Atoi(raw)
	if err != nil {
		return fallback
	}
	return value
}

func envInt64(lookup func(string) string, key string, fallback int64) int64 {
	raw := lookup(key)
	if raw == "" {
		return fallback
	}
	value, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return fallback
	}
	return value
}

func envFloat(lookup func(string) string, key string, fallback float64) float64 {
	raw := lookup(key)
	if raw == "" {
		return fallback
	}
	value, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return fallback
	}
	return value
}

func clampInt(value, min, max int) int {
	if value < min {
		return min
	}
	if value > max {
		return max
	}
	return value
}

func clampFloat(value, min, max float64) float64 {
	if value < min {
		return min
	}
	if value > max {
		return max
	}
	return value
}
