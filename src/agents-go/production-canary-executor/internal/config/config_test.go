package config

import (
	"strings"
	"testing"
	"time"
)

func envFrom(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestFromEnvDefaultsMatchPythonConstants(t *testing.T) {
	cfg, err := FromEnv(envFrom(nil))
	if err != nil {
		t.Fatalf("FromEnv: %v", err)
	}
	if cfg.Bind != "10.62.91.2" || cfg.Port != 18219 {
		t.Errorf("bind = %s:%d, want 10.62.91.2:18219", cfg.Bind, cfg.Port)
	}
	if cfg.Slug != "atalhos-cloudif-iff1860746" {
		t.Errorf("slug = %q", cfg.Slug)
	}
	if cfg.Network != "cloudif-production-canary" || cfg.Alias != "cloudif-prod-canary" {
		t.Errorf("network/alias = %q/%q", cfg.Network, cfg.Alias)
	}
	if cfg.StatePath != "/var/lib/cloudif/production-canary/state.json" {
		t.Errorf("state path = %q", cfg.StatePath)
	}
	if cfg.DockerHost != "unix:///var/run/docker.sock" {
		t.Errorf("docker host = %q", cfg.DockerHost)
	}
	if cfg.SettleDelay != 2*time.Second {
		t.Errorf("settle = %v, want 2s (Python time.sleep(2))", cfg.SettleDelay)
	}
	if cfg.Token != "" {
		t.Errorf("token = %q, want empty", cfg.Token)
	}
	if cfg.Addr() != "10.62.91.2:18219" {
		t.Errorf("addr = %q", cfg.Addr())
	}
}

func TestFromEnvOverrides(t *testing.T) {
	cfg, err := FromEnv(envFrom(map[string]string{
		"CLOUDIF_PRODUCTION_CANARY_TOKEN":         "secret-token",
		"CLOUDIF_PRODUCTION_CANARY_BIND":          "127.0.0.1",
		"CLOUDIF_PRODUCTION_CANARY_PORT":          "18299",
		"CLOUDIF_PRODUCTION_CANARY_SLUG":          "outro-projeto",
		"CLOUDIF_PRODUCTION_CANARY_NETWORK":       "net-x",
		"CLOUDIF_PRODUCTION_CANARY_ALIAS":         "alias-x",
		"CLOUDIF_PRODUCTION_CANARY_STATE":         "/tmp/state.json",
		"CLOUDIF_PRODUCTION_CANARY_LOCK_WAIT":     "250ms",
		"CLOUDIF_PRODUCTION_CANARY_SETTLE_DELAY":  "0s",
		"CLOUDIF_PRODUCTION_CANARY_PROBE_TIMEOUT": "3s",
		"CLOUDIF_PRODUCTION_CANARY_READY_TIMEOUT": "500ms",
		"CLOUDIF_PRODUCTION_CANARY_LOG_LEVEL":     "debug",
		"CLOUDIF_DOCKER_HOST":                     "tcp://127.0.0.1:2375",
	}))
	if err != nil {
		t.Fatalf("FromEnv: %v", err)
	}
	if cfg.Addr() != "127.0.0.1:18299" {
		t.Errorf("addr = %q", cfg.Addr())
	}
	if cfg.Slug != "outro-projeto" || cfg.Network != "net-x" || cfg.Alias != "alias-x" {
		t.Errorf("slug/network/alias = %q/%q/%q", cfg.Slug, cfg.Network, cfg.Alias)
	}
	if cfg.StatePath != "/tmp/state.json" {
		t.Errorf("state = %q", cfg.StatePath)
	}
	if cfg.LockWait != 250*time.Millisecond || cfg.ProbeTimeout != 3*time.Second || cfg.ReadyTimeout != 500*time.Millisecond {
		t.Errorf("durations = %v/%v/%v", cfg.LockWait, cfg.ProbeTimeout, cfg.ReadyTimeout)
	}
	if cfg.SettleDelay != 0 {
		t.Errorf("settle = %v, want 0", cfg.SettleDelay)
	}
	if cfg.LogLevel.String() != "DEBUG" {
		t.Errorf("log level = %v", cfg.LogLevel)
	}
	if cfg.DockerHost != "tcp://127.0.0.1:2375" {
		t.Errorf("docker host = %q", cfg.DockerHost)
	}
}

func TestDockerHostFallsBackToDockerHostEnv(t *testing.T) {
	cfg, err := FromEnv(envFrom(map[string]string{"DOCKER_HOST": "tcp://10.0.0.5:2375"}))
	if err != nil {
		t.Fatalf("FromEnv: %v", err)
	}
	if cfg.DockerHost != "tcp://10.0.0.5:2375" {
		t.Errorf("docker host = %q", cfg.DockerHost)
	}
}

func TestFromEnvRejectsBadValues(t *testing.T) {
	cases := map[string]map[string]string{
		"port not int":       {"CLOUDIF_PRODUCTION_CANARY_PORT": "abc"},
		"port zero":          {"CLOUDIF_PRODUCTION_CANARY_PORT": "0"},
		"port too big":       {"CLOUDIF_PRODUCTION_CANARY_PORT": "70000"},
		"bind not ip":        {"CLOUDIF_PRODUCTION_CANARY_BIND": "forja"},
		"slug uppercase":     {"CLOUDIF_PRODUCTION_CANARY_SLUG": "Atalhos"},
		"slug too short":     {"CLOUDIF_PRODUCTION_CANARY_SLUG": "a"},
		"network with slash": {"CLOUDIF_PRODUCTION_CANARY_NETWORK": "net/x"},
		"alias with space":   {"CLOUDIF_PRODUCTION_CANARY_ALIAS": "a b"},
		"empty state":        {"CLOUDIF_PRODUCTION_CANARY_STATE": "   "},
		"bad duration":       {"CLOUDIF_PRODUCTION_CANARY_LOCK_WAIT": "30"},
		"zero mutation":      {"CLOUDIF_PRODUCTION_CANARY_MUTATION_TIMEOUT": "0s"},
		"bad log level":      {"CLOUDIF_PRODUCTION_CANARY_LOG_LEVEL": "trace"},
		"bad body limit":     {"CLOUDIF_PRODUCTION_CANARY_MAX_BODY_BYTES": "-1"},
	}
	for name, env := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := FromEnv(envFrom(env)); err == nil {
				t.Fatalf("FromEnv(%v) accepted an invalid value", env)
			}
		})
	}
}

func TestValidateAllowsLocalhostBind(t *testing.T) {
	cfg := Config{
		Bind: "localhost", Port: 18219, Slug: DefaultSlug, Network: DefaultNetwork, Alias: DefaultAlias,
		StatePath: DefaultStatePath, DockerHost: DefaultDockerHost, MaxBodyBytes: 1,
		LockWait: time.Second, MutationTimeout: time.Second, ProbeTimeout: time.Second,
		ReadyTimeout: time.Second, ShutdownTimeout: time.Second,
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	cfg.Bind = "Not A Host"
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "IP literal") {
		t.Fatalf("Validate error = %v", err)
	}
}
