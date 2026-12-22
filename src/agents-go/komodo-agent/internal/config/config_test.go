package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func clearConfigEnv(t *testing.T) {
	t.Helper()
	for _, k := range append(knownKeys, "KOMODO_AGENT_ENV_FILE") {
		if v, ok := os.LookupEnv(k); ok {
			value := v
			key := k
			t.Cleanup(func() { _ = os.Setenv(key, value) })
			_ = os.Unsetenv(k)
		}
	}
}

func writeEnv(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "komodo-agent.env")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadPrecedenceAndSecrets(t *testing.T) {
	clearConfigEnv(t)
	path := writeEnv(t, `
# comment
export KOMODO_AGENT_PORT=19000
KOMODO_API_KEY=file-key
KOMODO_API_SECRET="file-secret"
KOMODO_AGENT_TOKEN='file-token'
KOMODO_AGENT_STATE=jsonl
KOMODO_AGENT_AUDIT_PATH=/tmp/audit.jsonl
KOMODO_AGENT_AUTH_MODE=strict
`)
	t.Setenv("KOMODO_AGENT_ENV_FILE", path)
	t.Setenv("KOMODO_AGENT_PORT", "19001")
	t.Setenv("KOMODO_API_KEY", "env-key")

	cfg, _, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Port != 19001 {
		t.Fatalf("port = %d, want process env 19001", cfg.Port)
	}
	if cfg.Komodo.APIKey.Reveal() != "env-key" {
		t.Fatalf("api key = %q, want env-key", cfg.Komodo.APIKey.Reveal())
	}
	if cfg.Komodo.APISecret.Reveal() != "file-secret" {
		t.Fatalf("api secret = %q", cfg.Komodo.APISecret.Reveal())
	}
	if cfg.AgentToken.Reveal() != "file-token" {
		t.Fatalf("agent token not read from file")
	}
	if cfg.Komodo.AuthMethod() != "api_key" {
		t.Fatalf("auth method = %q", cfg.Komodo.AuthMethod())
	}
	if cfg.State.Mode != StateJSONL || cfg.State.AuditPath != "/tmp/audit.jsonl" {
		t.Fatalf("state = %+v", cfg.State)
	}
	if got := fmt.Sprintf("%v", cfg.AgentToken); strings.Contains(got, "file-token") {
		t.Fatalf("secret leaked through fmt: %s", got)
	}
	if !strings.Contains(cfg.AgentToken.String(), "redacted") {
		t.Fatalf("secret not marked redacted: %s", cfg.AgentToken)
	}
}

func TestAuthMethodPrecedence(t *testing.T) {
	cases := []struct {
		name string
		k    Komodo
		want string
	}{
		{"none", Komodo{}, "none"},
		{"token", Komodo{Token: "t"}, "bearer_token"},
		{"key only", Komodo{APIKey: "k"}, "none"},
		{"key and secret", Komodo{APIKey: "k", APISecret: "s"}, "api_key"},
		{"key and secret win", Komodo{APIKey: "k", APISecret: "s", Token: "t"}, "api_key"},
	}
	for _, tc := range cases {
		if got := tc.k.AuthMethod(); got != tc.want {
			t.Errorf("%s: got %q want %q", tc.name, got, tc.want)
		}
	}
}

func TestLoadWarningsAreSecretFree(t *testing.T) {
	clearConfigEnv(t)
	t.Setenv("KOMODO_AGENT_ENV_FILE", filepath.Join(t.TempDir(), "missing.env"))
	cfg, warnings, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.AuthMode != AuthStrict {
		t.Fatalf("default auth mode = %q", cfg.AuthMode)
	}
	if len(warnings) < 3 {
		t.Fatalf("warnings = %v, want at least token/publication/executor", warnings)
	}
	joined := warnings.String()
	for _, needle := range []string{"KOMODO_AGENT_TOKEN", "KOMODO_PUBLICATION_TOKEN", "CLOUDIF_MULTISERVICE_DEPLOYMENT_EXECUTOR_TOKEN"} {
		if !strings.Contains(joined, needle) {
			t.Errorf("warning missing %s: %s", needle, joined)
		}
	}
}

func TestValidateRejectsBadValues(t *testing.T) {
	cases := map[string]func(*Config){
		"port":       func(c *Config) { c.Port = 0 },
		"auth mode":  func(c *Config) { c.AuthMode = "open" },
		"state mode": func(c *Config) { c.State.Mode = "sqlite" },
		"pg dsn":     func(c *Config) { c.State.Mode = StatePostgres; c.State.DSN = "" },
		"pg driver":  func(c *Config) { c.State.Mode = StatePostgres; c.State.DSN = "postgres://x"; c.State.Driver = "" },
		"core url":   func(c *Config) { c.Komodo.CoreURL = "ftp://x" },
		"url creds":  func(c *Config) { c.Komodo.CoreURL = "http://user:" + "pass@10.0.0.1:9120" },
		"read path":  func(c *Config) { c.Komodo.ReadPath = "read" },
		"max body":   func(c *Config) { c.Limits.MaxBody = 10 },
		"timeout":    func(c *Config) { c.Limits.RequestTimeout = 0 },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			clearConfigEnv(t)
			cfg := defaults()
			mutate(cfg)
			if err := cfg.validate(); err == nil {
				t.Fatalf("validate accepted %+v", cfg)
			}
		})
	}
}

func TestLoadRejectsMalformedRawValues(t *testing.T) {
	cases := []string{
		"KOMODO_AGENT_PORT=18O98\n",
		"KOMODO_AGENT_REQUEST_TIMEOUT=30\n",
		"KOMODO_AGENT_METRICS_ENABLED=maybe\n",
	}
	for _, body := range cases {
		clearConfigEnv(t)
		path := writeEnv(t, body)
		t.Setenv("KOMODO_AGENT_ENV_FILE", path)
		if _, _, err := Load(); err == nil {
			t.Fatalf("Load accepted %q", body)
		}
	}
}

func TestEnvFileParserHandlesQuotesAndJunk(t *testing.T) {
	path := writeEnv(t, "A=1\nB = \"two\"\n'C'=3\nD='four'\n#E=5\nF\n\nG=a=b\n")
	got, err := readEnvFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got["A"] != "1" || got["B"] != "two" || got["D"] != "four" || got["G"] != "a=b" {
		t.Fatalf("parsed = %#v", got)
	}
	if _, ok := got["F"]; ok {
		t.Fatalf("line without '=' should be ignored")
	}
}
