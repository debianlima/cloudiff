package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestParseEnv(t *testing.T) {
	raw := "# comment\n" +
		"  # indented comment\n" +
		"\n" +
		"CLOUDIF_REMOTE_PORTAL_INTERNAL_URL = http://10.62.92.7:8099/ \n" +
		"CLOUDIF_REMOTE_GATEWAY_TOKEN=tok=en-with-equals\r\n" +
		"QUOTED=\"keep-quotes\"\n" +
		"NOEQUALS\n" +
		"EMPTY=\n" +
		"CLOUDIF_REMOTE_GATEWAY_TOKEN=last-wins\n"
	cfg := ParseEnv(raw)
	if got, want := cfg["CLOUDIF_REMOTE_PORTAL_INTERNAL_URL"], "http://10.62.92.7:8099/"; got != want {
		t.Fatalf("url = %q, want %q", got, want)
	}
	if got, want := cfg["CLOUDIF_REMOTE_GATEWAY_TOKEN"], "last-wins"; got != want {
		t.Fatalf("token = %q, want %q (duplicate must keep last)", got, want)
	}
	if got, want := cfg["QUOTED"], `"keep-quotes"`; got != want {
		t.Fatalf("quoted = %q, want %q (parser must not unquote)", got, want)
	}
	if v, ok := cfg["EMPTY"]; !ok || v != "" {
		t.Fatalf("EMPTY = %q,%v; want empty value present", v, ok)
	}
	if _, ok := cfg["NOEQUALS"]; ok {
		t.Fatal("line without '=' must be ignored")
	}
	if got := cfg["tok"]; got != "" {
		t.Fatalf("value with '=' split wrongly: %q", got)
	}
}

func TestParseEnvValueWithEquals(t *testing.T) {
	cfg := ParseEnv("K=a=b=c\n")
	if cfg["K"] != "a=b=c" {
		t.Fatalf("got %q", cfg["K"])
	}
}

func TestParseEnvCRLFOnly(t *testing.T) {
	cfg := ParseEnv("A=1\rB=2\r")
	if cfg["A"] != "1" || cfg["B"] != "2" {
		t.Fatalf("got %#v", cfg)
	}
}

func TestLoadEnvMissingFile(t *testing.T) {
	_, err := LoadEnv(filepath.Join(t.TempDir(), "missing.env"))
	if err == nil {
		t.Fatal("expected error")
	}
	if classOf(err) != "FileNotFoundError" {
		t.Fatalf("class = %s, want FileNotFoundError", classOf(err))
	}
}

func TestLoadEnvOK(t *testing.T) {
	p := filepath.Join(t.TempDir(), "gw.env")
	if err := os.WriteFile(p, []byte("CLOUDIF_REMOTE_PORTAL_INTERNAL_URL=http://127.0.0.1:1\nCLOUDIF_REMOTE_GATEWAY_TOKEN=t\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadEnv(p)
	if err != nil {
		t.Fatal(err)
	}
	if cfg["CLOUDIF_REMOTE_PORTAL_INTERNAL_URL"] != "http://127.0.0.1:1" || cfg["CLOUDIF_REMOTE_GATEWAY_TOKEN"] != "t" {
		t.Fatalf("unexpected cfg %#v", cfg)
	}
}

func TestClassOfFallbacks(t *testing.T) {
	if got := classOf(&FeedError{Class: "HTTPError"}); got != "HTTPError" {
		t.Fatalf("got %s", got)
	}
	if got := classOf(errors.New("x")); got != "Exception" {
		t.Fatalf("got %s", got)
	}
	if got := fileErrorClass(os.ErrPermission); got != "PermissionError" {
		t.Fatalf("got %s", got)
	}
}
