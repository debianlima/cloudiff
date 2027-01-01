package dockerops

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"cloudiff.local/agents/komodo-agent/internal/hostcmd"
)

type recordedCall struct {
	name    string
	args    []string
	stdin   string
	timeout time.Duration
}

type stubRunner struct {
	mu      sync.Mutex
	calls   []recordedCall
	handler func(name string, args []string) hostcmd.Result
}

func (s *stubRunner) Run(_ context.Context, name string, args []string, stdin string, timeout time.Duration) hostcmd.Result {
	s.mu.Lock()
	s.calls = append(s.calls, recordedCall{
		name:    name,
		args:    append([]string(nil), args...),
		stdin:   stdin,
		timeout: timeout,
	})
	h := s.handler
	s.mu.Unlock()
	if h == nil {
		return hostcmd.Result{ExitCode: 0}
	}
	return h(name, args)
}

func (s *stubRunner) snapshot() []recordedCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]recordedCall, len(s.calls))
	copy(out, s.calls)
	return out
}

func newHostForTest(t *testing.T, env testEnv, handler func(name string, args []string) hostcmd.Result) (*HostOps, *stubRunner) {
	t.Helper()
	stub := &stubRunner{handler: handler}
	host, err := NewHost(HostOptions{Runner: stub, Policy: env.policy})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	return host, stub
}

func TestNewHostRequiresRunner(t *testing.T) {
	if _, err := NewHost(HostOptions{}); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("NewHost without runner = %v, want ErrUnavailable", err)
	}
}

func TestInspectContainerArgvAndParse(t *testing.T) {
	env := newTestEnv(t)
	const payload = `[{"Id":"abc123","Name":"/cloudif-demo-web","Created":"2026-12-14T10:00:00Z","Image":"sha256:1","State":{"Status":"running","Running":true,"Pid":42,"Health":{"Status":"healthy","FailingStreak":0}},"RestartCount":2,"Config":{"Image":"cloudif/demo-web:runtime","Labels":{"cloudif.project":"demo"},"Env":["DB_PASSWORD=topsecret"]},"NetworkSettings":{"Networks":{"cloudif-publications":{"Aliases":["cloudif-p1-active-web"],"IPAddress":"172.18.0.5"}},"Ports":{"80/tcp":[{"HostIp":"0.0.0.0","HostPort":"18081"}]}},"Mounts":[{"Type":"bind","Source":"/etc/komodo/stacks/cloudif-demo","Destination":"/var/www/html","RW":false}]}]`
	host, stub := newHostForTest(t, env, func(name string, args []string) hostcmd.Result {
		if name != "docker" {
			t.Errorf("runner name = %q", name)
		}
		return hostcmd.Result{ExitCode: 0, Stdout: payload}
	})
	got, err := host.InspectContainer(context.Background(), "cloudif-demo-web")
	if err != nil {
		t.Fatal(err)
	}
	calls := stub.snapshot()
	if len(calls) != 1 {
		t.Fatalf("calls = %d", len(calls))
	}
	assertArgs(t, calls[0].args, []string{"inspect", "--type=container", "cloudif-demo-web"})
	if calls[0].stdin != "" || calls[0].timeout != 15*time.Second {
		t.Errorf("stdin=%q timeout=%v", calls[0].stdin, calls[0].timeout)
	}
	if got.ID != "abc123" || got.Name != "/cloudif-demo-web" || got.Image != "sha256:1" {
		t.Errorf("identity = %+v", got)
	}
	if got.State.Status != "running" || !got.State.Running || got.State.Pid != 42 {
		t.Errorf("state = %+v", got.State)
	}
	if got.State.Health == nil || got.State.Health.Status != "healthy" {
		t.Errorf("health = %+v", got.State.Health)
	}
	if got.RestartCount != 2 || got.Config.Image != "cloudif/demo-web:runtime" || got.Config.Labels["cloudif.project"] != "demo" {
		t.Errorf("config = %+v", got.Config)
	}
	net, ok := got.NetworkSettings.Networks["cloudif-publications"]
	if !ok || len(net.Aliases) != 1 || net.Aliases[0] != "cloudif-p1-active-web" {
		t.Errorf("networks = %+v", got.NetworkSettings.Networks)
	}
	if bindings := got.NetworkSettings.Ports["80/tcp"]; len(bindings) != 1 || bindings[0].HostPort != "18081" {
		t.Errorf("ports = %+v", got.NetworkSettings.Ports)
	}
	if len(got.Mounts) != 1 || got.Mounts[0].Destination != "/var/www/html" || got.Mounts[0].RW {
		t.Errorf("mounts = %+v", got.Mounts)
	}
}

func TestInspectContainerAllowlistedIDAndNotFound(t *testing.T) {
	env := newTestEnv(t)
	host, stub := newHostForTest(t, env, func(name string, args []string) hostcmd.Result {
		if args[len(args)-1] == "ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff" {
			return hostcmd.Result{ExitCode: 1, Stderr: "Error response from daemon: No such container: ffffffffffff"}
		}
		return hostcmd.Result{ExitCode: 0, Stdout: `[{"Id":"` + testContainerID + `","Name":"/cloudif-demo-web"}]`}
	})
	got, err := host.InspectContainer(context.Background(), testContainerID[:12])
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != testContainerID {
		t.Errorf("id = %q", got.ID)
	}
	assertArgs(t, stub.snapshot()[0].args, []string{"inspect", "--type=container", testContainerID[:12]})

	// Full allowlisted ID that docker does not know maps to ErrNotFound.
	// (The test policy only allowlists testContainerID, so use a foreign ID to
	// prove rejection happens before docker runs, then spoof NotFound through
	// the allowlisted full ID by making the handler fail.)
	stub.handler = func(string, []string) hostcmd.Result {
		return hostcmd.Result{ExitCode: 1, Stderr: "Error response from daemon: No such container: " + testContainerID}
	}
	if _, err := host.InspectContainer(context.Background(), testContainerID); !errors.Is(err, ErrNotFound) {
		t.Errorf("inspect missing = %v, want ErrNotFound", err)
	}
}

func TestInspectRejectsForeignWithoutRunningAndWithoutEcho(t *testing.T) {
	env := newTestEnv(t)
	host, stub := newHostForTest(t, env, nil)
	_, err := host.InspectContainer(context.Background(), "komodo-core")
	if !errors.Is(err, ErrNotAllowed) {
		t.Fatalf("foreign inspect = %v, want ErrNotAllowed", err)
	}
	if strings.Contains(err.Error(), "komodo-core") {
		t.Errorf("error echoes rejected input: %q", err.Error())
	}
	if len(stub.snapshot()) != 0 {
		t.Errorf("runner was called for rejected input")
	}
	if _, err := host.InspectContainer(context.Background(), "bad name"); !errors.Is(err, ErrInvalid) {
		t.Errorf("bad name = %v, want ErrInvalid", err)
	}
	if len(stub.snapshot()) != 0 {
		t.Errorf("runner was called for invalid input")
	}
}

func TestInspectContainerMalformedOutput(t *testing.T) {
	env := newTestEnv(t)
	host, _ := newHostForTest(t, env, func(string, []string) hostcmd.Result {
		return hostcmd.Result{ExitCode: 0, Stdout: `[{"Id":"x","Config":{"Env":["SECRET=do-not-echo-this"]`}
	})
	_, err := host.InspectContainer(context.Background(), "cloudif-demo-web")
	if !errors.Is(err, ErrUnexpected) {
		t.Fatalf("malformed output = %v, want ErrUnexpected", err)
	}
	if strings.Contains(err.Error(), "do-not-echo-this") {
		t.Errorf("error echoes inspect payload: %q", err.Error())
	}
	host, _ = newHostForTest(t, env, func(string, []string) hostcmd.Result {
		return hostcmd.Result{ExitCode: 0, Stdout: `[]`}
	})
	if _, err := host.InspectContainer(context.Background(), "cloudif-demo-web"); !errors.Is(err, ErrUnexpected) {
		t.Errorf("empty array = %v, want ErrUnexpected", err)
	}
}

func TestInspectImage(t *testing.T) {
	env := newTestEnv(t)
	const payload = `[{"Id":"sha256:` + testImageIDHex + `","RepoTags":["cloudif/demo-web:runtime"],"RepoDigests":["cloudif/demo-web@sha256:` + testImageIDHex + `"],"Created":"2026-12-14T10:00:00Z","Size":12345,"Architecture":"amd64","Os":"linux","Config":{"Labels":{"cloudif.project":"demo"},"Env":["DB_PASSWORD=topsecret"]}}]`
	host, stub := newHostForTest(t, env, func(string, []string) hostcmd.Result {
		return hostcmd.Result{ExitCode: 0, Stdout: payload}
	})
	got, err := host.InspectImage(context.Background(), "cloudif/demo-web:runtime")
	if err != nil {
		t.Fatal(err)
	}
	calls := stub.snapshot()
	if len(calls) != 1 {
		t.Fatalf("calls = %d", len(calls))
	}
	assertArgs(t, calls[0].args, []string{"image", "inspect", "cloudif/demo-web:runtime"})
	if calls[0].timeout != 15*time.Second {
		t.Errorf("timeout = %v", calls[0].timeout)
	}
	if got.ID != "sha256:"+testImageIDHex || len(got.RepoTags) != 1 || got.RepoTags[0] != "cloudif/demo-web:runtime" {
		t.Errorf("image = %+v", got)
	}
	if got.Config.Labels["cloudif.project"] != "demo" || got.Size != 12345 || got.OS != "linux" {
		t.Errorf("image config = %+v", got)
	}

	// Allowlisted image ID is accepted for InspectImage.
	if _, err := host.InspectImage(context.Background(), "sha256:"+testImageIDHex[:12]); err != nil {
		t.Errorf("allowlisted image id prefix rejected: %v", err)
	}

	// Foreign image and foreign image ID are rejected before running.
	before := len(stub.snapshot())
	if _, err := host.InspectImage(context.Background(), "ubuntu:22.04"); !errors.Is(err, ErrNotAllowed) {
		t.Errorf("foreign image = %v, want ErrNotAllowed", err)
	}
	if _, err := host.InspectImage(context.Background(), "sha256:"+strings.Repeat("f", 64)); !errors.Is(err, ErrNotAllowed) {
		t.Errorf("foreign image id = %v, want ErrNotAllowed", err)
	}
	if len(stub.snapshot()) != before {
		t.Errorf("runner was called for rejected images")
	}
}

func TestInspectImageNotFoundAndMalformed(t *testing.T) {
	env := newTestEnv(t)
	host, stub := newHostForTest(t, env, func(string, []string) hostcmd.Result {
		return hostcmd.Result{ExitCode: 1, Stderr: "Error response from daemon: No such image: cloudif/demo-web:runtime"}
	})
	if _, err := host.InspectImage(context.Background(), "cloudif/demo-web:runtime"); !errors.Is(err, ErrNotFound) {
		t.Errorf("missing image = %v, want ErrNotFound", err)
	}
	stub.handler = func(string, []string) hostcmd.Result {
		return hostcmd.Result{ExitCode: 0, Stdout: `{"not":"an array","secret":"payload-secret"}`}
	}
	_, err := host.InspectImage(context.Background(), "cloudif/demo-web:runtime")
	if !errors.Is(err, ErrUnexpected) {
		t.Errorf("malformed image inspect = %v, want ErrUnexpected", err)
	}
	if strings.Contains(err.Error(), "payload-secret") {
		t.Errorf("error echoes inspect payload: %q", err.Error())
	}
}

func TestRunArgv(t *testing.T) {
	env := newTestEnv(t)
	appDir := filepath.Join(env.hostRoot, "app")
	if err := os.MkdirAll(appDir, 0o700); err != nil {
		t.Fatal(err)
	}
	envFile := filepath.Join(env.hostRoot, "runtime.env")
	if err := os.WriteFile(envFile, []byte("DB_PASSWORD=SUPER_SECRET_VALUE\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	const runID = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	host, stub := newHostForTest(t, env, func(string, []string) hostcmd.Result {
		return hostcmd.Result{ExitCode: 0, Stdout: runID + "\n"}
	})

	spec := RunSpec{
		Name:           "cloudif-demo-web",
		Image:          "cloudif/demo-web:runtime",
		Network:        "cloudif-publications",
		NetworkAliases: []string{"cloudif-p1-active-web", "cloudif-p1-w1-preview-web"},
		RestartPolicy:  RestartUnlessStopped,
		Labels:         map[string]string{"cloudif.stage": "preview", "cloudif.project": "demo"},
		Mounts: []BindMount{
			{Source: appDir, Target: "/var/www/html"},
			{Source: envFile, Target: "/run/cloudif/runtime.env", ReadOnly: true},
		},
		EnvKeys:  []string{"NPM_TOKEN", "DB_PASSWORD"},
		EnvFiles: []string{envFile},
		HealthCheck: &HealthCheck{
			Command:     "curl -fsS http://127.0.0.1/.cloudif-health >/dev/null",
			Interval:    5 * time.Second,
			Timeout:     4 * time.Second,
			StartPeriod: 15 * time.Second,
			Retries:     18,
		},
		Entrypoint: "node",
		Command:    []string{"/opt/cloudif/preview-launcher.js", "--port", "8080"},
	}
	res, err := host.Run(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	if res.ID != runID || res.Name != "cloudif-demo-web" {
		t.Errorf("result = %+v", res)
	}
	calls := stub.snapshot()
	if len(calls) != 1 {
		t.Fatalf("calls = %d", len(calls))
	}
	if calls[0].name != Binary || calls[0].stdin != "" || calls[0].timeout != 120*time.Second {
		t.Errorf("runner name=%q stdin=%q timeout=%v", calls[0].name, calls[0].stdin, calls[0].timeout)
	}
	resolvedApp := resolvePath(t, appDir)
	resolvedEnv := resolvePath(t, envFile)
	wantArgs := []string{
		"run", "--detach", "--name", "cloudif-demo-web",
		"--restart", "unless-stopped",
		"--network", "cloudif-publications",
		"--network-alias", "cloudif-p1-active-web",
		"--network-alias", "cloudif-p1-w1-preview-web",
		"--label", "cloudif.project=demo",
		"--label", "cloudif.stage=preview",
		"--env", "NPM_TOKEN",
		"--env", "DB_PASSWORD",
		"--env-file", resolvedEnv,
		"--mount", "type=bind,source=" + resolvedApp + ",target=/var/www/html",
		"--mount", "type=bind,source=" + resolvedEnv + ",target=/run/cloudif/runtime.env,readonly",
		"--health-cmd", "curl -fsS http://127.0.0.1/.cloudif-health >/dev/null",
		"--health-interval", "5s",
		"--health-timeout", "4s",
		"--health-start-period", "15s",
		"--health-retries", "18",
		"--entrypoint", "node",
		"cloudif/demo-web:runtime",
		"/opt/cloudif/preview-launcher.js",
		"--port", "8080",
	}
	assertArgs(t, calls[0].args, wantArgs)

	for _, arg := range calls[0].args {
		if strings.Contains(arg, "SUPER_SECRET_VALUE") {
			t.Errorf("secret file content leaked into argv: %q", arg)
		}
		if strings.Contains(arg, "NPM_TOKEN=") || strings.Contains(arg, "DB_PASSWORD=") {
			t.Errorf("env value syntax present in argv: %q", arg)
		}
	}
}

func TestRunValidation(t *testing.T) {
	env := newTestEnv(t)
	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "outside.env")
	if err := os.WriteFile(outsideFile, []byte("A=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	dirPath := filepath.Join(env.hostRoot, "dir")
	if err := os.MkdirAll(dirPath, 0o700); err != nil {
		t.Fatal(err)
	}
	base := func() RunSpec {
		return RunSpec{Name: "cloudif-demo-web", Image: "cloudif-demo-web:latest"}
	}
	manyLabels := map[string]string{}
	for i := 0; i < maxLabels+1; i++ {
		manyLabels["k"+strings.Repeat("x", i)] = "v"
	}
	manyAliases := make([]string, maxAliases+1)
	for i := range manyAliases {
		manyAliases[i] = "cloudif-alias"
	}
	manyArgs := make([]string, maxCommandArgs+1)
	for i := range manyArgs {
		manyArgs[i] = "arg"
	}
	cases := []struct {
		name   string
		mutate func(*RunSpec)
		want   error
	}{
		{"name not allowlisted", func(s *RunSpec) { s.Name = "komodo" }, ErrNotAllowed},
		{"name invalid chars", func(s *RunSpec) { s.Name = "cloudif demo" }, ErrInvalid},
		{"name flag-like", func(s *RunSpec) { s.Name = "-evil" }, ErrInvalid},
		{"name is allowlisted id", func(s *RunSpec) { s.Name = testContainerID }, ErrNotAllowed},
		{"image not allowlisted", func(s *RunSpec) { s.Image = "ubuntu:22.04" }, ErrNotAllowed},
		{"image invalid tag", func(s *RunSpec) { s.Image = "cloudif/demo:bad tag" }, ErrInvalid},
		{"restart policy unknown", func(s *RunSpec) { s.RestartPolicy = "sometimes" }, ErrInvalid},
		{"network not allowlisted", func(s *RunSpec) { s.Network = "bridge" }, ErrNotAllowed},
		{"alias not allowlisted", func(s *RunSpec) {
			s.Network = "cloudif-publications"
			s.NetworkAliases = []string{"komodo"}
		}, ErrNotAllowed},
		{"alias without network", func(s *RunSpec) { s.NetworkAliases = []string{"cloudif-p1-active-web"} }, ErrInvalid},
		{"alias invalid", func(s *RunSpec) {
			s.Network = "cloudif-publications"
			s.NetworkAliases = []string{"bad alias"}
		}, ErrInvalid},
		{"too many aliases", func(s *RunSpec) { s.NetworkAliases = manyAliases }, ErrInvalid},
		{"label key invalid", func(s *RunSpec) { s.Labels = map[string]string{"bad key": "v"} }, ErrInvalid},
		{"label value invalid", func(s *RunSpec) { s.Labels = map[string]string{"k": "bad value"} }, ErrInvalid},
		{"too many labels", func(s *RunSpec) { s.Labels = manyLabels }, ErrInvalid},
		{"env key with equals", func(s *RunSpec) { s.EnvKeys = []string{"A=B"} }, ErrInvalid},
		{"env key starts with digit", func(s *RunSpec) { s.EnvKeys = []string{"1TOKEN"} }, ErrInvalid},
		{"env file relative", func(s *RunSpec) { s.EnvFiles = []string{"runtime.env"} }, ErrInvalid},
		{"env file outside roots", func(s *RunSpec) { s.EnvFiles = []string{outsideFile} }, ErrNotAllowed},
		{"env file is directory", func(s *RunSpec) { s.EnvFiles = []string{dirPath} }, ErrInvalid},
		{"mount source outside roots", func(s *RunSpec) {
			s.Mounts = []BindMount{{Source: outsideFile, Target: "/data"}}
		}, ErrNotAllowed},
		{"mount target relative", func(s *RunSpec) {
			s.Mounts = []BindMount{{Source: dirPath, Target: "var/www"}}
		}, ErrInvalid},
		{"mount target traversal", func(s *RunSpec) {
			s.Mounts = []BindMount{{Source: dirPath, Target: "/a/../b"}}
		}, ErrInvalid},
		{"health command control char", func(s *RunSpec) {
			s.HealthCheck = &HealthCheck{Command: "curl\nrm -rf /"}
		}, ErrInvalid},
		{"health interval too small", func(s *RunSpec) {
			s.HealthCheck = &HealthCheck{Command: "true", Interval: 100 * time.Microsecond}
		}, ErrInvalid},
		{"health retries too large", func(s *RunSpec) {
			s.HealthCheck = &HealthCheck{Command: "true", Retries: 1001}
		}, ErrInvalid},
		{"entrypoint flag-like", func(s *RunSpec) { s.Entrypoint = "--privileged" }, ErrInvalid},
		{"entrypoint with space", func(s *RunSpec) { s.Entrypoint = "node --inspect" }, ErrInvalid},
		{"command with nul", func(s *RunSpec) { s.Command = []string{"a\x00b"} }, ErrInvalid},
		{"command too many args", func(s *RunSpec) { s.Command = manyArgs }, ErrInvalid},
		{"command arg too long", func(s *RunSpec) { s.Command = []string{strings.Repeat("a", maxArgLength+1)} }, ErrInvalid},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			host, stub := newHostForTest(t, env, nil)
			spec := base()
			tc.mutate(&spec)
			_, err := host.Run(context.Background(), spec)
			if !errors.Is(err, tc.want) {
				t.Fatalf("Run error = %v, want %v", err, tc.want)
			}
			if len(stub.snapshot()) != 0 {
				t.Errorf("runner was called for rejected spec")
			}
		})
	}
}

func TestRunMalformedOutput(t *testing.T) {
	env := newTestEnv(t)
	host, _ := newHostForTest(t, env, func(string, []string) hostcmd.Result {
		return hostcmd.Result{ExitCode: 0, Stdout: "not-a-container-id\n"}
	})
	_, err := host.Run(context.Background(), RunSpec{Name: "cloudif-demo-web", Image: "cloudif-demo-web:latest"})
	if !errors.Is(err, ErrUnexpected) {
		t.Fatalf("run output = %v, want ErrUnexpected", err)
	}
	if strings.Contains(err.Error(), "not-a-container-id") {
		t.Errorf("error echoes output: %q", err.Error())
	}
}

func TestLifecycleArgvAndTimeouts(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	cases := []struct {
		name        string
		run         func(*HostOps) error
		wantArgs    []string
		wantTimeout time.Duration
	}{
		{
			name:        "start",
			run:         func(h *HostOps) error { return h.Start(ctx, "cloudif-demo-web") },
			wantArgs:    []string{"start", "cloudif-demo-web"},
			wantTimeout: 30 * time.Second,
		},
		{
			name:        "start by allowlisted id prefix",
			run:         func(h *HostOps) error { return h.Start(ctx, testContainerID[:12]) },
			wantArgs:    []string{"start", testContainerID[:12]},
			wantTimeout: 30 * time.Second,
		},
		{
			name:        "stop default grace",
			run:         func(h *HostOps) error { return h.Stop(ctx, "cloudif-demo-web", 0) },
			wantArgs:    []string{"stop", "cloudif-demo-web"},
			wantTimeout: 45 * time.Second,
		},
		{
			name:        "stop grace 20",
			run:         func(h *HostOps) error { return h.Stop(ctx, "cloudif-demo-web", 20) },
			wantArgs:    []string{"stop", "--time", "20", "cloudif-demo-web"},
			wantTimeout: 65 * time.Second,
		},
		{
			name:        "restart grace 10",
			run:         func(h *HostOps) error { return h.Restart(ctx, "cloudif-demo-web", 10) },
			wantArgs:    []string{"restart", "--time", "10", "cloudif-demo-web"},
			wantTimeout: 55 * time.Second,
		},
		{
			name:        "restart default grace",
			run:         func(h *HostOps) error { return h.Restart(ctx, "cloudif-demo-web", 0) },
			wantArgs:    []string{"restart", "cloudif-demo-web"},
			wantTimeout: 45 * time.Second,
		},
		{
			name:        "remove plain",
			run:         func(h *HostOps) error { return h.Remove(ctx, "cloudif-demo-web", RemoveOptions{}) },
			wantArgs:    []string{"rm", "cloudif-demo-web"},
			wantTimeout: 60 * time.Second,
		},
		{
			name: "remove force volumes",
			run: func(h *HostOps) error {
				return h.Remove(ctx, "cloudif-demo-web", RemoveOptions{Force: true, Volumes: true})
			},
			wantArgs:    []string{"rm", "--force", "--volumes", "cloudif-demo-web"},
			wantTimeout: 60 * time.Second,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			host, stub := newHostForTest(t, env, nil)
			if err := tc.run(host); err != nil {
				t.Fatalf("run: %v", err)
			}
			calls := stub.snapshot()
			if len(calls) != 1 {
				t.Fatalf("calls = %d", len(calls))
			}
			if calls[0].name != Binary || calls[0].stdin != "" {
				t.Errorf("runner name=%q stdin=%q", calls[0].name, calls[0].stdin)
			}
			assertArgs(t, calls[0].args, tc.wantArgs)
			if calls[0].timeout != tc.wantTimeout {
				t.Errorf("timeout = %v, want %v", calls[0].timeout, tc.wantTimeout)
			}
		})
	}
}

func TestLifecycleValidation(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	cases := []struct {
		name string
		run  func(*HostOps) error
		want error
	}{
		{"start foreign", func(h *HostOps) error { return h.Start(ctx, "komodo") }, ErrNotAllowed},
		{"start invalid", func(h *HostOps) error { return h.Start(ctx, "bad name") }, ErrInvalid},
		{"start unknown id", func(h *HostOps) error { return h.Start(ctx, strings.Repeat("f", 64)) }, ErrNotAllowed},
		{"stop negative grace", func(h *HostOps) error { return h.Stop(ctx, "cloudif-demo-web", -1) }, ErrInvalid},
		{"stop grace too large", func(h *HostOps) error { return h.Stop(ctx, "cloudif-demo-web", MaxGraceSeconds+1) }, ErrInvalid},
		{"stop foreign", func(h *HostOps) error { return h.Stop(ctx, "mongo", 5) }, ErrNotAllowed},
		{"restart negative grace", func(h *HostOps) error { return h.Restart(ctx, "cloudif-demo-web", -1) }, ErrInvalid},
		{"restart too large", func(h *HostOps) error { return h.Restart(ctx, "cloudif-demo-web", MaxGraceSeconds+1) }, ErrInvalid},
		{"restart foreign", func(h *HostOps) error { return h.Restart(ctx, "mongo", 5) }, ErrNotAllowed},
		{"remove foreign", func(h *HostOps) error { return h.Remove(ctx, "mongo", RemoveOptions{Force: true}) }, ErrNotAllowed},
		{"remove invalid", func(h *HostOps) error { return h.Remove(ctx, "-f", RemoveOptions{}) }, ErrInvalid},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			host, stub := newHostForTest(t, env, nil)
			if err := tc.run(host); !errors.Is(err, tc.want) {
				t.Fatalf("error = %v, want %v", err, tc.want)
			}
			if len(stub.snapshot()) != 0 {
				t.Errorf("runner was called for rejected input")
			}
		})
	}
}

func TestCommitArgv(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	host, stub := newHostForTest(t, env, func(string, []string) hostcmd.Result {
		return hostcmd.Result{ExitCode: 0, Stdout: "sha256:" + strings.Repeat("b", 64) + "\n"}
	})
	id, err := host.Commit(ctx, CommitSpec{Container: "cloudif-demo-web", Image: "cloudif/demo-web:snap"})
	if err != nil {
		t.Fatal(err)
	}
	if id != "sha256:"+strings.Repeat("b", 64) {
		t.Errorf("image id = %q", id)
	}
	calls := stub.snapshot()
	if len(calls) != 1 {
		t.Fatalf("calls = %d", len(calls))
	}
	assertArgs(t, calls[0].args, []string{"commit", "--pause=true", "cloudif-demo-web", "cloudif/demo-web:snap"})
	if calls[0].timeout != 300*time.Second || calls[0].stdin != "" {
		t.Errorf("timeout=%v stdin=%q", calls[0].timeout, calls[0].stdin)
	}

	// NoPause emits --pause=false and a bare 64-hex stdout is normalized.
	stub.handler = func(string, []string) hostcmd.Result {
		return hostcmd.Result{ExitCode: 0, Stdout: strings.Repeat("c", 64) + "\n"}
	}
	id, err = host.Commit(ctx, CommitSpec{Container: testContainerID[:12], Image: "cloudif-demo-web:snap", NoPause: true})
	if err != nil {
		t.Fatal(err)
	}
	if id != "sha256:"+strings.Repeat("c", 64) {
		t.Errorf("normalized image id = %q", id)
	}
	assertArgs(t, stub.snapshot()[1].args, []string{"commit", "--pause=false", testContainerID[:12], "cloudif-demo-web:snap"})

	before := len(stub.snapshot())
	if _, err := host.Commit(ctx, CommitSpec{Container: "komodo", Image: "cloudif/demo-web:snap"}); !errors.Is(err, ErrNotAllowed) {
		t.Errorf("foreign container = %v", err)
	}
	if _, err := host.Commit(ctx, CommitSpec{Container: "cloudif-demo-web", Image: "cloudif/demo-web"}); !errors.Is(err, ErrInvalid) {
		t.Errorf("target without tag = %v", err)
	}
	if _, err := host.Commit(ctx, CommitSpec{Container: "cloudif-demo-web", Image: "ubuntu:snap"}); !errors.Is(err, ErrNotAllowed) {
		t.Errorf("foreign target = %v", err)
	}
	if _, err := host.Commit(ctx, CommitSpec{Container: "cloudif-demo-web", Image: "cloudif/demo-web:snap@sha256:" + strings.Repeat("a", 64)}); !errors.Is(err, ErrInvalid) {
		t.Errorf("target with digest = %v", err)
	}
	if len(stub.snapshot()) != before {
		t.Errorf("runner called for rejected commit")
	}

	// Malformed output is rejected without echoing it.
	stub.handler = func(string, []string) hostcmd.Result {
		return hostcmd.Result{ExitCode: 0, Stdout: "not-an-image-id\n"}
	}
	_, err = host.Commit(ctx, CommitSpec{Container: "cloudif-demo-web", Image: "cloudif/demo-web:snap"})
	if !errors.Is(err, ErrUnexpected) || strings.Contains(err.Error(), "not-an-image-id") {
		t.Errorf("malformed commit output = %v", err)
	}
}

func TestCommitChangeArgv(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	host, stub := newHostForTest(t, env, func(string, []string) hostcmd.Result {
		return hostcmd.Result{ExitCode: 0, Stdout: "sha256:" + strings.Repeat("b", 64) + "\n"}
	})
	_, err := host.Commit(ctx, CommitSpec{
		Container: "cloudif-demo-web", Image: "cloudif/demo-web:snap",
		Entrypoint: []string{"node"}, HasEntrypoint: true,
		Cmd: []string{"app.js"}, HasCmd: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	assertArgs(t, stub.snapshot()[0].args, []string{
		"commit", "--pause=true",
		"--change", `ENTRYPOINT ["node"]`,
		"--change", `CMD ["app.js"]`,
		"cloudif-demo-web", "cloudif/demo-web:snap",
	})

	// A present-but-empty list is emitted as an explicit empty JSON array.
	_, err = host.Commit(ctx, CommitSpec{
		Container: "cloudif-demo-web", Image: "cloudif/demo-web:snap",
		Entrypoint: []string{}, HasEntrypoint: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	assertArgs(t, stub.snapshot()[1].args, []string{
		"commit", "--pause=true", "--change", "ENTRYPOINT []",
		"cloudif-demo-web", "cloudif/demo-web:snap",
	})

	before := len(stub.snapshot())
	if _, err := host.Commit(ctx, CommitSpec{
		Container: "cloudif-demo-web", Image: "cloudif/demo-web:snap",
		Cmd: []string{"bad\ncmd"}, HasCmd: true,
	}); !errors.Is(err, ErrInvalid) {
		t.Errorf("control char in cmd = %v", err)
	}
	if len(stub.snapshot()) != before {
		t.Errorf("runner called for rejected commit change")
	}
}

func TestBuildArgv(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	contextDir := filepath.Join(env.buildRoot, "cloudif-demo")
	dockerfile := filepath.Join(contextDir, ".cloudif", "Dockerfile.runtime")
	if err := os.MkdirAll(filepath.Dir(dockerfile), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dockerfile, []byte("FROM scratch\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	host, stub := newHostForTest(t, env, func(string, []string) hostcmd.Result {
		return hostcmd.Result{ExitCode: 0, Stdout: "sha256:" + strings.Repeat("d", 64) + "\n"}
	})
	spec := BuildSpec{
		Tag:          "cloudif/demo-web:base",
		ContextDir:   contextDir,
		Dockerfile:   ".cloudif/Dockerfile.runtime",
		NoCache:      true,
		BuildArgKeys: []string{"NPM_TOKEN"},
		Labels:       map[string]string{"org.cloudiff.kind": "web"},
		Target:       "runtime",
	}
	id, err := host.Build(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	if id != "sha256:"+strings.Repeat("d", 64) {
		t.Errorf("image id = %q", id)
	}
	calls := stub.snapshot()
	if len(calls) != 1 {
		t.Fatalf("calls = %d", len(calls))
	}
	if calls[0].timeout != 600*time.Second || calls[0].stdin != "" {
		t.Errorf("timeout=%v stdin=%q", calls[0].timeout, calls[0].stdin)
	}
	wantArgs := []string{
		"build", "--quiet", "--pull=false",
		"--tag", "cloudif/demo-web:base",
		"--file", resolvePath(t, dockerfile),
		"--no-cache",
		"--build-arg", "NPM_TOKEN",
		"--label", "org.cloudiff.kind=web",
		"--target", "runtime",
		resolvePath(t, contextDir),
	}
	assertArgs(t, calls[0].args, wantArgs)
	for _, arg := range calls[0].args {
		if strings.Contains(arg, "NPM_TOKEN=") {
			t.Errorf("build arg value syntax present in argv: %q", arg)
		}
	}

	// Default Dockerfile, pull=true, no labels/args/target.
	if err := os.WriteFile(filepath.Join(contextDir, "Dockerfile"), []byte("FROM scratch\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	stub.handler = func(string, []string) hostcmd.Result {
		return hostcmd.Result{ExitCode: 0, Stdout: "sha256:" + strings.Repeat("e", 64)}
	}
	if _, err := host.Build(ctx, BuildSpec{Tag: "cloudif-demo-web:base", ContextDir: contextDir, Pull: true}); err != nil {
		t.Fatal(err)
	}
	wantDefault := []string{
		"build", "--quiet", "--pull=true",
		"--tag", "cloudif-demo-web:base",
		"--file", resolvePath(t, filepath.Join(contextDir, "Dockerfile")),
		resolvePath(t, contextDir),
	}
	assertArgs(t, stub.snapshot()[1].args, wantDefault)
}

func TestBuildValidation(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	contextDir := filepath.Join(env.buildRoot, "cloudif-demo")
	if err := os.MkdirAll(contextDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(contextDir, "Dockerfile"), []byte("FROM scratch\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	outsideDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(outsideDir, "Dockerfile"), []byte("FROM scratch\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	base := func() BuildSpec {
		return BuildSpec{Tag: "cloudif/demo-web:base", ContextDir: contextDir}
	}
	cases := []struct {
		name   string
		mutate func(*BuildSpec)
		want   error
	}{
		{"context outside roots", func(s *BuildSpec) { s.ContextDir = outsideDir }, ErrNotAllowed},
		{"context relative", func(s *BuildSpec) { s.ContextDir = "cloudif-demo" }, ErrInvalid},
		{"context missing", func(s *BuildSpec) { s.ContextDir = filepath.Join(env.buildRoot, "missing") }, ErrInvalid},
		{"context is a file", func(s *BuildSpec) { s.ContextDir = filepath.Join(contextDir, "Dockerfile") }, ErrInvalid},
		{"dockerfile traversal", func(s *BuildSpec) { s.Dockerfile = "../Dockerfile" }, ErrInvalid},
		{"dockerfile nested traversal", func(s *BuildSpec) { s.Dockerfile = "a/../../Dockerfile" }, ErrInvalid},
		{"dockerfile absolute", func(s *BuildSpec) { s.Dockerfile = "/etc/passwd" }, ErrInvalid},
		{"dockerfile missing", func(s *BuildSpec) { s.Dockerfile = "nope/Dockerfile" }, ErrInvalid},
		{"tag without tag", func(s *BuildSpec) { s.Tag = "cloudif/demo-web" }, ErrInvalid},
		{"tag foreign", func(s *BuildSpec) { s.Tag = "ubuntu:base" }, ErrNotAllowed},
		{"build arg value syntax", func(s *BuildSpec) { s.BuildArgKeys = []string{"A=B"} }, ErrInvalid},
		{"target invalid", func(s *BuildSpec) { s.Target = "bad target" }, ErrInvalid},
		{"label invalid", func(s *BuildSpec) { s.Labels = map[string]string{"bad key": "v"} }, ErrInvalid},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			host, stub := newHostForTest(t, env, nil)
			spec := base()
			tc.mutate(&spec)
			if _, err := host.Build(ctx, spec); !errors.Is(err, tc.want) {
				t.Fatalf("Build error = %v, want %v", err, tc.want)
			}
			if len(stub.snapshot()) != 0 {
				t.Errorf("runner was called for rejected build")
			}
		})
	}

	// Symlinked Dockerfile pointing outside the context is refused.
	outsideFile := filepath.Join(outsideDir, "Dockerfile")
	link := filepath.Join(contextDir, "Dockerfile.link")
	if err := os.Symlink(outsideFile, link); err != nil {
		t.Logf("symlink unavailable, skipping escape case: %v", err)
		return
	}
	host, stub := newHostForTest(t, env, nil)
	if _, err := host.Build(ctx, BuildSpec{Tag: "cloudif/demo-web:base", ContextDir: contextDir, Dockerfile: "Dockerfile.link"}); !errors.Is(err, ErrNotAllowed) {
		t.Errorf("symlink Dockerfile escape = %v, want ErrNotAllowed", err)
	}
	if len(stub.snapshot()) != 0 {
		t.Errorf("runner was called for symlink escape")
	}
}

func TestNetworkArgv(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	cases := []struct {
		name     string
		run      func(*HostOps) error
		wantArgs []string
	}{
		{
			name: "connect with alias",
			run: func(h *HostOps) error {
				return h.NetworkConnect(ctx, NetworkConnectSpec{
					Network:   "cloudif-publications",
					Container: "cloudif-demo-web",
					Aliases:   []string{"cloudif-p1-active-web"},
				})
			},
			wantArgs: []string{"network", "connect", "--alias", "cloudif-p1-active-web", "cloudif-publications", "cloudif-demo-web"},
		},
		{
			name: "connect without alias",
			run: func(h *HostOps) error {
				return h.NetworkConnect(ctx, NetworkConnectSpec{
					Network:   "cloudif-publications",
					Container: "cloudif-demo-web",
				})
			},
			wantArgs: []string{"network", "connect", "cloudif-publications", "cloudif-demo-web"},
		},
		{
			name: "connect by allowlisted id prefix",
			run: func(h *HostOps) error {
				return h.NetworkConnect(ctx, NetworkConnectSpec{
					Network:   "cloudif-publications",
					Container: testContainerID[:12],
				})
			},
			wantArgs: []string{"network", "connect", "cloudif-publications", testContainerID[:12]},
		},
		{
			name: "disconnect plain",
			run: func(h *HostOps) error {
				return h.NetworkDisconnect(ctx, NetworkDisconnectSpec{
					Network:   "cloudif-publications",
					Container: "cloudif-demo-web",
				})
			},
			wantArgs: []string{"network", "disconnect", "cloudif-publications", "cloudif-demo-web"},
		},
		{
			name: "disconnect force",
			run: func(h *HostOps) error {
				return h.NetworkDisconnect(ctx, NetworkDisconnectSpec{
					Network:   "cloudif-publications",
					Container: "cloudif-demo-web",
					Force:     true,
				})
			},
			wantArgs: []string{"network", "disconnect", "--force", "cloudif-publications", "cloudif-demo-web"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			host, stub := newHostForTest(t, env, nil)
			if err := tc.run(host); err != nil {
				t.Fatalf("run: %v", err)
			}
			calls := stub.snapshot()
			if len(calls) != 1 {
				t.Fatalf("calls = %d", len(calls))
			}
			assertArgs(t, calls[0].args, tc.wantArgs)
			if calls[0].timeout != 30*time.Second || calls[0].stdin != "" {
				t.Errorf("timeout=%v stdin=%q", calls[0].timeout, calls[0].stdin)
			}
		})
	}

	rejects := []struct {
		name string
		run  func(*HostOps) error
		want error
	}{
		{"connect foreign network", func(h *HostOps) error {
			return h.NetworkConnect(ctx, NetworkConnectSpec{Network: "bridge", Container: "cloudif-demo-web"})
		}, ErrNotAllowed},
		{"connect foreign container", func(h *HostOps) error {
			return h.NetworkConnect(ctx, NetworkConnectSpec{Network: "cloudif-publications", Container: "komodo"})
		}, ErrNotAllowed},
		{"connect foreign alias", func(h *HostOps) error {
			return h.NetworkConnect(ctx, NetworkConnectSpec{Network: "cloudif-publications", Container: "cloudif-demo-web", Aliases: []string{"komodo"}})
		}, ErrNotAllowed},
		{"disconnect foreign network", func(h *HostOps) error {
			return h.NetworkDisconnect(ctx, NetworkDisconnectSpec{Network: "bridge", Container: "cloudif-demo-web"})
		}, ErrNotAllowed},
		{"disconnect foreign container", func(h *HostOps) error {
			return h.NetworkDisconnect(ctx, NetworkDisconnectSpec{Network: "cloudif-publications", Container: "komodo"})
		}, ErrNotAllowed},
	}
	for _, tc := range rejects {
		t.Run(tc.name, func(t *testing.T) {
			host, stub := newHostForTest(t, env, nil)
			if err := tc.run(host); !errors.Is(err, tc.want) {
				t.Fatalf("error = %v, want %v", err, tc.want)
			}
			if len(stub.snapshot()) != 0 {
				t.Errorf("runner was called for rejected input")
			}
		})
	}
}

func TestCommandErrorShapes(t *testing.T) {
	env := newTestEnv(t)
	host, stub := newHostForTest(t, env, func(string, []string) hostcmd.Result {
		return hostcmd.Result{ExitCode: -1, Err: context.DeadlineExceeded}
	})
	err := host.Start(context.Background(), "cloudif-demo-web")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("timeout error = %v, want DeadlineExceeded", err)
	}
	var ce *CommandError
	if !errors.As(err, &ce) {
		t.Fatalf("error type = %T", err)
	}
	if ce.Op != OpStart || ce.ExitCode != -1 {
		t.Errorf("command error = %+v", ce)
	}

	// Long multi-line stderr is collapsed and clipped.
	stub.handler = func(string, []string) hostcmd.Result {
		return hostcmd.Result{ExitCode: 125, Stderr: strings.Repeat("word\t", 3000) + "\nsecond line"}
	}
	err = host.Start(context.Background(), "cloudif-demo-web")
	if !errors.As(err, &ce) {
		t.Fatalf("error type = %T", err)
	}
	if ce.ExitCode != 125 || ce.Detail == "" || len(ce.Detail) > maxErrorDetail {
		t.Errorf("detail len=%d exit=%d", len(ce.Detail), ce.ExitCode)
	}
	if strings.ContainsAny(ce.Detail, "\n	") {
		t.Errorf("detail not collapsed: %q", ce.Detail)
	}

	// A failing command that writes sensitive data to stdout must not have
	// that stdout copied into the error (inspect prints Env values there).
	stub.handler = func(string, []string) hostcmd.Result {
		return hostcmd.Result{ExitCode: 1, Stdout: "SECRET_FROM_STDOUT", Stderr: "plain failure"}
	}
	_, err = host.InspectContainer(context.Background(), "cloudif-demo-web")
	if err == nil {
		t.Fatal("expected failure")
	}
	if strings.Contains(err.Error(), "SECRET_FROM_STDOUT") {
		t.Errorf("error leaked stdout payload: %q", err.Error())
	}
	if !strings.Contains(err.Error(), "plain failure") {
		t.Errorf("error lost stderr detail: %q", err.Error())
	}
}

func TestLoggerNeverLogsArgvRefsOrOutput(t *testing.T) {
	env := newTestEnv(t)
	envFile := filepath.Join(env.hostRoot, "runtime.env")
	if err := os.WriteFile(envFile, []byte("DB_PASSWORD=LOG_SECRET_FILE_CONTENT\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	stub := &stubRunner{handler: func(string, []string) hostcmd.Result {
		return hostcmd.Result{ExitCode: 0, Stdout: strings.Repeat("a", 64)}
	}}
	host, err := NewHost(HostOptions{Runner: stub, Policy: env.policy, Logger: logger})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := host.Run(context.Background(), RunSpec{
		Name:     "cloudif-demo-web",
		Image:    "cloudif-demo-web:latest",
		EnvKeys:  []string{"DB_PASSWORD"},
		EnvFiles: []string{envFile},
	}); err != nil {
		t.Fatal(err)
	}
	stub.handler = func(string, []string) hostcmd.Result {
		return hostcmd.Result{ExitCode: 1, Stderr: "LOG_SECRET_STDERR command failed"}
	}
	if err := host.Start(context.Background(), "cloudif-demo-web"); err == nil {
		t.Fatal("expected failure")
	}
	logs := buf.String()
	for _, must := range []string{"op=Run", "op=Start", "ok=true", "ok=false"} {
		if !strings.Contains(logs, must) {
			t.Errorf("logs missing %q: %s", must, logs)
		}
	}
	for _, forbidden := range []string{
		"LOG_SECRET_FILE_CONTENT",
		"LOG_SECRET_STDERR",
		"cloudif-demo-web",
		"DB_PASSWORD",
		"--env",
		"runtime.env",
	} {
		if strings.Contains(logs, forbidden) {
			t.Errorf("logs leaked %q: %s", forbidden, logs)
		}
	}
}

func TestHostTimeoutOverrideAndNilContext(t *testing.T) {
	env := newTestEnv(t)
	runID := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	stub := &stubRunner{handler: func(name string, args []string) hostcmd.Result {
		if len(args) > 0 && args[0] == "image" {
			return hostcmd.Result{ExitCode: 0, Stdout: `[{"Id":"sha256:` + testImageIDHex + `","RepoTags":["cloudif-demo-web:latest"]}]`}
		}
		return hostcmd.Result{ExitCode: 0, Stdout: runID}
	}}
	host, err := NewHost(HostOptions{
		Runner:   stub,
		Policy:   env.policy,
		Timeouts: Timeouts{Inspect: 3 * time.Second}, // other fields fall back to defaults
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := host.InspectImage(nil, "cloudif-demo-web:latest"); err != nil {
		t.Fatalf("inspect with nil context: %v", err)
	}
	if err := host.Start(nil, "cloudif-demo-web"); err != nil {
		t.Fatalf("start with nil context: %v", err)
	}
	calls := stub.snapshot()
	if len(calls) != 2 {
		t.Fatalf("calls = %d", len(calls))
	}
	if calls[0].timeout != 3*time.Second {
		t.Errorf("inspect timeout = %v, want 3s", calls[0].timeout)
	}
	if calls[1].timeout != 30*time.Second {
		t.Errorf("start timeout = %v, want default 30s", calls[1].timeout)
	}
}
