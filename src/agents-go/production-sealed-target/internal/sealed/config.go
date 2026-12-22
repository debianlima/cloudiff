// Package sealed implements the CloudIFF production sealed target: a small
// HTTP process that publishes the sealed state document on port 18218 and
// refuses every effect. It is a wire-compatible Go replacement for the
// 19-line Python service of the same name.
package sealed

import (
	"errors"
	"flag"
	"fmt"
	"net"
	"strings"
	"time"
)

const (
	// ServiceName is the identifier returned by every response.
	ServiceName = "production-sealed-target"
	// ProjectSlug is the single tenant served by this target. It is fixed in
	// the legacy Python and in the sealed state document.
	ProjectSlug = "atalhos-cloudif-iff1860746"
	// DefaultAddr is the legacy bind address and port.
	DefaultAddr = "10.62.91.2:18218"
	// DefaultStatePath is the sealed state document written by the platform.
	DefaultStatePath = "/var/lib/cloudif/production-sealed-target/state.json"
	// DefaultShutdownTimeout is the drain deadline required by ADR-0001.
	DefaultShutdownTimeout = 30 * time.Second
	// DefaultReadHeaderTimeout bounds slow-header clients.
	DefaultReadHeaderTimeout = 5 * time.Second
	// minTokenLen rejects trivially guessable opt-in tokens.
	minTokenLen = 16
	// maxStateBytes bounds the state document read. The legacy Python had no
	// bound; 256 KiB is far above the observed document and keeps a corrupt
	// or replaced file from exhausting memory.
	maxStateBytes = 256 << 10
)

// Version is the build version, overridable with
// -ldflags "-X cloudiff.local/agents/production-sealed-target/internal/sealed.Version=<v>".
var Version = "0.1.0"

// Config is the runtime configuration. Zero values are not valid; start from
// ConfigFromEnv and then allow flags to override.
type Config struct {
	Addr              string
	StatePath         string
	Token             string
	ShutdownTimeout   time.Duration
	ReadHeaderTimeout time.Duration
}

// ConfigFromEnv resolves configuration from the process environment,
// preserving the legacy defaults (10.62.91.2:18218 and the root-owned
// state.json path).
func ConfigFromEnv(getenv func(string) string) (Config, error) {
	cfg := Config{
		Addr:      envOr(getenv, "CLOUDIFF_SEALED_ADDR", DefaultAddr),
		StatePath: envOr(getenv, "CLOUDIFF_SEALED_STATE_FILE", DefaultStatePath),
		Token:     strings.TrimSpace(getenv("CLOUDIFF_SEALED_TOKEN")),
	}
	var err error
	if cfg.ShutdownTimeout, err = envDuration(getenv, "CLOUDIFF_SEALED_SHUTDOWN_TIMEOUT", DefaultShutdownTimeout); err != nil {
		return Config{}, err
	}
	if cfg.ReadHeaderTimeout, err = envDuration(getenv, "CLOUDIFF_SEALED_READ_HEADER_TIMEOUT", DefaultReadHeaderTimeout); err != nil {
		return Config{}, err
	}
	return cfg, cfg.Validate()
}

// RegisterFlags binds the configuration to a flag set. Current values are the
// defaults, so environment configuration wins unless a flag is passed.
func (c *Config) RegisterFlags(fs *flag.FlagSet) {
	fs.StringVar(&c.Addr, "addr", c.Addr, "TCP listen address (env CLOUDIFF_SEALED_ADDR)")
	fs.StringVar(&c.StatePath, "state-file", c.StatePath, "sealed state document (env CLOUDIFF_SEALED_STATE_FILE)")
	fs.StringVar(&c.Token, "token", c.Token, "optional bearer token for GET /v1/status (env CLOUDIFF_SEALED_TOKEN)")
	fs.DurationVar(&c.ShutdownTimeout, "shutdown-timeout", c.ShutdownTimeout, "graceful drain deadline on SIGTERM (env CLOUDIFF_SEALED_SHUTDOWN_TIMEOUT)")
	fs.DurationVar(&c.ReadHeaderTimeout, "read-header-timeout", c.ReadHeaderTimeout, "HTTP header read deadline (env CLOUDIFF_SEALED_READ_HEADER_TIMEOUT)")
}

// Validate rejects configurations that would silently change the contract.
func (c Config) Validate() error {
	if strings.TrimSpace(c.Addr) == "" {
		return errors.New("sealed: empty listen address")
	}
	if _, _, err := net.SplitHostPort(c.Addr); err != nil {
		return fmt.Errorf("sealed: invalid listen address %q: %w", c.Addr, err)
	}
	if strings.TrimSpace(c.StatePath) == "" {
		return errors.New("sealed: empty state path")
	}
	if c.ShutdownTimeout <= 0 {
		return fmt.Errorf("sealed: shutdown timeout must be positive, got %s", c.ShutdownTimeout)
	}
	if c.ReadHeaderTimeout <= 0 {
		return fmt.Errorf("sealed: read header timeout must be positive, got %s", c.ReadHeaderTimeout)
	}
	if c.Token != "" && len(c.Token) < minTokenLen {
		return fmt.Errorf("sealed: opt-in token must be at least %d bytes", minTokenLen)
	}
	return nil
}

func envOr(getenv func(string) string, key, def string) string {
	if v := strings.TrimSpace(getenv(key)); v != "" {
		return v
	}
	return def
}

func envDuration(getenv func(string) string, key string, def time.Duration) (time.Duration, error) {
	raw := strings.TrimSpace(getenv(key))
	if raw == "" {
		return def, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("sealed: invalid %s=%q: %w", key, raw, err)
	}
	return d, nil
}
