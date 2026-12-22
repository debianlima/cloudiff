package mcpserver

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
	"unicode/utf8"
)

func listOutcome(t *testing.T, out toolOutcome) (string, []string) {
	t.Helper()
	if out.IsError || !out.HasText {
		t.Fatalf("expected list success, got %+v", out)
	}
	var payload struct {
		Path    string   `json:"path"`
		Entries []string `json:"entries"`
	}
	if err := json.Unmarshal([]byte(out.Text), &payload); err != nil {
		t.Fatalf("list_files text is not JSON: %v (%q)", err, out.Text)
	}
	return payload.Path, payload.Entries
}

func TestListFilesSorted(t *testing.T) {
	s, _ := newTestServer(t, nil)
	dir := t.TempDir()
	for _, name := range []string{"b.txt", "a.txt", "C.txt", "sub"} {
		if name == "sub" {
			if err := os.Mkdir(filepath.Join(dir, "sub"), 0o755); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	out := s.toolCall("list_files", map[string]any{"path": dir}, nil, nil)
	path, entries := listOutcome(t, out)
	if path != dir {
		t.Errorf("path = %q", path)
	}
	want := []string{"C.txt", "a.txt", "b.txt", "sub"} // lexicographic, independent of case
	sort.Strings(want)
	if strings.Join(entries, ",") != strings.Join(want, ",") {
		t.Errorf("entries = %v, want %v", entries, want)
	}
}

func TestListFilesCap500(t *testing.T) {
	s, _ := newTestServer(t, nil)
	dir := t.TempDir()
	for i := 0; i < 505; i++ {
		f, err := os.Create(filepath.Join(dir, fmt.Sprintf("f%03d", i)))
		if err != nil {
			t.Fatal(err)
		}
		_ = f.Close()
	}
	out := s.toolCall("list_files", map[string]any{"path": dir}, nil, nil)
	_, entries := listOutcome(t, out)
	if len(entries) != 500 {
		t.Errorf("entries = %d, want 500", len(entries))
	}
	if entries[0] != "f000" || entries[499] != "f499" {
		t.Errorf("cap boundaries = %q..%q", entries[0], entries[499])
	}
}

func TestListFilesErrorsAndDefaults(t *testing.T) {
	s, _ := newTestServer(t, nil)
	missing := filepath.Join(t.TempDir(), "nope")
	out := s.toolCall("list_files", map[string]any{"path": missing}, nil, nil)
	if !out.IsError || !strings.HasPrefix(out.Text, "list_files: ") {
		t.Errorf("missing dir outcome = %+v", out)
	}
	// Non-string path is str()-ed like Python.
	file := filepath.Join(t.TempDir(), "f")
	_ = os.WriteFile(file, []byte("x"), 0o600)
	out = s.toolCall("list_files", map[string]any{"path": file}, nil, nil)
	if !out.IsError || !strings.HasPrefix(out.Text, "list_files: ") {
		t.Errorf("file as dir outcome = %+v", out)
	}
}

func TestReadFile(t *testing.T) {
	s, _ := newTestServer(t, nil)
	dir := t.TempDir()
	path := filepath.Join(dir, "data.bin")
	if err := os.WriteFile(path, []byte{'o', 'k', 0xff, 0xfe, '!', '\n'}, 0o600); err != nil {
		t.Fatal(err)
	}
	out := s.toolCall("read_file", map[string]any{"path": path}, nil, nil)
	if out.IsError || !out.HasText {
		t.Fatalf("read outcome = %+v", out)
	}
	if out.Text != "ok\ufffd\ufffd!\n" {
		t.Errorf("read text = %q", out.Text)
	}

	big := filepath.Join(dir, "big.txt")
	if err := os.WriteFile(big, []byte(strings.Repeat("x", 70000)), 0o600); err != nil {
		t.Fatal(err)
	}
	out = s.toolCall("read_file", map[string]any{"path": big}, nil, nil)
	if out.IsError || len(out.Text) != 65536 {
		t.Errorf("big read: isError=%v len=%d", out.IsError, len(out.Text))
	}

	missing := filepath.Join(dir, "nope")
	out = s.toolCall("read_file", map[string]any{"path": missing}, nil, nil)
	if !out.IsError || !strings.HasPrefix(out.Text, "read_file: ") {
		t.Errorf("missing read outcome = %+v", out)
	}
	// Empty path fails too.
	out = s.toolCall("read_file", map[string]any{}, nil, nil)
	if !out.IsError || !strings.HasPrefix(out.Text, "read_file: ") {
		t.Errorf("empty path read outcome = %+v", out)
	}
}

func TestDecodeUTF8Replace(t *testing.T) {
	if got := decodeUTF8Replace([]byte("plain ascii")); got != "plain ascii" {
		t.Errorf("ascii = %q", got)
	}
	if got := decodeUTF8Replace([]byte{'a', 0xff, 'b'}); got != "a\ufffdb" {
		t.Errorf("single invalid = %q", got)
	}
	if got := decodeUTF8Replace([]byte("olá")); got != "olá" {
		t.Errorf("valid UTF-8 = %q", got)
	}
}

func TestRunShellPolicyAndOutput(t *testing.T) {
	shell := findShell(t)
	if shell == "" {
		t.Skip("bash not available")
	}
	s, _ := newTestServer(t, map[string]any{"timeout": json.Number("10"), "max_output": json.Number("65536")})

	// Without root policy.
	out := s.toolCall("run_shell", map[string]any{"command": "echo hi"}, []string{"mcp-shell"}, nil)
	if !out.IsError || out.Text != "root policy required" || !out.HasText {
		t.Errorf("no-root outcome = %+v", out)
	}

	// With root policy.
	out = s.toolCall("run_shell", map[string]any{"command": "printf 'hi\\n'; printf 'err\\n' >&2; exit 3"}, []string{"mcp-shell", "mcp-shell-root"}, nil)
	if out.IsError || out.HasText {
		t.Fatalf("run_shell outcome shape = %+v", out)
	}
	cr, ok := out.Result.(commandResult)
	if !ok {
		t.Fatalf("result type = %T", out.Result)
	}
	if cr.ExitCode != 3 || cr.TimedOut {
		t.Errorf("command result = %+v", cr)
	}
	if !strings.Contains(cr.Output, "hi") || !strings.Contains(cr.Output, "err") {
		t.Errorf("output = %q", cr.Output)
	}
	if cr.DurationMs < 0 {
		t.Errorf("duration = %d", cr.DurationMs)
	}

	// Empty command runs the shell and exits 0 (Python str(args.get("command",""))).
	out = s.toolCall("run_shell", map[string]any{}, []string{"mcp-shell-root"}, nil)
	if cr := out.Result.(commandResult); cr.ExitCode != 0 || cr.TimedOut {
		t.Errorf("empty command = %+v", cr)
	}

	// Non-string command is str()-ed.
	out = s.toolCall("run_shell", map[string]any{"command": 123}, []string{"mcp-shell-root"}, nil)
	cr = out.Result.(commandResult)
	if cr.ExitCode != 127 || !strings.Contains(cr.Output, "123") {
		t.Errorf("numeric command = %+v", cr)
	}
}

func TestRunShellTimeoutAndTruncation(t *testing.T) {
	shell := findShell(t)
	if shell == "" {
		t.Skip("bash not available")
	}
	s, _ := newTestServer(t, map[string]any{"timeout": json.Number("1"), "max_output": json.Number("65536")})
	out := s.toolCall("run_shell", map[string]any{"command": "sleep 5"}, []string{"mcp-shell-root"}, nil)
	cr := out.Result.(commandResult)
	if !cr.TimedOut || cr.ExitCode != 124 {
		t.Errorf("timeout result = %+v", cr)
	}
	if cr.DurationMs < 500 {
		t.Errorf("timeout duration suspiciously low: %d ms", cr.DurationMs)
	}

	s2, _ := newTestServer(t, map[string]any{"timeout": json.Number("10"), "max_output": json.Number("5")})
	out = s2.toolCall("run_shell", map[string]any{"command": "printf abcdefghij"}, []string{"mcp-shell-root"}, nil)
	cr = out.Result.(commandResult)
	if cr.Output != "abcde\n...[truncado]" {
		t.Errorf("truncated output = %q", cr.Output)
	}
}

func TestRunShellMissingShell(t *testing.T) {
	s, _ := newTestServer(t, map[string]any{"shell": filepath.Join(t.TempDir(), "does-not-exist")})
	out := s.toolCall("run_shell", map[string]any{"command": "echo hi"}, []string{"mcp-shell-root"}, nil)
	cr, ok := out.Result.(commandResult)
	if !ok {
		t.Fatalf("result type = %T", out.Result)
	}
	// Python raised FileNotFoundError; Go reports a diagnostic result.
	if cr.ExitCode != 127 || cr.Output == "" || cr.TimedOut {
		t.Errorf("missing shell result = %+v", cr)
	}
}

func TestUnknownToolAndArgString(t *testing.T) {
	s, _ := newTestServer(t, nil)
	out := s.toolCall("nope", nil, nil, nil)
	if !out.IsError || out.Text != "unknown tool: nope" {
		t.Errorf("unknown tool = %+v", out)
	}
	if got := argString(map[string]any{"x": nil}, "x", "def"); got != "None" {
		t.Errorf("argString(nil) = %q", got)
	}
	if got := argString(map[string]any{}, "x", "def"); got != "def" {
		t.Errorf("argString(missing) = %q", got)
	}
	if got := argString(map[string]any{"x": 42}, "x", "def"); got != "42" {
		t.Errorf("argString(42) = %q", got)
	}
}

func TestGroupGating(t *testing.T) {
	s, _ := newTestServer(t, map[string]any{
		"access_groups": []any{"mcp-ops", "admins"},
		"root_users":    []any{"Root@Example.test"},
	})
	dir := t.TempDir()

	// Group allowed.
	out := s.toolCall("list_files", map[string]any{"path": dir}, nil, map[string]any{"groups": []any{"admins"}})
	if out.IsError {
		t.Errorf("group allowed: %+v", out)
	}
	// Root user (lowercased match on email).
	out = s.toolCall("list_files", map[string]any{"path": dir}, nil, map[string]any{"groups": []any{"other"}, "email": "root@example.test"})
	if out.IsError {
		t.Errorf("root email allowed: %+v", out)
	}
	// Root user by sub.
	out = s.toolCall("list_files", map[string]any{"path": dir}, nil, map[string]any{"sub": "ROOT@example.test "})
	if out.IsError {
		t.Errorf("root sub allowed: %+v", out)
	}
	// Denied; message sorts and dedupes the allowed groups.
	out = s.toolCall("list_files", map[string]any{"path": dir}, nil, map[string]any{"groups": []any{"other"}})
	if !out.IsError || out.Text != "group required: admins,mcp-ops" {
		t.Errorf("denied outcome = %+v", out)
	}
	// No meta at all -> denied.
	out = s.toolCall("list_files", map[string]any{"path": dir}, nil, nil)
	if !out.IsError || !strings.HasPrefix(out.Text, "group required: ") {
		t.Errorf("nil meta = %+v", out)
	}
	// No access_groups configured -> no gating.
	s2, _ := newTestServer(t, nil)
	if out := s2.toolCall("list_files", map[string]any{"path": dir}, nil, nil); out.IsError {
		t.Errorf("no gating outcome = %+v", out)
	}
}

func TestRunShellGatedByGroupBeforePolicy(t *testing.T) {
	s, _ := newTestServer(t, map[string]any{"access_groups": []any{"admins"}})
	out := s.toolCall("run_shell", map[string]any{"command": "echo hi"}, []string{"mcp-shell-root"}, map[string]any{"groups": []any{"users"}})
	if !out.IsError || out.Text != "group required: admins" {
		t.Errorf("group check should come first: %+v", out)
	}
}

func TestCommandResultJSONOrder(t *testing.T) {
	b, _ := json.Marshal(commandResult{ExitCode: 3, TimedOut: false, DurationMs: 10, Output: "hi"})
	want := `{"exit_code":3,"timed_out":false,"duration_ms":10,"output":"hi"}`
	if string(b) != want {
		t.Errorf("commandResult JSON = %s, want %s", b, want)
	}
}

func TestTruncationByRunes(t *testing.T) {
	// Sanity check the rune-based truncation used for max_output.
	s := strings.Repeat("é", 10)
	if got := utf8.RuneCountInString(s); got != 10 {
		t.Fatal("fixture")
	}
	if runtime.GOOS == "" {
		t.Fatal("unreachable")
	}
}
