package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLoadEnvFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "forja-agent.env")
	content := `# comment
FORJA_AGENT_TOKEN = "abc123"
FORGEJO_URL=https://git.example/git
KOMODO_TOKEN='quoted'
EMPTY=
NO_EQUALS_LINE
`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	env, err := LoadEnvFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if env["FORJA_AGENT_TOKEN"] != "abc123" {
		t.Fatalf("token = %q", env["FORJA_AGENT_TOKEN"])
	}
	if env["FORGEJO_URL"] != "https://git.example/git" {
		t.Fatalf("url = %q", env["FORGEJO_URL"])
	}
	if env["KOMODO_TOKEN"] != "quoted" {
		t.Fatalf("komodo token = %q", env["KOMODO_TOKEN"])
	}
	if _, exists := env["NO_EQUALS_LINE"]; exists {
		t.Fatal("line without '=' must be ignored")
	}
}

func TestLoadEnvFileMissingIsNotAnError(t *testing.T) {
	env, err := LoadEnvFile(filepath.Join(t.TempDir(), "absent.env"))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(env) != 0 {
		t.Fatalf("expected empty map, got %v", env)
	}
}

func TestFromEnvPrecedenceAndDefaults(t *testing.T) {
	file := map[string]string{
		"FORJA_AGENT_TOKEN":     "from-file",
		"FORJA_AGENT_PORT":      "18095",
		"FORJA_ALLOWED_CLIENT":  "10.62.92.7;10.62.91.3|10.62.91.5",
		"FORGEJO_URL":           "https://git.example/git/",
		"FORGEJO_PRIVATE":       "false",
		"FORJA_IDENTITY_MODE":   "disabled",
		"FORJA_REQUEST_TIMEOUT": "45s",
	}
	environ := func(key string) string {
		switch key {
		case "FORJA_AGENT_TOKEN":
			return "from-env"
		case "FORJA_AGENT_HOST":
			return "10.62.91.2"
		}
		return ""
	}
	cfg, err := FromEnv(file, environ)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Token != "from-env" {
		t.Fatalf("environment must win over file: %q", cfg.Token)
	}
	if cfg.Addr != "10.62.91.2:18095" {
		t.Fatalf("addr = %q", cfg.Addr)
	}
	if cfg.PrivateURL != "http://127.0.0.1:18095" {
		t.Fatalf("private url = %q", cfg.PrivateURL)
	}
	if cfg.Forgejo.URL != "https://git.example/git" {
		t.Fatalf("forgejo url = %q", cfg.Forgejo.URL)
	}
	if cfg.Forgejo.Private {
		t.Fatal("FORGEJO_PRIVATE=false must be honoured")
	}
	if cfg.Forgejo.Prefix != "cloudif-" || cfg.Forgejo.Owner != "cloudif" {
		t.Fatalf("defaults not applied: %+v", cfg.Forgejo)
	}
	if cfg.RequestTimeout != 45*time.Second {
		t.Fatalf("timeout = %s", cfg.RequestTimeout)
	}
	want := []string{"127.0.0.1", "::1", "10.62.92.7", "10.62.91.3", "10.62.91.5"}
	if len(cfg.AllowedClients) != len(want) {
		t.Fatalf("allowed = %v", cfg.AllowedClients)
	}
	for index, value := range want {
		if cfg.AllowedClients[index] != value {
			t.Fatalf("allowed[%d] = %q, want %q", index, cfg.AllowedClients[index], value)
		}
	}
	if cfg.IdentityMode != "disabled" {
		t.Fatalf("identity mode = %q", cfg.IdentityMode)
	}
}

func TestKomodoAgentURLFallsBackToWebhook(t *testing.T) {
	file := map[string]string{"FORJA_AGENT_TOKEN": "t"}
	environ := func(key string) string {
		if key == "KOMODO_WEBHOOK_URL" {
			return "http://10.62.91.2:18098/komodo/project/ensure"
		}
		return ""
	}
	cfg, err := FromEnv(file, environ)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Komodo.AgentURL != "http://10.62.91.2:18098/komodo/project/ensure" {
		t.Fatalf("agent url = %q", cfg.Komodo.AgentURL)
	}
}

func TestValidateRejects(t *testing.T) {
	base := Config{
		Addr: "10.62.91.2:18095", MaxBodyBytes: 1024, ArtifactMaxBytes: 2048, ArchiveMaxBytes: 4096,
		ImportMaxBytes: 8192, FileopsDir: "/var/lib/cloudif/forja-agent/fileops",
		RequestTimeout: time.Second, IntegrationTimeout: time.Second, ShutdownTimeout: time.Second,
		IdentityMode: "docker-exec",
	}
	if err := base.Validate(); err != nil {
		t.Fatalf("base config must be valid: %v", err)
	}
	tests := []struct {
		name   string
		mutate func(*Config)
	}{
		{"empty addr", func(c *Config) { c.Addr = "" }},
		{"bad addr", func(c *Config) { c.Addr = "no-port" }},
		{"zero timeout", func(c *Config) { c.RequestTimeout = 0 }},
		{"zero body", func(c *Config) { c.MaxBodyBytes = 0 }},
		{"bad identity", func(c *Config) { c.IdentityMode = "http" }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cfg := base
			test.mutate(&cfg)
			if err := cfg.Validate(); err == nil {
				t.Fatal("expected validation error")
			}
		})
	}
}

func TestValidateAllowsEmptyToken(t *testing.T) {
	cfg := Config{
		Addr: "0.0.0.0:18095", MaxBodyBytes: 1024, ArtifactMaxBytes: 2048, ArchiveMaxBytes: 4096,
		ImportMaxBytes: 8192, FileopsDir: "/var/lib/cloudif/forja-agent/fileops",
		RequestTimeout: time.Second, IntegrationTimeout: time.Second, ShutdownTimeout: time.Second,
		IdentityMode: "docker-exec",
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("empty token must start (fail closed at auth, not at boot): %v", err)
	}
}
