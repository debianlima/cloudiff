package preview

import (
	"flag"
	"testing"
	"time"
)

func envMap(values map[string]string) func(string) string {
	return func(key string) string { return values[key] }
}

func TestConfigDefaults(t *testing.T) {
	cfg, err := ConfigFromEnv(envMap(nil))
	if err != nil {
		t.Fatalf("ConfigFromEnv: %v", err)
	}
	if cfg.Addr != "10.62.91.2:18215" {
		t.Errorf("addr = %q", cfg.Addr)
	}
	if cfg.Token != "" {
		t.Errorf("token = %q", cfg.Token)
	}
	if cfg.DockerEndpoint != DefaultDockerEndpoint {
		t.Errorf("docker = %q", cfg.DockerEndpoint)
	}
	if cfg.Network != DefaultNetwork {
		t.Errorf("network = %q", cfg.Network)
	}
	if cfg.PublicBaseURL != DefaultPublicBaseURL {
		t.Errorf("public base = %q", cfg.PublicBaseURL)
	}
	if len(cfg.Projects) != 3 || cfg.Projects[0] != DefaultProjects[0] {
		t.Errorf("projects = %v", cfg.Projects)
	}
	if cfg.MaxBodyBytes != DefaultMaxBodyBytes || cfg.MaxConcurrentPreviews != DefaultMaxConcurrentPreviews {
		t.Errorf("limits = %d/%d", cfg.MaxBodyBytes, cfg.MaxConcurrentPreviews)
	}
	if cfg.ShutdownTimeout != DefaultShutdownTimeout || cfg.DockerCreateTimeout != DefaultDockerCreateTimeout {
		t.Errorf("timeouts = %s/%s", cfg.ShutdownTimeout, cfg.DockerCreateTimeout)
	}
}

func TestConfigLegacyTokenNameWins(t *testing.T) {
	cfg, err := ConfigFromEnv(envMap(map[string]string{
		"CLOUDIF_PREVIEW_EXECUTOR_TOKEN":  "legacy-token",
		"CLOUDIFF_PREVIEW_EXECUTOR_TOKEN": "new-token",
	}))
	if err != nil {
		t.Fatalf("ConfigFromEnv: %v", err)
	}
	if cfg.Token != "legacy-token" {
		t.Errorf("token = %q", cfg.Token)
	}

	cfg, err = ConfigFromEnv(envMap(map[string]string{
		"CLOUDIFF_PREVIEW_EXECUTOR_TOKEN": "new-token",
	}))
	if err != nil {
		t.Fatalf("ConfigFromEnv: %v", err)
	}
	if cfg.Token != "new-token" {
		t.Errorf("token alias = %q", cfg.Token)
	}
}

func TestConfigEnvOverrides(t *testing.T) {
	cfg, err := ConfigFromEnv(envMap(map[string]string{
		"CLOUDIFF_PREVIEW_EXECUTOR_ADDR":                  "127.0.0.1:18231",
		"CLOUDIFF_PREVIEW_EXECUTOR_NETWORK":               "preview-test",
		"CLOUDIFF_PREVIEW_EXECUTOR_PUBLIC_BASE_URL":       "https://example.test/",
		"CLOUDIFF_PREVIEW_EXECUTOR_STATE_FILE":            "/tmp/previews.json",
		"CLOUDIFF_PREVIEW_EXECUTOR_PROJECTS":              "alpha-proj, beta-proj",
		"CLOUDIFF_PREVIEW_EXECUTOR_MAX_BODY_BYTES":        "2048",
		"CLOUDIFF_PREVIEW_EXECUTOR_MAX_CONCURRENT":        "2",
		"CLOUDIFF_PREVIEW_EXECUTOR_SHUTDOWN_TIMEOUT":      "5s",
		"CLOUDIFF_PREVIEW_EXECUTOR_READ_HEADER_TIMEOUT":   "1s",
		"CLOUDIFF_PREVIEW_EXECUTOR_DOCKER_CREATE_TIMEOUT": "30s",
		"CLOUDIFF_PREVIEW_EXECUTOR_DOCKER_QUERY_TIMEOUT":  "3s",
	}))
	if err != nil {
		t.Fatalf("ConfigFromEnv: %v", err)
	}
	if cfg.Addr != "127.0.0.1:18231" || cfg.Network != "preview-test" {
		t.Errorf("addr/network = %q/%q", cfg.Addr, cfg.Network)
	}
	if cfg.StateFile != "/tmp/previews.json" {
		t.Errorf("state file = %q", cfg.StateFile)
	}
	if len(cfg.Projects) != 2 || cfg.Projects[1] != "beta-proj" {
		t.Errorf("projects = %v", cfg.Projects)
	}
	if cfg.MaxBodyBytes != 2048 || cfg.MaxConcurrentPreviews != 2 {
		t.Errorf("limits = %d/%d", cfg.MaxBodyBytes, cfg.MaxConcurrentPreviews)
	}
	if cfg.ShutdownTimeout != 5*time.Second || cfg.DockerQueryTimeout != 3*time.Second {
		t.Errorf("timeouts = %s/%s", cfg.ShutdownTimeout, cfg.DockerQueryTimeout)
	}
}

func TestConfigRejectsInvalidValues(t *testing.T) {
	base := testConfig()
	cases := []struct {
		name string
		edit func(*Config)
	}{
		{"empty addr", func(c *Config) { c.Addr = "" }},
		{"bad addr", func(c *Config) { c.Addr = "127.0.0.1" }},
		{"bad base url", func(c *Config) { c.PublicBaseURL = "ftp://x" }},
		{"no projects", func(c *Config) { c.Projects = nil }},
		{"bad project", func(c *Config) { c.Projects = []string{"Bom Dia"} }},
		{"body too small", func(c *Config) { c.MaxBodyBytes = 512 }},
		{"concurrency zero", func(c *Config) { c.MaxConcurrentPreviews = 0 }},
		{"negative timeout", func(c *Config) { c.DockerCreateTimeout = -time.Second }},
		{"empty network", func(c *Config) { c.Network = "" }},
		{"empty docker", func(c *Config) { c.DockerEndpoint = "" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := base
			tc.edit(&cfg)
			if err := cfg.Validate(); err == nil {
				t.Fatalf("expected validation error for %s", tc.name)
			}
		})
	}
}

func TestConfigFromEnvRejectsBadDuration(t *testing.T) {
	_, err := ConfigFromEnv(envMap(map[string]string{
		"CLOUDIFF_PREVIEW_EXECUTOR_SHUTDOWN_TIMEOUT": "soon",
	}))
	if err == nil {
		t.Fatal("expected error")
	}
}

func TestConfigRegisterFlags(t *testing.T) {
	cfg := testConfig()
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	cfg.RegisterFlags(fs)
	if err := fs.Parse([]string{"-addr", "127.0.0.1:19999", "-max-concurrent", "3", "-token", "abc"}); err != nil {
		t.Fatalf("parse: %v", err)
	}
	if cfg.Addr != "127.0.0.1:19999" || cfg.MaxConcurrentPreviews != 3 || cfg.Token != "abc" {
		t.Errorf("cfg = %+v", cfg)
	}
}
