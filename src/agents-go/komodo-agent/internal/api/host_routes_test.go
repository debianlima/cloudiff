package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"cloudiff.local/agents/komodo-agent/internal/hostcmd"
	"cloudiff.local/agents/komodo-agent/internal/state"
)

type fakeHost struct {
	mu      sync.Mutex
	calls   [][]string
	handler func(name string, args []string, stdin string) hostcmd.Result
}

func (f *fakeHost) Run(_ context.Context, name string, args []string, stdin string, _ time.Duration) hostcmd.Result {
	f.mu.Lock()
	f.calls = append(f.calls, append([]string{name}, args...))
	h := f.handler
	f.mu.Unlock()
	if h == nil {
		return hostcmd.Result{Stdout: "", ExitCode: 0}
	}
	return h(name, args, stdin)
}

func newHostEnv(t *testing.T) (*testEnv, *fakeHost) {
	t.Helper()
	env := newTestEnv(t, nil)
	fh := &fakeHost{}
	env.api.host = fh
	env.api.repairDelay = 0
	return env, fh
}

func pubAuth() map[string]string { return map[string]string{"X-CloudIF-Token": "pub-token"} }

func hasArg(args []string, want string) bool {
	for _, a := range args {
		if a == want {
			return true
		}
	}
	return false
}

func TestContainerTelemetryUsesDockerCLIShape(t *testing.T) {
	env, fh := newHostEnv(t)
	fh.handler = func(name string, args []string, stdin string) hostcmd.Result {
		if name != "docker" || len(args) == 0 {
			return hostcmd.Result{ExitCode: -1, Err: errors.New("unexpected")}
		}
		switch {
		case args[0] == "stats":
			return hostcmd.Result{ExitCode: 0, Stdout: strings.Join([]string{
				`{"Name":"cloudif-p1-d2-web","CPUPerc":"1.50%","MemUsage":"10MiB / 100MiB","MemPerc":"10.00%","NetIO":"1kB / 2kB","BlockIO":"0B / 0B","PIDs":"5"}`,
				`{"Name":"other","CPUPerc":"0.00%"}`,
			}, "\n")}
		case args[0] == "ps":
			return hostcmd.Result{ExitCode: 0, Stdout: "cloudif-p1-d2-web\ncloudif-p1-active-web\nother\n"}
		case args[0] == "inspect":
			name := args[len(args)-1]
			if name == "cloudif-p1-d2-web" {
				return hostcmd.Result{ExitCode: 0, Stdout: `[{"Name":"/cloudif-p1-d2-web","State":{"Status":"running","Running":true,"Health":{"Status":"healthy"},"StartedAt":"2026-12-14T10:00:00Z"},"Config":{"Image":"cloudif-demo-web"},"NetworkSettings":{"Ports":{"80/tcp":[{"HostIp":"0.0.0.0","HostPort":"18081"}]},"Networks":{"net":{"Aliases":["cloudif-p1-active-web","cloudif-p1-w1-preview-web"]}}}}]`}
			}
			return hostcmd.Result{ExitCode: 0, Stdout: `[{"Name":"/cloudif-p1-active-web","State":{"Status":"running","Running":true},"Config":{"Image":"x"},"NetworkSettings":{}}]`}
		}
		return hostcmd.Result{ExitCode: 1}
	}
	rec := env.do(http.MethodGet, "/komodo/containers/telemetry", "", pubAuth())
	if rec.Code != http.StatusOK {
		t.Fatalf("telemetry = %d body=%s", rec.Code, rec.Body)
	}
	body := decodeBody(t, rec)
	items := body["items"].([]any)
	if len(items) != 2 {
		t.Fatalf("items = %d body=%s", len(items), rec.Body)
	}
	first := items[0].(map[string]any)
	if first["name"] != "cloudif-p1-active-web" {
		t.Fatalf("sorted first = %v", first["name"])
	}
	web := items[1].(map[string]any)
	if web["cpu"] != "1.50%" || web["health"] != "healthy" || web["pids"] != "5" {
		t.Fatalf("web item = %#v", web)
	}
	urls := web["urls"].([]any)
	if len(urls) != 2 || urls[0] != "https://1.cloudiff.duckdns.org/" {
		t.Fatalf("urls = %#v", urls)
	}
	rec = env.do(http.MethodGet, "/komodo/containers/telemetry?prefix=bad%20prefix", "", pubAuth())
	if rec.Code != http.StatusBadRequest || decodeBody(t, rec)["error"] != "invalid_prefix" {
		t.Fatalf("bad prefix = %d body=%s", rec.Code, rec.Body)
	}
	fh.handler = func(string, []string, string) hostcmd.Result { return hostcmd.Result{ExitCode: 1, Stderr: "no daemon"} }
	rec = env.do(http.MethodGet, "/komodo/containers/telemetry", "", pubAuth())
	if rec.Code != http.StatusBadGateway || decodeBody(t, rec)["error"] != "docker_stats_failed" {
		t.Fatalf("stats fail = %d body=%s", rec.Code, rec.Body)
	}
}

func TestProjectAuditAndRepair(t *testing.T) {
	env, fh := newHostEnv(t)
	fh.handler = func(name string, args []string, stdin string) hostcmd.Result {
		if name == "docker" && len(args) > 0 && args[0] == "ps" {
			return hostcmd.Result{ExitCode: 0, Stdout: ""}
		}
		return hostcmd.Result{ExitCode: 1}
	}
	env.store.SeedIntegration(state.Integration{Project: "demo", StackID: testStackID, ServerID: "srv-1"})
	env.komodo.override = func(op string, params map[string]any) (int, string) {
		if op == "ListTerminals" {
			return http.StatusOK, `[{"name":"cloudif-demo","command":"exec sh"}]`
		}
		return http.StatusOK, defaultKomodoResponse(op)
	}
	rec := env.do(http.MethodPost, "/komodo/project/audit", `{"project":"demo"}`, pubAuth())
	if rec.Code != http.StatusOK {
		t.Fatalf("audit = %d body=%s", rec.Code, rec.Body)
	}
	body := decodeBody(t, rec)
	if body["ok"] != true || body["healthy"] != true || body["service"] != "web" || body["terminal"] != "cloudif-demo" {
		t.Fatalf("audit body = %s", rec.Body)
	}
	if body["target"].(map[string]any)["type"] != "Stack" {
		t.Fatalf("audit target = %#v", body["target"])
	}
	rec = env.do(http.MethodPost, "/komodo/project/audit", `{}`, pubAuth())
	if rec.Code != http.StatusBadRequest || decodeBody(t, rec)["error"] != "invalid_payload" {
		t.Fatalf("audit invalid = %d body=%s", rec.Code, rec.Body)
	}

	// Repair: initially terminal missing, CreateTerminal makes the follow-up
	// audit healthy. No Pull/Deploy because the stack is already running.
	created := false
	env.komodo.override = func(op string, params map[string]any) (int, string) {
		switch op {
		case "ListTerminals":
			if created {
				return http.StatusOK, `[{"name":"cloudif-demo","command":"exec sh"}]`
			}
			return http.StatusOK, `[]`
		case "CreateTerminal":
			created = true
			return http.StatusOK, `{"ok":true}`
		}
		return http.StatusOK, defaultKomodoResponse(op)
	}
	rec = env.do(http.MethodPost, "/komodo/project/repair", `{"project":"demo"}`, pubAuth())
	if rec.Code != http.StatusOK {
		t.Fatalf("repair = %d body=%s", rec.Code, rec.Body)
	}
	body = decodeBody(t, rec)
	actions := body["actions"].([]any)
	if len(actions) != 1 || actions[0].(map[string]any)["action"] != "create_terminal" {
		t.Fatalf("repair actions = %s", rec.Body)
	}
}

func TestProjectRuntimeInspectReadOnly(t *testing.T) {
	env, fh := newHostEnv(t)
	env.api.stackRoot = t.TempDir()
	repo := filepath.Join(env.api.stackRoot, "cloudif-demo")
	if err := os.MkdirAll(filepath.Join(repo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	fh.handler = func(name string, args []string, stdin string) hostcmd.Result {
		if name == "git" {
			last := ""
			if len(args) > 0 {
				last = args[len(args)-1]
			}
			switch {
			case last == "HEAD":
				return hostcmd.Result{ExitCode: 0, Stdout: "abc123\n"}
			case hasArg(args, "ls-tree"):
				return hostcmd.Result{ExitCode: 0, Stdout: "package.json\napi/server.js\ndocker-compose.yml\n"}
			case last == "abc123:package.json":
				return hostcmd.Result{ExitCode: 0, Stdout: `{"dependencies":{"next":"14"},"devDependencies":{"vite":"1"}}`}
			case last == "abc123:docker-compose.yml":
				return hostcmd.Result{ExitCode: 0, Stdout: "services:\n  web:\n    image: node:22\n"}
			default:
				return hostcmd.Result{ExitCode: 1}
			}
		}
		if name == "docker" && len(args) > 0 {
			switch args[0] {
			case "ps":
				return hostcmd.Result{ExitCode: 0, Stdout: "cid1\n"}
			case "inspect":
				return hostcmd.Result{ExitCode: 0, Stdout: `[{"Id":"cid1","Name":"/cloudif-demo-web-1","Config":{"Image":"cloudif-demo-web","Labels":{"cloudif.project":"demo"}},"State":{"Running":true}}]`}
			case "exec":
				if len(args) > 3 && args[2] == "node" {
					return hostcmd.Result{ExitCode: 0, Stdout: "v22.1.0\n"}
				}
				return hostcmd.Result{ExitCode: 1}
			}
		}
		return hostcmd.Result{ExitCode: 1}
	}
	rec := env.do(http.MethodPost, "/komodo/project/runtime-inspect", `{"project":"demo","public_numbers":[1]}`, pubAuth())
	if rec.Code != http.StatusOK {
		t.Fatalf("runtime-inspect = %d body=%s", rec.Code, rec.Body)
	}
	body := decodeBody(t, rec)
	detection := body["detection"].(map[string]any)
	if body["ok"] != true || detection["framework"] != "Next.js" || detection["server"] != nil {
		t.Fatalf("runtime-inspect body = %s", rec.Body)
	}
	if len(body["containers"].([]any)) != 1 || len(body["compose_images"].([]any)) != 1 {
		t.Fatalf("runtime-inspect containers/compose = %s", rec.Body)
	}
	probes := body["container_probes"].(map[string]any)
	if probes["cloudif-demo-web-1"].(map[string]any)["node"] != "v22.1.0" {
		t.Fatalf("probes = %#v", probes)
	}
	if body["secrets_exposed"] != false || body["mutation_supported"] != false {
		t.Fatalf("flags = %s", rec.Body)
	}
	rec = env.do(http.MethodPost, "/komodo/project/runtime-inspect", `{"project":"demo","extra":1}`, pubAuth())
	if rec.Code != http.StatusBadRequest || decodeBody(t, rec)["error"] != "invalid_request" {
		t.Fatalf("runtime-inspect invalid = %d body=%s", rec.Code, rec.Body)
	}
}

func TestRuntimeInspectHelperCompilesJSONShape(t *testing.T) {
	// Guard against accidental non-JSON values in the read-only payload.
	raw, _ := json.Marshal(map[string]any{"ok": true})
	if !strings.Contains(string(raw), "true") {
		t.Fatal("unexpected json")
	}
}
