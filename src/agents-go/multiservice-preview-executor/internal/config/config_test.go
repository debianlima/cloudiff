package config

import (
	"path/filepath"
	"testing"
	"time"
)

func env(values map[string]string) func(string) string {
	return func(key string) string { return values[key] }
}

func TestLoadDefaults(t *testing.T) {
	cfg, err := Load(env(nil))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Host != "10.62.91.2" || cfg.Port != 18227 {
		t.Fatalf("unexpected bind defaults: %s:%d", cfg.Host, cfg.Port)
	}
	if cfg.StatePath != "/var/lib/cloudif/multiservice-preview-executor/previews.json" {
		t.Fatalf("unexpected state path: %s", cfg.StatePath)
	}
	if cfg.BridgeRoot != "/var/lib/cloudif/multiservice-preview-executor/workspace-bridges" {
		t.Fatalf("unexpected bridge root: %s", cfg.BridgeRoot)
	}
	if cfg.MaxConcurrentCreates != 4 {
		t.Fatalf("unexpected concurrency default: %d", cfg.MaxConcurrentCreates)
	}
	if cfg.ProbeTimeout != 75*time.Second || cfg.ExpireInterval != 10*time.Second {
		t.Fatalf("unexpected duration defaults: %s %s", cfg.ProbeTimeout, cfg.ExpireInterval)
	}
	if cfg.ReadHeaderTimeout != 10*time.Second || cfg.ShutdownTimeout != 30*time.Second {
		t.Fatalf("unexpected server timeouts: %s %s", cfg.ReadHeaderTimeout, cfg.ShutdownTimeout)
	}
	if len(cfg.Warnings) != 0 {
		t.Fatalf("unexpected warnings: %v", cfg.Warnings)
	}
}

func TestLoadOverrides(t *testing.T) {
	cfg, err := Load(env(map[string]string{
		"CLOUDIF_MULTISERVICE_PREVIEW_EXECUTOR_HOST": "127.0.0.1",
		"CLOUDIF_MULTISERVICE_PREVIEW_EXECUTOR_PORT": "19000",
		"CLOUDIF_PREVIEW_EXECUTOR_TOKEN":             "secret-token",
		"CLOUDIF_PREVIEW_EXECUTOR_STATE":             "/tmp/previews.json",
		"DOCKER_HOST":                                "unix:///run/docker.sock",
		"CLOUDIF_PREVIEW_WORKSPACE_BRIDGE_DIR":       "/srv/cloudif/bridges",
		"CLOUDIF_PREVIEW_MAX_CONCURRENT_CREATES":     "0",
		"CLOUDIF_PREVIEW_PROBE_TIMEOUT_SECONDS":      "30",
		"CLOUDIF_PREVIEW_EXPIRE_INTERVAL_SECONDS":    "5",
		"CLOUDIF_PREVIEW_STATE_RETENTION_HOURS":      "24",
	}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Host != "127.0.0.1" || cfg.Port != 19000 || cfg.Token != "secret-token" {
		t.Fatalf("unexpected overrides: %+v", cfg)
	}
	if cfg.StatePath != "/tmp/previews.json" || cfg.DockerHost != "unix:///run/docker.sock" {
		t.Fatalf("unexpected paths: %+v", cfg)
	}
	if cfg.BridgeRoot != "/srv/cloudif/bridges" {
		t.Fatalf("bridge root override not applied: %q", cfg.BridgeRoot)
	}
	if cfg.MaxConcurrentCreates != 0 {
		t.Fatalf("0 must disable the semaphore, got %d", cfg.MaxConcurrentCreates)
	}
	if cfg.ProbeTimeout != 30*time.Second || cfg.ExpireInterval != 5*time.Second || cfg.StateRetention != 24*time.Hour {
		t.Fatalf("unexpected durations: %+v", cfg)
	}
}

func TestLoadRejectsInvalidValues(t *testing.T) {
	cases := map[string]string{
		"CLOUDIF_MULTISERVICE_PREVIEW_EXECUTOR_PORT": "not-a-port",
		"CLOUDIF_PREVIEW_MAX_CONCURRENT_CREATES":     "-1",
		"CLOUDIF_PREVIEW_PROBE_TIMEOUT_SECONDS":      "0",
		"CLOUDIF_PREVIEW_EXPIRE_INTERVAL_SECONDS":    "9999",
		"CLOUDIF_PREVIEW_STATE_RETENTION_HOURS":      "0",
	}
	for key, value := range cases {
		if _, err := Load(env(map[string]string{key: value})); err == nil {
			t.Fatalf("%s=%q must be rejected", key, value)
		}
	}
}

func TestLoadLegacyDatabaseVariableMapsToJSONState(t *testing.T) {
	legacy := filepath.Join("var", "lib", "cloudif", "multiservice-preview-executor", "previews.db")
	cfg, err := Load(env(map[string]string{"CLOUDIF_PREVIEW_EXECUTOR_DB": legacy}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := filepath.Join(filepath.Dir(legacy), "previews.json")
	if cfg.StatePath != want {
		t.Fatalf("state path = %q, want %q", cfg.StatePath, want)
	}
	if len(cfg.Warnings) != 1 {
		t.Fatalf("expected one migration warning, got %v", cfg.Warnings)
	}
}
