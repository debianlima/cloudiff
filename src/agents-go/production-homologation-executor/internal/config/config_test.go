package config

import (
	"strings"
	"testing"
	"time"
)

func env(values map[string]string) func(string) string {
	return func(key string) string { return values[key] }
}

func TestLoadDefaultsMatchProduction(t *testing.T) {
	cfg, err := Load(env(nil))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Bind != "10.62.91.2:18217" {
		t.Fatalf("bind = %q", cfg.Bind)
	}
	if cfg.ProjectSlug != "atalhos-cloudif-iff1860746" {
		t.Fatalf("slug = %q", cfg.ProjectSlug)
	}
	if cfg.Network != "cloudif-publications" {
		t.Fatalf("network = %q", cfg.Network)
	}
	if cfg.Alias != "cloudif-prod-homologation" {
		t.Fatalf("alias = %q", cfg.Alias)
	}
	if cfg.StatePath != "/var/lib/cloudif/production-homologation/state.json" {
		t.Fatalf("state path = %q", cfg.StatePath)
	}
	if cfg.DockerBin != "docker" {
		t.Fatalf("docker bin = %q", cfg.DockerBin)
	}
	if cfg.DeployTimeout != 3*time.Minute || cfg.RollbackTimeout != 2*time.Minute {
		t.Fatalf("timeouts = %s/%s", cfg.DeployTimeout, cfg.RollbackTimeout)
	}
	if cfg.MaxBodyBytes != 64<<10 {
		t.Fatalf("max body = %d", cfg.MaxBodyBytes)
	}
	if cfg.TokenConfigured() {
		t.Fatal("token configured by default")
	}
}

func TestLoadOverrides(t *testing.T) {
	cfg, err := Load(env(map[string]string{
		EnvToken:             "abc",
		EnvBind:              "127.0.0.1:18217",
		EnvStatePath:         "/tmp/state.json",
		EnvProjectSlug:       "lab-slug",
		EnvNetwork:           "lab-net",
		EnvAlias:             "lab-alias",
		EnvDockerBin:         "/usr/bin/docker",
		EnvDeployTimeout:     "90s",
		EnvRollbackTimeout:   "45s",
		EnvDockerTimeout:     "10s",
		EnvSmokeTimeout:      "3s",
		EnvSettleAfterStart:  "0s",
		EnvSettleAfterSwitch: "0s",
		EnvShutdownTimeout:   "5s",
		EnvMaxBodyBytes:      "1024",
		EnvReadyTimeout:      "1s",
		EnvSmokePort:         "9090",
		EnvLogLevel:          "DEBUG",
	}))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !cfg.TokenConfigured() || cfg.Bind != "127.0.0.1:18217" || cfg.DeployTimeout != 90*time.Second {
		t.Fatalf("cfg = %+v", cfg)
	}
	if cfg.MaxBodyBytes != 1024 || cfg.LogLevel != "debug" || cfg.SmokePort != "9090" {
		t.Fatalf("cfg = %+v", cfg)
	}
}

func TestLoadRejectsInvalidValues(t *testing.T) {
	cases := []map[string]string{
		{EnvBind: "no-port"},
		{EnvBind: "10.62.91.2:"},
		{EnvDeployTimeout: "soon"},
		{EnvMaxBodyBytes: "-1"},
		{EnvMaxBodyBytes: "many"},
		{EnvLogLevel: "verbose"},
		{EnvDockerBin: "   "},
		{EnvStatePath: "  "},
		{EnvDeployTimeout: "-5s"},
		{EnvSmokePort: "http"},
		{EnvSmokePort: "70000"},
	}
	for _, values := range cases {
		if _, err := Load(env(values)); err == nil {
			t.Fatalf("expected error for %v", values)
		}
	}
}

func TestRedactedHidesToken(t *testing.T) {
	cfg, err := Load(env(map[string]string{EnvToken: "super-secret"}))
	if err != nil {
		t.Fatal(err)
	}
	got := cfg.Redacted()
	if strings.Contains(got, "super-secret") {
		t.Fatalf("token leaked in Redacted(): %s", got)
	}
	if !strings.Contains(got, "token_configured=true") {
		t.Fatalf("Redacted() = %s", got)
	}
}

func TestDefaultStatePath(t *testing.T) {
	if !strings.HasSuffix(DefaultStatePath(), "/production-homologation/state.json") {
		t.Fatalf("DefaultStatePath = %q", DefaultStatePath())
	}
}
