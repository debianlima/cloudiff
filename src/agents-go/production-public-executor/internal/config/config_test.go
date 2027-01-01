package config

import (
	"log/slog"
	"net"
	"strings"
	"testing"
)

func env(values map[string]string) func(string) string {
	return func(key string) string { return values[key] }
}

func TestLoadDefaults(t *testing.T) {
	cfg, err := Load(env(map[string]string{EnvToken: "secret"}))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.ListenAddr != "10.62.91.2:18220" {
		t.Fatalf("listen = %s", cfg.ListenAddr)
	}
	if cfg.Network != "cloudif-publications" || cfg.Alias != "cloudif-production-active" {
		t.Fatalf("network/alias = %s/%s", cfg.Network, cfg.Alias)
	}
	if cfg.ProjectSlug != "atalhos-cloudif-iff1860746" {
		t.Fatalf("slug = %s", cfg.ProjectSlug)
	}
	if cfg.InternalPort != 8080 || cfg.MaxRequestBodyBytes != 1<<20 {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}
	if cfg.LogLevel != slog.LevelInfo {
		t.Fatalf("level = %v", cfg.LogLevel)
	}
}

func TestLoadRequiresToken(t *testing.T) {
	if _, err := Load(env(nil)); err == nil || !strings.Contains(err.Error(), EnvToken) {
		t.Fatalf("err = %v", err)
	}
	if _, err := Load(env(map[string]string{EnvToken: "   "})); err == nil {
		t.Fatal("blank token accepted")
	}
}

func TestLoadOverrides(t *testing.T) {
	cfg, err := Load(env(map[string]string{
		EnvToken:        "secret",
		EnvListen:       "127.0.0.1:19000",
		EnvStateDir:     "/tmp/state",
		EnvNetwork:      "net",
		EnvAlias:        "alias",
		EnvSlug:         "slug",
		EnvPublicURL:    "https://example.test/p/",
		EnvExternalURL:  "http://127.0.0.1:18150/p/",
		EnvDockerBin:    "/usr/bin/docker",
		EnvInternalPort: "9090",
		EnvLogLevel:     "debug",
	}))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.ListenAddr != "127.0.0.1:19000" || cfg.StateDir != "/tmp/state" {
		t.Fatalf("overrides not applied: %+v", cfg)
	}
	if cfg.InternalPort != 9090 || cfg.LogLevel != slog.LevelDebug {
		t.Fatalf("overrides not applied: %+v", cfg)
	}
}

func TestLoadRejectsInvalidValues(t *testing.T) {
	cases := []map[string]string{
		{EnvToken: "s", EnvListen: "not-an-address"},
		{EnvToken: "s", EnvInternalPort: "70000"},
		{EnvToken: "s", EnvInternalPort: "abc"},
		{EnvToken: "s", EnvLogLevel: "verbose"},
		{EnvToken: "s", EnvPublicURL: "ftp://example.test/"},
		{EnvToken: "s", EnvExternalURL: "http:///no-host"},
		{EnvToken: "s", EnvStateAllowEmpty: "sometimes"},
	}
	for i, values := range cases {
		if _, err := Load(env(values)); err == nil {
			t.Fatalf("case %d accepted invalid configuration: %+v", i, values)
		}
	}
}

func TestLoadStateAllowEmpty(t *testing.T) {
	cfg, err := Load(env(map[string]string{EnvToken: "s"}))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.StateAllowEmpty {
		t.Fatal("empty ledger allowed by default; a cutover typo must fail closed")
	}
	for _, raw := range []string{"1", "true", "TRUE"} {
		cfg, err := Load(env(map[string]string{EnvToken: "s", EnvStateAllowEmpty: raw}))
		if err != nil {
			t.Fatalf("%q: %v", raw, err)
		}
		if !cfg.StateAllowEmpty {
			t.Fatalf("%q not parsed as true", raw)
		}
	}
	cfg, err = Load(env(map[string]string{EnvToken: "s", EnvStateAllowEmpty: "0"}))
	if err != nil {
		t.Fatalf("0: %v", err)
	}
	if cfg.StateAllowEmpty {
		t.Fatal("0 parsed as true")
	}
}

func TestValidateRejectsEmptyRequiredFields(t *testing.T) {
	cfg := Default()
	cfg.Token = "s"
	cfg.Network = ""
	cfg.Alias = ""
	cfg.ProjectSlug = ""
	cfg.StateDir = ""
	cfg.DockerBin = ""
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected validation errors")
	}
}

func TestDefaultListenMatchesPython(t *testing.T) {
	host, port, err := net.SplitHostPort(DefaultListenAddr)
	if err != nil {
		t.Fatal(err)
	}
	if host != "10.62.91.2" || port != "18220" {
		t.Fatalf("default listen = %s:%s", host, port)
	}
}
