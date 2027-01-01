package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeCfg(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestRunCLICheckOK(t *testing.T) {
	p := writeCfg(t, `{"bind":"127.0.0.1","port":9443,"openbao_addr":"https://openbao.example","required_policy":"mcp-shell","extra":"ignored"}`)
	var out, errBuf bytes.Buffer
	code := runCLI([]string{"--config", p, "--check"}, &out, &errBuf)
	if code != 0 {
		t.Fatalf("exit = %d, stderr=%s", code, errBuf.String())
	}
	if errBuf.Len() != 0 {
		t.Errorf("unexpected stderr: %s", errBuf.String())
	}
	line := strings.TrimSpace(out.String())
	if !strings.HasPrefix(line, "config ok: ") {
		t.Fatalf("stdout = %q", line)
	}
	var summary map[string]any
	if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "config ok: ")), &summary); err != nil {
		t.Fatalf("summary not JSON: %v (%q)", err, line)
	}
	if summary["bind"] != "127.0.0.1" || summary["port"] != float64(9443) ||
		summary["openbao_addr"] != "https://openbao.example" || summary["required_policy"] != "mcp-shell" {
		t.Errorf("summary = %v", summary)
	}
	if len(summary) != 4 {
		t.Errorf("summary should contain exactly 4 keys: %v", summary)
	}

	// required_policy absent serializes as null, matching Python CONFIG.get(k).
	p2 := writeCfg(t, `{"bind":"127.0.0.1","port":"9443","openbao_addr":"x"}`)
	out.Reset()
	if code := runCLI([]string{"--config=" + p2, "--check"}, &out, &errBuf); code != 0 {
		t.Fatalf("exit = %d", code)
	}
	if !strings.Contains(out.String(), `"required_policy":null`) {
		t.Errorf("stdout = %q", out.String())
	}
}

func TestRunCLICheckMissingKeys(t *testing.T) {
	p := writeCfg(t, `{"bind":"127.0.0.1"}`)
	var out, errBuf bytes.Buffer
	code := runCLI([]string{"--config", p, "--check"}, &out, &errBuf)
	if code != 2 {
		t.Fatalf("exit = %d, want 2", code)
	}
	if got := strings.TrimSpace(errBuf.String()); got != "config invalida: falta port" {
		t.Errorf("stderr = %q", got)
	}
	if out.Len() != 0 {
		t.Errorf("stdout = %q", out.String())
	}

	p2 := writeCfg(t, `{"bind":"127.0.0.1","port":9443}`)
	out.Reset()
	errBuf.Reset()
	if code := runCLI([]string{"--config", p2, "--check"}, &out, &errBuf); code != 2 {
		t.Fatalf("exit = %d", code)
	}
	if got := strings.TrimSpace(errBuf.String()); got != "config invalida: falta openbao_addr" {
		t.Errorf("stderr = %q", got)
	}
}

func TestRunCLIArgumentErrors(t *testing.T) {
	var out, errBuf bytes.Buffer
	if code := runCLI(nil, &out, &errBuf); code != 2 {
		t.Errorf("no args exit = %d, want 2", code)
	}
	if !strings.Contains(errBuf.String(), "--config") {
		t.Errorf("stderr = %q", errBuf.String())
	}
	errBuf.Reset()
	if code := runCLI([]string{"--check"}, &out, &errBuf); code != 2 {
		t.Errorf("missing config exit = %d, want 2", code)
	}
	errBuf.Reset()
	if code := runCLI([]string{"--config", "x.json", "--bogus"}, &out, &errBuf); code != 2 {
		t.Errorf("unknown flag exit = %d, want 2", code)
	}
	errBuf.Reset()
	if code := runCLI([]string{"--config", "x.json", "--check", "extra"}, &out, &errBuf); code != 2 {
		t.Errorf("positional arg exit = %d, want 2", code)
	}
}

func TestRunCLILoadErrors(t *testing.T) {
	var out, errBuf bytes.Buffer
	if code := runCLI([]string{"--config", filepath.Join(t.TempDir(), "missing.json"), "--check"}, &out, &errBuf); code != 1 {
		t.Errorf("missing file exit = %d, want 1", code)
	}
	if errBuf.Len() == 0 {
		t.Error("expected error message")
	}
	p := writeCfg(t, "{bad")
	errBuf.Reset()
	if code := runCLI([]string{"--config", p, "--check"}, &out, &errBuf); code != 1 {
		t.Errorf("invalid JSON exit = %d, want 1", code)
	}
}
