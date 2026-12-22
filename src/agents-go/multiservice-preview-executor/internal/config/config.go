// Package config loads the executor configuration from environment variables.
// Names are preserved from the legacy unit so the systemd EnvironmentFile can
// be reused during cutover. No secret value is ever logged.
package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Config is the runtime configuration of the executor.
type Config struct {
	Host                 string
	Port                 int
	Token                string
	StatePath            string
	DockerHost           string
	MaxConcurrentCreates int
	ProbeTimeout         time.Duration
	ExpireInterval       time.Duration
	StateRetention       time.Duration
	ReadHeaderTimeout    time.Duration
	ShutdownTimeout      time.Duration
	// StrictPayload rejects payloads carrying contract extensions this build
	// does not implement (CONTRACT.md §10). It exists to gate the cutover: with
	// it on, a broker that still sends runtime_variables/generated_secrets/
	// mongo fails loudly instead of getting a preview without them.
	StrictPayload bool
	// BridgeRoot is the host directory of the public workspace bridges
	// (rendered nginx.conf + preview.json per bridge).
	BridgeRoot string
	Warnings   []string
}

// Load reads configuration through getenv. It never reads secrets from files
// or command-line arguments.
func Load(getenv func(string) string) (Config, error) {
	cfg := Config{
		Host:                 "10.62.91.2",
		Port:                 18227,
		StatePath:            "/var/lib/cloudif/multiservice-preview-executor/previews.json",
		MaxConcurrentCreates: 4,
		ProbeTimeout:         75 * time.Second,
		ExpireInterval:       10 * time.Second,
		StateRetention:       168 * time.Hour,
		ReadHeaderTimeout:    10 * time.Second,
		ShutdownTimeout:      30 * time.Second,
		BridgeRoot:           "/var/lib/cloudif/multiservice-preview-executor/workspace-bridges",
	}
	if value := strings.TrimSpace(getenv("CLOUDIF_MULTISERVICE_PREVIEW_EXECUTOR_HOST")); value != "" {
		cfg.Host = value
	}
	if value := strings.TrimSpace(getenv("CLOUDIF_MULTISERVICE_PREVIEW_EXECUTOR_PORT")); value != "" {
		port, err := strconv.Atoi(value)
		if err != nil || port < 1 || port > 65535 {
			return Config{}, fmt.Errorf("config: CLOUDIF_MULTISERVICE_PREVIEW_EXECUTOR_PORT %q is not a valid port", value)
		}
		cfg.Port = port
	}
	cfg.Token = strings.TrimSpace(getenv("CLOUDIF_PREVIEW_EXECUTOR_TOKEN"))
	if value := strings.TrimSpace(getenv("CLOUDIF_PREVIEW_EXECUTOR_STATE")); value != "" {
		cfg.StatePath = value
	} else if legacy := strings.TrimSpace(getenv("CLOUDIF_PREVIEW_EXECUTOR_DB")); legacy != "" {
		// The legacy unit points at previews.db. The migration does not create
		// SQLite; keep the same directory but use the JSON state document.
		cfg.StatePath = filepath.Join(filepath.Dir(legacy), "previews.json")
		cfg.Warnings = append(cfg.Warnings, "CLOUDIF_PREVIEW_EXECUTOR_DB is set; using JSON state at "+cfg.StatePath+" (no SQLite is created)")
	}
	cfg.DockerHost = strings.TrimSpace(getenv("DOCKER_HOST"))
	if value := strings.TrimSpace(getenv("CLOUDIF_PREVIEW_WORKSPACE_BRIDGE_DIR")); value != "" {
		// Same variable as the u47 release, so the systemd EnvironmentFile is
		// reused unchanged during cutover.
		cfg.BridgeRoot = value
	}
	if value := strings.TrimSpace(getenv("CLOUDIF_PREVIEW_MAX_CONCURRENT_CREATES")); value != "" {
		n, err := strconv.Atoi(value)
		if err != nil || n < 0 {
			return Config{}, fmt.Errorf("config: CLOUDIF_PREVIEW_MAX_CONCURRENT_CREATES %q must be an integer >= 0", value)
		}
		cfg.MaxConcurrentCreates = n
	}
	if value := strings.TrimSpace(getenv("CLOUDIF_PREVIEW_PROBE_TIMEOUT_SECONDS")); value != "" {
		n, err := strconv.Atoi(value)
		if err != nil || n < 1 || n > 600 {
			return Config{}, fmt.Errorf("config: CLOUDIF_PREVIEW_PROBE_TIMEOUT_SECONDS %q must be 1..600", value)
		}
		cfg.ProbeTimeout = time.Duration(n) * time.Second
	}
	if value := strings.TrimSpace(getenv("CLOUDIF_PREVIEW_EXPIRE_INTERVAL_SECONDS")); value != "" {
		n, err := strconv.Atoi(value)
		if err != nil || n < 1 || n > 3600 {
			return Config{}, fmt.Errorf("config: CLOUDIF_PREVIEW_EXPIRE_INTERVAL_SECONDS %q must be 1..3600", value)
		}
		cfg.ExpireInterval = time.Duration(n) * time.Second
	}
	if value := strings.TrimSpace(getenv("CLOUDIF_PREVIEW_STATE_RETENTION_HOURS")); value != "" {
		n, err := strconv.Atoi(value)
		if err != nil || n < 1 {
			return Config{}, fmt.Errorf("config: CLOUDIF_PREVIEW_STATE_RETENTION_HOURS %q must be an integer >= 1", value)
		}
		cfg.StateRetention = time.Duration(n) * time.Hour
	}
	if value := strings.TrimSpace(getenv("CLOUDIF_PREVIEW_STRICT_PAYLOAD")); value != "" {
		parsed, ok := parseBool(value)
		if !ok {
			return Config{}, fmt.Errorf("config: CLOUDIF_PREVIEW_STRICT_PAYLOAD %q is not a boolean", value)
		}
		cfg.StrictPayload = parsed
	}
	if cfg.StrictPayload {
		cfg.Warnings = append(cfg.Warnings,
			"CLOUDIF_PREVIEW_STRICT_PAYLOAD is on: payloads carrying u47 contract extensions are rejected with 422 unsupported_contract_field")
	}
	return cfg, nil
}

// parseBool accepts the spellings an operator is likely to put in an
// EnvironmentFile.
func parseBool(value string) (bool, bool) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "1", "true", "yes", "on":
		return true, true
	case "0", "false", "no", "off":
		return false, true
	default:
		return false, false
	}
}

// LoadEnv is Load with os.Getenv.
func LoadEnv() (Config, error) { return Load(os.Getenv) }
