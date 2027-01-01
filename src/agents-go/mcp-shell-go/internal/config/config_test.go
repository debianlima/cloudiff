package config

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func writeTemp(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLoadAndLookupSemantics(t *testing.T) {
	p := writeTemp(t, `{
		"bind": "127.0.0.1",
		"port": 9443,
		"openbao_addr": "https://openbao.example",
		"shell": null,
		"timeout": "30",
		"max_output": 1024,
		"oauth_scopes": ["openid", "mcp"],
		"root_users": ["Root@Example"],
		"public_base": "",
		"empty_list": []
	}`)
	cfg, err := Load(p)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := cfg.StrGet("bind", "x"); got != "127.0.0.1" {
		t.Errorf("bind = %q", got)
	}
	if got := cfg.StrGet("missing", "def"); got != "def" {
		t.Errorf("missing default = %q", got)
	}
	if got := cfg.StrGet("shell", "/bin/bash"); got != "" {
		t.Errorf("present null should be empty, got %q", got)
	}
	if got := cfg.IntGet("timeout", 120); got != 30 {
		t.Errorf("timeout = %d", got)
	}
	if got := cfg.IntGet("max_output", 65536); got != 1024 {
		t.Errorf("max_output = %d", got)
	}
	if got := cfg.IntGet("nope", 120); got != 120 {
		t.Errorf("missing int default = %d", got)
	}
	if got := cfg.StrOr("public_base", "fallback"); got != "fallback" {
		t.Errorf("StrOr empty = %q", got)
	}
	if got := cfg.StrOr("bind", "fallback"); got != "127.0.0.1" {
		t.Errorf("StrOr set = %q", got)
	}
	if got := cfg.StrList("oauth_scopes"); !reflect.DeepEqual(got, []string{"openid", "mcp"}) {
		t.Errorf("oauth_scopes = %v", got)
	}
	if got := cfg.StrListOr("oauth_scopes", []string{"def"}); !reflect.DeepEqual(got, []string{"openid", "mcp"}) {
		t.Errorf("StrListOr set = %v", got)
	}
	if got := cfg.StrListOr("empty_list", []string{"def"}); !reflect.DeepEqual(got, []string{"def"}) {
		t.Errorf("StrListOr empty = %v", got)
	}
	if got := cfg.StrList("root_users"); !reflect.DeepEqual(got, []string{"Root@Example"}) {
		t.Errorf("root_users = %v", got)
	}
	if cfg.Bool("empty_list") {
		t.Error("empty list should be falsy")
	}
	if cfg.Bool("port") != true {
		t.Error("non-zero port should be truthy")
	}
	missing := cfg.Missing("bind", "port", "openbao_addr", "tls_cert")
	if !reflect.DeepEqual(missing, []string{"tls_cert"}) {
		t.Errorf("Missing = %v", missing)
	}
}

func TestLoadInvalid(t *testing.T) {
	if _, err := Load(writeTemp(t, "{bad")); err == nil {
		t.Error("expected error for invalid JSON")
	}
	if _, err := Load(filepath.Join(t.TempDir(), "nope.json")); err == nil {
		t.Error("expected error for missing file")
	}
	cfg, err := Load(writeTemp(t, "null"))
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg) != 0 {
		t.Errorf("null config should be empty, got %v", cfg)
	}
}

func TestStrListScalar(t *testing.T) {
	cfg := Config{"single": "value", "num": 5}
	if got := cfg.StrList("single"); !reflect.DeepEqual(got, []string{"value"}) {
		t.Errorf("scalar string = %v", got)
	}
	if got := cfg.StrList("num"); !reflect.DeepEqual(got, []string{"5"}) {
		t.Errorf("scalar number = %v", got)
	}
}
