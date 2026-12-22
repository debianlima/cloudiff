// Package config loads komodo-agent configuration from an EnvironmentFile and
// the process environment. Process environment always wins over the file so the
// agent can be staged with systemd drop-ins without editing the managed file.
package config

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// AuthMode selects how the agent token gate behaves.
type AuthMode string

const (
	// AuthStrict requires KOMODO_AGENT_TOKEN on every non-liveness route.
	// Protected routes fail closed (503 auth_not_configured) when the token is
	// missing. This is the default and the recommended cutover mode.
	AuthStrict AuthMode = "strict"
	// AuthCompat preserves the legacy komodo-agent behaviour for read-only
	// routes (public on the private bind address) while still requiring a token
	// for any mutating route. It exists only to shorten the cutover window.
	AuthCompat AuthMode = "compat"
)

// StateMode selects the durable audit backend. SQLite is intentionally not an
// option: the legacy SQLite file stays read-only until it is exported.
type StateMode string

const (
	StateAuto     StateMode = "auto"
	StateMemory   StateMode = "memory"
	StateJSONL    StateMode = "jsonl"
	StatePostgres StateMode = "postgres"
)

// Secret keeps a credential out of logs and fmt output.
type Secret string

// String implements fmt.Stringer without revealing the value.
func (s Secret) String() string { return redacted(s) }

// GoString implements fmt.GoStringer without revealing the value.
func (s Secret) GoString() string { return redacted(s) }

// Reveal returns the raw secret. Call it only at the point of use.
func (s Secret) Reveal() string { return string(s) }

// Configured reports whether a non-empty secret was supplied.
func (s Secret) Configured() bool { return strings.TrimSpace(string(s)) != "" }

func redacted(s Secret) string {
	if !s.Configured() {
		return "<unset>"
	}
	sum := sha256.Sum256([]byte(s))
	return "<redacted:" + hex.EncodeToString(sum[:4]) + ">"
}

// Komodo holds the Komodo core endpoint and credentials.
type Komodo struct {
	CoreURL      string
	ReadPath     string
	WritePath    string
	ExecutePath  string
	APIKey       Secret
	APISecret    Secret
	Token        Secret
	MethodConfig string
	Timeout      time.Duration
	ReadRetries  int
	InsecureTLS  bool
}

// AuthMethod describes which credential pair is active.
func (k Komodo) AuthMethod() string {
	if k.APIKey.Configured() && k.APISecret.Configured() {
		return "api_key"
	}
	if k.Token.Configured() {
		return "bearer_token"
	}
	return "none"
}

// Forgejo holds the read-only Git client configuration.
type Forgejo struct {
	URL     string
	Token   Secret
	Timeout time.Duration
}

// ExecutorProxy configures the /cloudif/executor gateway.
type ExecutorProxy struct {
	Target  string
	MaxBody int64
}

// State configures the audit store.
type State struct {
	Mode      StateMode
	DSN       Secret
	Driver    string
	AuditPath string
}

// Limits holds HTTP safety limits.
type Limits struct {
	MaxBody         int64
	RequestTimeout  time.Duration
	ShutdownTimeout time.Duration
}

// Config is the fully resolved agent configuration.
type Config struct {
	EnvFile string

	Host string
	Port int

	AuthMode         AuthMode
	AgentToken       Secret
	PublicationToken Secret
	ExecutorToken    Secret

	Komodo        Komodo
	Forgejo       Forgejo
	ExecutorProxy ExecutorProxy
	State         State
	Limits        Limits

	MetricsEnabled    bool
	LogLevel          string
	AuthProbeInterval time.Duration
}

// Warnings are non-fatal configuration findings that must be visible at start
// and in /readyz.
type Warnings []string

func (w Warnings) String() string { return strings.Join(w, "; ") }

// Load resolves configuration. The returned warnings never contain secret
// values.
func Load() (*Config, Warnings, error) {
	cfg := defaults()
	if v := strings.TrimSpace(os.Getenv("KOMODO_AGENT_ENV_FILE")); v != "" {
		cfg.EnvFile = v
	}

	fileValues, err := readEnvFile(cfg.EnvFile)
	if err != nil {
		return nil, nil, err
	}
	// Merge with process environment taking precedence, then apply in a fixed
	// order so canonical credentials win over bootstrap aliases.
	values := map[string]string{}
	for k, v := range fileValues {
		values[k] = v
	}
	for _, k := range knownKeys {
		if v, ok := os.LookupEnv(k); ok {
			values[k] = v
		}
	}
	if err := validateRawValues(values); err != nil {
		return nil, nil, err
	}
	for _, k := range knownKeys {
		if v, ok := values[k]; ok {
			apply(cfg, k, v)
		}
	}

	var warnings Warnings
	if err := cfg.validate(); err != nil {
		return nil, warnings, err
	}
	warnings = cfg.warnings()
	return cfg, warnings, nil
}

func defaults() *Config {
	auditPath := "/var/lib/cloudiff/komodo-agent/audit.jsonl"
	if runtime.GOOS == "windows" {
		base := os.Getenv("LOCALAPPDATA")
		if base == "" {
			base = os.TempDir()
		}
		auditPath = filepath.Join(base, "cloudiff", "komodo-agent", "audit.jsonl")
	}
	return &Config{
		EnvFile:  "/etc/cloudif/komodo-agent.env",
		Host:     "127.0.0.1", // safer than the legacy 10.62.91.2 default; production sets it explicitly
		Port:     18098,
		AuthMode: AuthStrict,
		Komodo: Komodo{
			CoreURL:     "http://10.62.91.2:9120",
			ReadPath:    "/read",
			WritePath:   "/write",
			ExecutePath: "/execute",
			Timeout:     45 * time.Second,
			ReadRetries: 1,
		},
		Forgejo: Forgejo{
			URL:     "https://cloudiff.duckdns.org/git",
			Timeout: 30 * time.Second,
		},
		ExecutorProxy: ExecutorProxy{
			Target:  "http://10.62.91.2:18230",
			MaxBody: 2 * 1024 * 1024,
		},
		State: State{
			Mode:      StateAuto,
			Driver:    "pgx",
			AuditPath: auditPath,
		},
		Limits: Limits{
			MaxBody:         2 * 1024 * 1024,
			RequestTimeout:  60 * time.Second,
			ShutdownTimeout: 30 * time.Second,
		},
		MetricsEnabled:    true,
		LogLevel:          "info",
		AuthProbeInterval: 60 * time.Second,
	}
}

var knownKeys = []string{
	"KOMODO_AGENT_HOST",
	"KOMODO_AGENT_PORT",
	"KOMODO_AGENT_TOKEN",
	"KOMODO_AGENT_AUTH_MODE",
	"KOMODO_PUBLICATION_TOKEN",
	"CLOUDIF_MULTISERVICE_DEPLOYMENT_EXECUTOR_TOKEN",
	"CLOUDIF_MULTISERVICE_EXECUTOR_PROXY_TARGET",
	"KOMODO_CORE_URL",
	"KOMODO_READ_ENDPOINT",
	"KOMODO_WRITE_ENDPOINT",
	"KOMODO_EXECUTE_ENDPOINT",
	"KOMODO_API_KEY",
	"KOMODO_API_SECRET",
	"KOMODO_API_TOKEN",
	"KOMODO_AUTH_METHOD",
	"KOMODO_BOOTSTRAP_API_KEY",
	"KOMODO_BOOTSTRAP_API_SECRET",
	"KOMODO_BOOTSTRAP_TOKEN",
	"KOMODO_AGENT_TLS_INSECURE_SKIP_VERIFY",
	"KOMODO_AGENT_STATE",
	"KOMODO_AGENT_STATE_DSN",
	"KOMODO_AGENT_STATE_DRIVER",
	"KOMODO_AGENT_AUDIT_PATH",
	"KOMODO_AGENT_MAX_BODY_BYTES",
	"KOMODO_AGENT_REQUEST_TIMEOUT",
	"KOMODO_AGENT_SHUTDOWN_TIMEOUT",
	"KOMODO_AGENT_AUTH_PROBE_INTERVAL",
	"KOMODO_AGENT_METRICS_ENABLED",
	"KOMODO_AGENT_LOG_LEVEL",
	"FORGEJO_URL",
	"FORGEJO_TOKEN",
}

func validateRawValues(values map[string]string) error {
	for _, key := range []string{"KOMODO_AGENT_PORT", "KOMODO_AGENT_MAX_BODY_BYTES"} {
		v, ok := values[key]
		if !ok || strings.TrimSpace(v) == "" {
			continue
		}
		if _, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64); err != nil {
			return fmt.Errorf("%s must be an integer, got %q", key, v)
		}
	}
	for _, key := range []string{
		"KOMODO_AGENT_REQUEST_TIMEOUT",
		"KOMODO_AGENT_SHUTDOWN_TIMEOUT",
		"KOMODO_AGENT_AUTH_PROBE_INTERVAL",
	} {
		v, ok := values[key]
		if !ok || strings.TrimSpace(v) == "" {
			continue
		}
		if _, err := time.ParseDuration(strings.TrimSpace(v)); err != nil {
			return fmt.Errorf("%s must be a Go duration (e.g. 30s), got %q", key, v)
		}
	}
	for _, key := range []string{
		"KOMODO_AGENT_TLS_INSECURE_SKIP_VERIFY",
		"KOMODO_AGENT_METRICS_ENABLED",
	} {
		v, ok := values[key]
		if !ok || strings.TrimSpace(v) == "" {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "1", "0", "true", "false", "yes", "no", "on", "off", "sim", "nao", "não":
		default:
			return fmt.Errorf("%s must be a boolean, got %q", key, v)
		}
	}
	return nil
}

func apply(c *Config, key, value string) {
	value = strings.TrimSpace(value)
	switch key {
	case "KOMODO_AGENT_HOST":
		c.Host = value
	case "KOMODO_AGENT_PORT":
		if n, err := strconv.Atoi(value); err == nil {
			c.Port = n
		}
	case "KOMODO_AGENT_TOKEN":
		c.AgentToken = Secret(value)
	case "KOMODO_AGENT_AUTH_MODE":
		c.AuthMode = AuthMode(strings.ToLower(value))
	case "KOMODO_PUBLICATION_TOKEN":
		c.PublicationToken = Secret(value)
	case "CLOUDIF_MULTISERVICE_DEPLOYMENT_EXECUTOR_TOKEN":
		c.ExecutorToken = Secret(value)
	case "CLOUDIF_MULTISERVICE_EXECUTOR_PROXY_TARGET":
		c.ExecutorProxy.Target = value
	case "KOMODO_CORE_URL":
		c.Komodo.CoreURL = value
	case "KOMODO_READ_ENDPOINT":
		c.Komodo.ReadPath = value
	case "KOMODO_WRITE_ENDPOINT":
		c.Komodo.WritePath = value
	case "KOMODO_EXECUTE_ENDPOINT":
		c.Komodo.ExecutePath = value
	case "KOMODO_API_KEY", "KOMODO_BOOTSTRAP_API_KEY":
		if c.Komodo.APIKey == "" {
			c.Komodo.APIKey = Secret(value)
		}
	case "KOMODO_API_SECRET", "KOMODO_BOOTSTRAP_API_SECRET":
		if c.Komodo.APISecret == "" {
			c.Komodo.APISecret = Secret(value)
		}
	case "KOMODO_API_TOKEN", "KOMODO_BOOTSTRAP_TOKEN":
		if c.Komodo.Token == "" {
			c.Komodo.Token = Secret(value)
		}
	case "KOMODO_AUTH_METHOD":
		c.Komodo.MethodConfig = value
	case "KOMODO_AGENT_TLS_INSECURE_SKIP_VERIFY":
		c.Komodo.InsecureTLS = parseBool(value)
	case "KOMODO_AGENT_STATE":
		c.State.Mode = StateMode(strings.ToLower(value))
	case "KOMODO_AGENT_STATE_DSN":
		c.State.DSN = Secret(value)
	case "KOMODO_AGENT_STATE_DRIVER":
		c.State.Driver = value
	case "KOMODO_AGENT_AUDIT_PATH":
		c.State.AuditPath = value
	case "KOMODO_AGENT_MAX_BODY_BYTES":
		if n, err := strconv.ParseInt(value, 10, 64); err == nil {
			c.Limits.MaxBody = n
			c.ExecutorProxy.MaxBody = n
		}
	case "KOMODO_AGENT_REQUEST_TIMEOUT":
		if d, err := time.ParseDuration(value); err == nil {
			c.Limits.RequestTimeout = d
		}
	case "KOMODO_AGENT_SHUTDOWN_TIMEOUT":
		if d, err := time.ParseDuration(value); err == nil {
			c.Limits.ShutdownTimeout = d
		}
	case "KOMODO_AGENT_AUTH_PROBE_INTERVAL":
		if d, err := time.ParseDuration(value); err == nil {
			c.AuthProbeInterval = d
		}
	case "KOMODO_AGENT_METRICS_ENABLED":
		c.MetricsEnabled = parseBool(value)
	case "KOMODO_AGENT_LOG_LEVEL":
		c.LogLevel = strings.ToLower(value)
	case "FORGEJO_URL":
		c.Forgejo.URL = value
	case "FORGEJO_TOKEN":
		c.Forgejo.Token = Secret(value)
	}
}

func parseBool(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "on", "sim":
		return true
	default:
		return false
	}
}

func (c *Config) validate() error {
	if strings.TrimSpace(c.Host) == "" {
		return errors.New("KOMODO_AGENT_HOST must not be empty")
	}
	if c.Port < 1 || c.Port > 65535 {
		return fmt.Errorf("KOMODO_AGENT_PORT out of range: %d", c.Port)
	}
	switch c.AuthMode {
	case AuthStrict, AuthCompat:
	default:
		return fmt.Errorf("KOMODO_AGENT_AUTH_MODE must be %q or %q, got %q", AuthStrict, AuthCompat, c.AuthMode)
	}
	switch c.State.Mode {
	case StateAuto, StateMemory, StateJSONL, StatePostgres:
	default:
		return fmt.Errorf("KOMODO_AGENT_STATE must be auto|memory|jsonl|postgres, got %q", c.State.Mode)
	}
	if c.State.Mode == StatePostgres && !c.State.DSN.Configured() {
		return errors.New("KOMODO_AGENT_STATE=postgres requires KOMODO_AGENT_STATE_DSN")
	}
	needsPostgres := c.State.Mode == StatePostgres ||
		(c.State.Mode == StateAuto && c.State.DSN.Configured())
	if needsPostgres && strings.TrimSpace(c.State.Driver) == "" {
		return errors.New("PostgreSQL state requires KOMODO_AGENT_STATE_DRIVER")
	}
	if err := validateURL("KOMODO_CORE_URL", c.Komodo.CoreURL); err != nil {
		return err
	}
	if err := validateURL("CLOUDIF_MULTISERVICE_EXECUTOR_PROXY_TARGET", c.ExecutorProxy.Target); err != nil {
		return err
	}
	if err := validateURL("FORGEJO_URL", c.Forgejo.URL); err != nil {
		return err
	}
	for name, p := range map[string]string{
		"KOMODO_READ_ENDPOINT":    c.Komodo.ReadPath,
		"KOMODO_WRITE_ENDPOINT":   c.Komodo.WritePath,
		"KOMODO_EXECUTE_ENDPOINT": c.Komodo.ExecutePath,
	} {
		if !strings.HasPrefix(p, "/") {
			return fmt.Errorf("%s must start with '/': %q", name, p)
		}
	}
	if c.Limits.MaxBody < 1024 {
		return fmt.Errorf("KOMODO_AGENT_MAX_BODY_BYTES too small: %d", c.Limits.MaxBody)
	}
	if c.ExecutorProxy.MaxBody < 1024 {
		return fmt.Errorf("executor proxy body limit too small: %d", c.ExecutorProxy.MaxBody)
	}
	if c.Limits.RequestTimeout <= 0 || c.Limits.ShutdownTimeout <= 0 {
		return errors.New("timeouts must be positive")
	}
	if c.AuthProbeInterval < 5*time.Second {
		return errors.New("KOMODO_AGENT_AUTH_PROBE_INTERVAL must be >= 5s")
	}
	return nil
}

func validateURL(name, raw string) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return fmt.Errorf("%s invalid: %w", name, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("%s must be http(s), got %q", name, raw)
	}
	if u.Host == "" {
		return fmt.Errorf("%s missing host: %q", name, raw)
	}
	if u.User != nil {
		return fmt.Errorf("%s must not embed credentials; use the dedicated token/key settings", name)
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("%s must not contain a query or fragment: %q", name, raw)
	}
	return nil
}

func (c *Config) warnings() Warnings {
	var w Warnings
	if c.AuthMode == AuthStrict && !c.AgentToken.Configured() {
		w = append(w, "KOMODO_AGENT_TOKEN is unset while auth mode is strict: protected routes will answer 503 auth_not_configured")
	}
	if c.AuthMode == AuthCompat {
		w = append(w, "auth mode compat preserves public read-only routes; use only during cutover")
	}
	if !c.PublicationToken.Configured() {
		w = append(w, "KOMODO_PUBLICATION_TOKEN is unset: /komodo/publication/* will answer 503 auth_not_configured")
	}
	if !c.ExecutorToken.Configured() {
		w = append(w, "CLOUDIF_MULTISERVICE_DEPLOYMENT_EXECUTOR_TOKEN is unset: /cloudif/executor/* will answer 503 auth_not_configured")
	}
	if c.Komodo.AuthMethod() == "none" {
		w = append(w, "no Komodo credential configured: /status, /auth/test and /readyz will report komodo auth failure")
	}
	if c.Komodo.InsecureTLS {
		w = append(w, "KOMODO_AGENT_TLS_INSECURE_SKIP_VERIFY=true: Komodo TLS certificates are not verified")
	}
	if c.State.Mode == StateMemory {
		w = append(w, "state=memory is process-local and non-durable: /readyz marks the agent degraded")
	}
	if c.State.Mode == StateJSONL {
		w = append(w, "state=jsonl is a non-authoritative audit fallback: /readyz marks the agent degraded")
	}
	if c.State.Mode == StateAuto && !c.State.DSN.Configured() {
		w = append(w, "state=auto without KOMODO_AGENT_STATE_DSN falls back to the non-authoritative JSONL audit sink")
	}
	return w
}

// readEnvFile parses a systemd-style EnvironmentFile. It accepts KEY=VALUE,
// ignores comments, blank lines and `export` prefixes, and never interpolates.
func readEnvFile(path string) (map[string]string, error) {
	out := map[string]string{}
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return out, nil
		}
		return nil, fmt.Errorf("read env file: %w", err)
	}
	defer f.Close()

	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	line := 0
	for sc.Scan() {
		line++
		text := strings.TrimSpace(sc.Text())
		if text == "" || strings.HasPrefix(text, "#") || strings.HasPrefix(text, ";") {
			continue
		}
		text = strings.TrimPrefix(text, "export ")
		key, value, ok := strings.Cut(text, "=")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		value = strings.TrimSpace(value)
		if len(value) >= 2 {
			if (value[0] == '"' && value[len(value)-1] == '"') || (value[0] == '\'' && value[len(value)-1] == '\'') {
				value = value[1 : len(value)-1]
			}
		}
		if key == "" {
			continue
		}
		out[key] = value
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("read env file %s: %w", path, err)
	}
	return out, nil
}
