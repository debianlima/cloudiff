package django

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func buildStub(t *testing.T) string {
	t.Helper()
	name := "dockerstub"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	out := filepath.Join(t.TempDir(), name)
	cmd := exec.Command("go", "build", "-o", out, "../../tools/dockerstub")
	if combined, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build dockerstub: %v\n%s", err, combined)
	}
	return out
}

func TestDockerRunnerInvokesDockerWithExactArgv(t *testing.T) {
	stub := buildStub(t)
	record := filepath.Join(t.TempDir(), "calls.jsonl")
	t.Setenv("DOCKER_STUB_RECORD", record)
	t.Setenv("DOCKER_STUB_MODE", "ok")

	runner := &DockerRunner{Binary: stub, Container: "taiga-test-back-1"}
	stdin := []byte(`{"slug": "demo", "subject": "", "include_members": false}`)
	res, err := runner.Run(context.Background(), OpSummary, stdin, 5*time.Second)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.ExitCode != 0 || res.TimedOut {
		t.Fatalf("res = %+v", res)
	}
	obj, code := ParseResponse(res.Stdout)
	if code != "" || obj["ok"] != true {
		t.Fatalf("parse code=%q obj=%#v stdout=%s", code, obj, res.Stdout)
	}

	raw, err := os.ReadFile(record)
	if err != nil {
		t.Fatalf("read record: %v", err)
	}
	line := strings.TrimSpace(string(raw))
	var call struct {
		Argv  []string `json:"argv"`
		Stdin string   `json:"stdin"`
	}
	if err := json.Unmarshal([]byte(line), &call); err != nil {
		t.Fatalf("record json: %v (%s)", err, line)
	}
	script, _ := Script(OpSummary)
	wantArgv := []string{
		"exec", "-i", "taiga-test-back-1",
		"/opt/venv/bin/python", "/taiga-back/manage.py", "shell", "-c", script,
	}
	if len(call.Argv) != len(wantArgv) {
		t.Fatalf("argv = %#v", call.Argv)
	}
	for i := range wantArgv {
		if call.Argv[i] != wantArgv[i] {
			t.Fatalf("argv[%d] mismatch (len %d vs %d)", i, len(call.Argv[i]), len(wantArgv[i]))
		}
	}
	if call.Stdin != string(stdin) {
		t.Fatalf("stdin = %q, want %q", call.Stdin, stdin)
	}
}

func TestDockerRunnerNonZeroExitIsResult(t *testing.T) {
	stub := buildStub(t)
	t.Setenv("DOCKER_STUB_MODE", "exit3")
	runner := &DockerRunner{Binary: stub, Container: "c"}
	res, err := runner.Run(context.Background(), OpReconcile, []byte(`{"slug":"demo","desired_members":[]}`), 5*time.Second)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.ExitCode != 3 || res.TimedOut {
		t.Fatalf("res = %+v", res)
	}
	if len(res.Stdout) != 0 || !strings.Contains(string(res.Stderr), "simulated docker failure") {
		t.Fatalf("stdout=%q stderr=%q", res.Stdout, res.Stderr)
	}
}

func TestDockerRunnerTimeout(t *testing.T) {
	stub := buildStub(t)
	t.Setenv("DOCKER_STUB_MODE", "sleep")
	t.Setenv("DOCKER_STUB_SLEEP_MS", "2000")
	runner := &DockerRunner{Binary: stub, Container: "c"}
	start := time.Now()
	res, err := runner.Run(context.Background(), OpDelete, []byte(`{"slug":"demo"}`), 150*time.Millisecond)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want DeadlineExceeded", err)
	}
	if !res.TimedOut || res.ExitCode != -1 {
		t.Fatalf("res = %+v", res)
	}
	if elapsed := time.Since(start); elapsed > 1500*time.Millisecond {
		t.Fatalf("timeout took %s; child was not killed", elapsed)
	}
}

func TestDockerRunnerStartFailureAndUnknownOp(t *testing.T) {
	runner := &DockerRunner{Binary: filepath.Join(t.TempDir(), "does-not-exist.exe"), Container: "c"}
	res, err := runner.Run(context.Background(), OpDelete, []byte(`{"slug":"demo"}`), time.Second)
	if err == nil || res.ExitCode != -1 {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if _, err := runner.Run(context.Background(), Operation("bogus"), nil, time.Second); err == nil {
		t.Fatal("unknown op should fail")
	}
}
