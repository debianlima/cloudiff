package authz

import (
	"context"
	"encoding/json"
	"errors"
	"os/exec"
	"strings"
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

type fakeRunner struct {
	calls []recordedCall
	fn    func(name string, args []string, stdin string, timeout time.Duration) hostcmd.Result
}

func (f *fakeRunner) Run(_ context.Context, name string, args []string, stdin string, timeout time.Duration) hostcmd.Result {
	f.calls = append(f.calls, recordedCall{
		name:    name,
		args:    append([]string(nil), args...),
		stdin:   stdin,
		timeout: timeout,
	})
	if f.fn != nil {
		return f.fn(name, args, stdin, timeout)
	}
	return hostcmd.Result{ExitCode: 0, Stdout: `{"ok":true}` + "\n"}
}

func decodeStdin(t *testing.T, stdin string) map[string]any {
	t.Helper()
	var raw map[string]any
	if err := json.Unmarshal([]byte(stdin), &raw); err != nil {
		t.Fatalf("stdin is not a JSON object: %v (%q)", err, stdin)
	}
	return raw
}

func asError(t *testing.T, err error) *Error {
	t.Helper()
	if err == nil {
		t.Fatal("expected a typed *authz.Error, got nil")
	}
	var ae *Error
	if !errors.As(err, &ae) {
		t.Fatalf("error type = %T, want *authz.Error: %v", err, err)
	}
	return ae
}

func TestSyncSuccessMapsPayloadWithoutShell(t *testing.T) {
	fr := &fakeRunner{fn: func(string, []string, string, time.Duration) hostcmd.Result {
		return hostcmd.Result{
			ExitCode: 0,
			Stdout:   "authz helper starting\n{\"ok\":true,\"project\":\"demo-app\",\"pending\":false,\"updated\":3}\n",
		}
	}}
	h := New(fr, "")
	res, err := h.Sync(context.Background(), Request{
		Project:  " Demo App ",
		Owner:    " Alice ",
		ACL:      []ACLEntry{{Type: "user", Subject: "bob"}, {Type: "group", Subject: "CloudIF-Professores"}},
		StackID:  "stack-1",
		StackIDs: []string{"stack-1", "stack-2"},
		RepoID:   "repo-1",
		ServerID: "srv-1",
	})
	if err != nil {
		t.Fatalf("Sync error = %v", err)
	}
	if !res.OK() || res.Pending() {
		t.Fatalf("result = %#v", res)
	}
	if got, ok := res["updated"].(json.Number); !ok || got.String() != "3" {
		t.Fatalf("updated = %#v (%T), want json.Number 3", res["updated"], res["updated"])
	}
	if len(fr.calls) != 1 {
		t.Fatalf("helper calls = %d, want 1", len(fr.calls))
	}
	call := fr.calls[0]
	if call.name != DefaultHelperPath {
		t.Fatalf("helper name = %q, want %q", call.name, DefaultHelperPath)
	}
	if len(call.args) != 0 {
		t.Fatalf("helper argv = %#v, want empty (no shell, no extra args)", call.args)
	}
	if call.timeout != 90*time.Second {
		t.Fatalf("helper timeout = %s, want 90s", call.timeout)
	}
	raw := decodeStdin(t, call.stdin)
	if len(raw) != 7 {
		t.Fatalf("payload keys = %d (%v), want exactly 7", len(raw), raw)
	}
	for _, key := range []string{"project", "owner", "acl", "stack_id", "stack_ids", "repo_id", "server_id"} {
		if _, ok := raw[key]; !ok {
			t.Fatalf("payload missing %q: %s", key, call.stdin)
		}
	}
	if raw["project"] != "demo-app" || raw["owner"] != "alice" {
		t.Fatalf("project/owner = %v/%v, want demo-app/alice", raw["project"], raw["owner"])
	}
	if raw["stack_id"] != "stack-1" || raw["repo_id"] != "repo-1" || raw["server_id"] != "srv-1" {
		t.Fatalf("resource ids = %v/%v/%v", raw["stack_id"], raw["repo_id"], raw["server_id"])
	}
	acl := raw["acl"].([]any)
	if len(acl) != 2 {
		t.Fatalf("acl = %#v", acl)
	}
	if acl[0].(map[string]any)["type"] != "user" || acl[0].(map[string]any)["subject"] != "bob" {
		t.Fatalf("acl[0] = %#v", acl[0])
	}
	if acl[1].(map[string]any)["type"] != "group" || acl[1].(map[string]any)["subject"] != "CloudIF-Professores" {
		t.Fatalf("acl[1] = %#v", acl[1])
	}
	stackIDs := raw["stack_ids"].([]any)
	if len(stackIDs) != 2 || stackIDs[0] != "stack-1" || stackIDs[1] != "stack-2" {
		t.Fatalf("stack_ids = %#v", stackIDs)
	}
}

func TestSyncPayloadExactEncoding(t *testing.T) {
	fr := &fakeRunner{}
	h := New(fr, "")
	_, err := h.Sync(context.Background(), Request{
		Project:  "demo-app",
		Owner:    "alice",
		ACL:      []ACLEntry{{Type: "user", Subject: "bob"}},
		StackID:  "s1",
		StackIDs: []string{"s1"},
		RepoID:   "r1",
		ServerID: "srv1",
	})
	if err != nil {
		t.Fatalf("Sync error = %v", err)
	}
	want := `{"project":"demo-app","owner":"alice","acl":[{"type":"user","subject":"bob"}],"stack_id":"s1","stack_ids":["s1"],"repo_id":"r1","server_id":"srv1"}`
	if got := fr.calls[0].stdin; got != want {
		t.Fatalf("stdin = %s\nwant   %s", got, want)
	}
}

func TestSyncPayloadFallbacksAndEmptyLists(t *testing.T) {
	fr := &fakeRunner{}
	h := New(fr, "")
	ctx := context.Background()

	if _, err := h.Sync(ctx, Request{Project: "Demo", Owner: "  OWNER  ", StackID: "s1"}); err != nil {
		t.Fatalf("Sync(A) error = %v", err)
	}
	raw := decodeStdin(t, fr.calls[0].stdin)
	if raw["owner"] != "owner" {
		t.Fatalf("owner = %v, want owner", raw["owner"])
	}
	if acl, ok := raw["acl"].([]any); !ok || len(acl) != 0 {
		t.Fatalf("nil acl = %#v, want []", raw["acl"])
	}
	if ids, ok := raw["stack_ids"].([]any); !ok || len(ids) != 1 || ids[0] != "s1" {
		t.Fatalf("stack_ids fallback = %#v, want [s1]", raw["stack_ids"])
	}

	if _, err := h.Sync(ctx, Request{Project: "demo", StackID: "s1", StackIDs: []string{}}); err != nil {
		t.Fatalf("Sync(B) error = %v", err)
	}
	raw = decodeStdin(t, fr.calls[1].stdin)
	if ids, ok := raw["stack_ids"].([]any); !ok || len(ids) != 0 {
		t.Fatalf("explicit empty stack_ids = %#v, want []", raw["stack_ids"])
	}

	if _, err := h.Sync(ctx, Request{Project: "demo"}); err != nil {
		t.Fatalf("Sync(C) error = %v", err)
	}
	raw = decodeStdin(t, fr.calls[2].stdin)
	if ids, ok := raw["stack_ids"].([]any); !ok || len(ids) != 0 {
		t.Fatalf("no stack id stack_ids = %#v, want []", raw["stack_ids"])
	}
	if raw["stack_id"] != "" || raw["repo_id"] != "" || raw["server_id"] != "" {
		t.Fatalf("empty resource ids = %#v", raw)
	}
}

func TestSyncAcceptsExitCodeThree(t *testing.T) {
	cases := []struct {
		name    string
		code    int
		stdout  string
		pending bool
	}{
		{name: "rc0", code: 0, stdout: `{"ok":true,"pending":false}`, pending: false},
		{name: "rc3", code: 3, stdout: `{"ok":true,"pending":true}`, pending: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fr := &fakeRunner{fn: func(string, []string, string, time.Duration) hostcmd.Result {
				return hostcmd.Result{ExitCode: tc.code, Stdout: tc.stdout + "\n"}
			}}
			res, err := New(fr, "").Sync(context.Background(), Request{Project: "demo"})
			if err != nil {
				t.Fatalf("Sync error = %v", err)
			}
			if !res.OK() || res.Pending() != tc.pending {
				t.Fatalf("result = %#v", res)
			}
		})
	}
}

func TestSyncParsesLastNonEmptyJSONLine(t *testing.T) {
	t.Run("logs before and trailing blank lines", func(t *testing.T) {
		fr := &fakeRunner{fn: func(string, []string, string, time.Duration) hostcmd.Result {
			return hostcmd.Result{
				ExitCode: 0,
				Stdout:   "starting\nwarning: deprecated flag\n{\"ok\":true,\"updated\":2}\n\n   \n",
			}
		}}
		res, err := New(fr, "").Sync(context.Background(), Request{Project: "demo"})
		if err != nil {
			t.Fatalf("Sync error = %v", err)
		}
		if !res.OK() || res["updated"].(json.Number).String() != "2" {
			t.Fatalf("result = %#v", res)
		}
	})

	t.Run("crlf line endings", func(t *testing.T) {
		fr := &fakeRunner{fn: func(string, []string, string, time.Duration) hostcmd.Result {
			return hostcmd.Result{ExitCode: 0, Stdout: "log\r\n{\"ok\":true}\r\n"}
		}}
		if _, err := New(fr, "").Sync(context.Background(), Request{Project: "demo"}); err != nil {
			t.Fatalf("Sync error = %v", err)
		}
	})

	t.Run("non-JSON last line is not rescued by an earlier JSON line", func(t *testing.T) {
		fr := &fakeRunner{fn: func(string, []string, string, time.Duration) hostcmd.Result {
			return hostcmd.Result{ExitCode: 0, Stdout: "{\"ok\":true}\ndebug: still running\n"}
		}}
		res, err := New(fr, "").Sync(context.Background(), Request{Project: "demo"})
		if res != nil {
			t.Fatalf("result = %#v, want nil on parse failure", res)
		}
		ae := asError(t, err)
		if ae.Kind != KindOutput || ae.Code != CodeSyncFailed {
			t.Fatalf("error = %#v", ae)
		}
	})
}

func TestSyncNonZeroExitLegacyParity(t *testing.T) {
	t.Run("empty stdout with stderr", func(t *testing.T) {
		fr := &fakeRunner{fn: func(string, []string, string, time.Duration) hostcmd.Result {
			return hostcmd.Result{ExitCode: 1, Stderr: "boom\n"}
		}}
		res, err := New(fr, "").Sync(context.Background(), Request{Project: "demo"})
		if res != nil {
			t.Fatalf("result = %#v, want nil", res)
		}
		ae := asError(t, err)
		if ae.Kind != KindExit || ae.Code != CodeHelperFailed || ae.ExitCode != 1 {
			t.Fatalf("error = %#v", ae)
		}
		if !strings.Contains(ae.Detail, "boom") {
			t.Fatalf("detail = %q", ae.Detail)
		}
		envelope := ae.Response()
		if envelope["ok"] != false || envelope["error"] != CodeHelperFailed || !strings.Contains(envelope["detail"].(string), "boom") {
			t.Fatalf("response = %#v", envelope)
		}
	})

	t.Run("nonzero exit with ok true is overridden", func(t *testing.T) {
		fr := &fakeRunner{fn: func(string, []string, string, time.Duration) hostcmd.Result {
			return hostcmd.Result{ExitCode: 2, Stdout: `{"ok":true}` + "\n", Stderr: "crash"}
		}}
		res, err := New(fr, "").Sync(context.Background(), Request{Project: "demo"})
		if res != nil {
			t.Fatalf("result = %#v, want nil", res)
		}
		ae := asError(t, err)
		if ae.Kind != KindExit || ae.Code != CodeHelperFailed || ae.ExitCode != 2 {
			t.Fatalf("error = %#v", ae)
		}
	})

	t.Run("nonzero exit with ok missing is overridden", func(t *testing.T) {
		fr := &fakeRunner{fn: func(string, []string, string, time.Duration) hostcmd.Result {
			return hostcmd.Result{ExitCode: 4, Stdout: `{"updated":1}` + "\n"}
		}}
		_, err := New(fr, "").Sync(context.Background(), Request{Project: "demo"})
		ae := asError(t, err)
		if ae.Kind != KindExit || ae.Code != CodeHelperFailed || ae.ExitCode != 4 {
			t.Fatalf("error = %#v", ae)
		}
	})

	t.Run("nonzero exit with helper ok false keeps helper result", func(t *testing.T) {
		fr := &fakeRunner{fn: func(string, []string, string, time.Duration) hostcmd.Result {
			return hostcmd.Result{
				ExitCode: 2,
				Stdout:   `{"ok":false,"error":"authentik_unavailable","detail":"503 from authentik"}` + "\n",
				Stderr:   "ignored",
			}
		}}
		res, err := New(fr, "").Sync(context.Background(), Request{Project: "demo"})
		if res.ErrorCode() != "authentik_unavailable" {
			t.Fatalf("result = %#v", res)
		}
		ae := asError(t, err)
		if ae.Kind != KindRejected || ae.Code != "authentik_unavailable" || ae.ExitCode != 2 {
			t.Fatalf("error = %#v", ae)
		}
		if ae.Detail != "503 from authentik" {
			t.Fatalf("detail = %q", ae.Detail)
		}
		envelope := ae.Response()
		if envelope["ok"] != false || envelope["error"] != "authentik_unavailable" || envelope["detail"] != "503 from authentik" {
			t.Fatalf("response = %#v", envelope)
		}
	})

	t.Run("nonzero exit with invalid JSON fails as sync error", func(t *testing.T) {
		fr := &fakeRunner{fn: func(string, []string, string, time.Duration) hostcmd.Result {
			return hostcmd.Result{ExitCode: 1, Stdout: "not-json\n"}
		}}
		_, err := New(fr, "").Sync(context.Background(), Request{Project: "demo"})
		ae := asError(t, err)
		if ae.Kind != KindOutput || ae.Code != CodeSyncFailed || ae.ExitCode != 1 {
			t.Fatalf("error = %#v", ae)
		}
	})

	t.Run("stderr detail keeps the legacy tail window", func(t *testing.T) {
		fr := &fakeRunner{fn: func(string, []string, string, time.Duration) hostcmd.Result {
			return hostcmd.Result{ExitCode: 1, Stderr: strings.Repeat("e", 600) + "TAIL"}
		}}
		_, err := New(fr, "").Sync(context.Background(), Request{Project: "demo"})
		ae := asError(t, err)
		if len(ae.Detail) != maxDetail || !strings.HasSuffix(ae.Detail, "TAIL") {
			t.Fatalf("detail len = %d, suffix = %q", len(ae.Detail), ae.Detail[len(ae.Detail)-10:])
		}
	})
}

func TestSyncOKFalseIsTypedFailure(t *testing.T) {
	t.Run("rc0 rejected with pending", func(t *testing.T) {
		fr := &fakeRunner{fn: func(string, []string, string, time.Duration) hostcmd.Result {
			return hostcmd.Result{ExitCode: 0, Stdout: `{"ok":false,"error":"identity_missing","detail":"alice not in authentik","pending":true}` + "\n"}
		}}
		res, err := New(fr, "").Sync(context.Background(), Request{Project: "demo"})
		if res.OK() || !res.Pending() {
			t.Fatalf("result = %#v", res)
		}
		ae := asError(t, err)
		if ae.Kind != KindRejected || ae.Code != "identity_missing" || ae.Detail != "alice not in authentik" || ae.ExitCode != 0 {
			t.Fatalf("error = %#v", ae)
		}
		if ae.Response()["pending"] != true {
			t.Fatalf("response = %#v", ae.Response())
		}
	})

	t.Run("rc3 rejected keeps exit code", func(t *testing.T) {
		fr := &fakeRunner{fn: func(string, []string, string, time.Duration) hostcmd.Result {
			return hostcmd.Result{ExitCode: 3, Stdout: `{"ok":false,"error":"identity_missing","pending":true}` + "\n"}
		}}
		_, err := New(fr, "").Sync(context.Background(), Request{Project: "demo"})
		ae := asError(t, err)
		if ae.Kind != KindRejected || ae.ExitCode != 3 || ae.Code != "identity_missing" {
			t.Fatalf("error = %#v", ae)
		}
	})

	t.Run("rejected without error code uses fallback", func(t *testing.T) {
		fr := &fakeRunner{fn: func(string, []string, string, time.Duration) hostcmd.Result {
			return hostcmd.Result{ExitCode: 0, Stdout: `{"ok":false}` + "\n"}
		}}
		_, err := New(fr, "").Sync(context.Background(), Request{Project: "demo"})
		ae := asError(t, err)
		if ae.Kind != KindRejected || ae.Code != CodeRejected {
			t.Fatalf("error = %#v", ae)
		}
	})
}

func TestSyncFailsClosedOnUnusableOutput(t *testing.T) {
	cases := []struct {
		name       string
		code       int
		stdout     string
		wantResult bool
	}{
		{name: "empty stdout rc0", code: 0, stdout: ""},
		{name: "whitespace stdout rc0", code: 0, stdout: "  \n\t\n"},
		{name: "empty stdout rc3", code: 3, stdout: ""},
		{name: "garbage line", code: 0, stdout: "not-json\n"},
		{name: "array", code: 0, stdout: "[1,2]\n"},
		{name: "string", code: 0, stdout: `"hello"` + "\n"},
		{name: "number", code: 0, stdout: "42\n"},
		{name: "null", code: 0, stdout: "null\n"},
		{name: "two objects on one line", code: 0, stdout: `{"ok":true} {"ok":false}` + "\n"},
		{name: "object without ok", code: 0, stdout: `{}` + "\n", wantResult: true},
		{name: "non-boolean ok", code: 0, stdout: `{"ok":"true"}` + "\n", wantResult: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fr := &fakeRunner{fn: func(string, []string, string, time.Duration) hostcmd.Result {
				return hostcmd.Result{ExitCode: tc.code, Stdout: tc.stdout}
			}}
			res, err := New(fr, "").Sync(context.Background(), Request{Project: "demo"})
			ae := asError(t, err)
			if ae.Kind != KindOutput || ae.Code != CodeSyncFailed || ae.ExitCode != tc.code {
				t.Fatalf("error = %#v", ae)
			}
			if ae.Detail == "" {
				t.Fatalf("detail is empty")
			}
			if tc.wantResult {
				if res == nil {
					t.Fatal("result = nil, want parsed object")
				}
			} else if res != nil {
				t.Fatalf("result = %#v, want nil", res)
			}
		})
	}
}

func TestSyncLaunchTimeoutCanceled(t *testing.T) {
	t.Run("timeout", func(t *testing.T) {
		fr := &fakeRunner{fn: func(string, []string, string, time.Duration) hostcmd.Result {
			return hostcmd.Result{ExitCode: -1, Err: context.DeadlineExceeded}
		}}
		res, err := New(fr, "").Sync(context.Background(), Request{Project: "demo"})
		if res != nil {
			t.Fatalf("result = %#v, want nil", res)
		}
		ae := asError(t, err)
		if ae.Kind != KindTimeout || ae.Code != CodeSyncFailed || ae.ExitCode != -1 {
			t.Fatalf("error = %#v", ae)
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("errors.Is(DeadlineExceeded) = false: %v", err)
		}
		if !strings.Contains(ae.Detail, "timed out") || !strings.Contains(ae.Detail, "90 seconds") {
			t.Fatalf("detail = %q", ae.Detail)
		}
		if fr.calls[0].timeout != 90*time.Second {
			t.Fatalf("timeout passed = %s", fr.calls[0].timeout)
		}
	})

	t.Run("canceled", func(t *testing.T) {
		fr := &fakeRunner{fn: func(string, []string, string, time.Duration) hostcmd.Result {
			return hostcmd.Result{ExitCode: -1, Err: context.Canceled}
		}}
		_, err := New(fr, "").Sync(context.Background(), Request{Project: "demo"})
		ae := asError(t, err)
		if ae.Kind != KindCanceled || ae.Code != CodeSyncFailed {
			t.Fatalf("error = %#v", ae)
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("errors.Is(Canceled) = false: %v", err)
		}
	})

	t.Run("exec launch error", func(t *testing.T) {
		fr := &fakeRunner{fn: func(string, []string, string, time.Duration) hostcmd.Result {
			return hostcmd.Result{ExitCode: -1, Err: &exec.Error{Name: DefaultHelperPath, Err: exec.ErrNotFound}}
		}}
		_, err := New(fr, "").Sync(context.Background(), Request{Project: "demo"})
		ae := asError(t, err)
		if ae.Kind != KindLaunch || ae.Code != CodeSyncFailed || ae.ExitCode != -1 {
			t.Fatalf("error = %#v", ae)
		}
		if !strings.Contains(ae.Detail, "executable file not found") {
			t.Fatalf("detail = %q", ae.Detail)
		}
	})

	t.Run("launch error without runner error falls back to stderr", func(t *testing.T) {
		fr := &fakeRunner{fn: func(string, []string, string, time.Duration) hostcmd.Result {
			return hostcmd.Result{ExitCode: -1, Stderr: "permission denied\n"}
		}}
		_, err := New(fr, "").Sync(context.Background(), Request{Project: "demo"})
		ae := asError(t, err)
		if ae.Kind != KindLaunch || ae.Code != CodeSyncFailed {
			t.Fatalf("error = %#v", ae)
		}
		if !strings.Contains(ae.Detail, "permission denied") {
			t.Fatalf("detail = %q", ae.Detail)
		}
	})

	t.Run("runner error with exit 0 is not success", func(t *testing.T) {
		fr := &fakeRunner{fn: func(string, []string, string, time.Duration) hostcmd.Result {
			return hostcmd.Result{ExitCode: 0, Err: errors.New("broken pipe"), Stdout: `{"ok":true}`}
		}}
		_, err := New(fr, "").Sync(context.Background(), Request{Project: "demo"})
		ae := asError(t, err)
		if ae.Kind != KindLaunch || ae.Code != CodeSyncFailed {
			t.Fatalf("error = %#v", ae)
		}
	})
}

func TestNewDefaults(t *testing.T) {
	h := New(nil, "")
	if h.path != DefaultHelperPath {
		t.Fatalf("default path = %q", h.path)
	}
	if _, ok := h.host.(hostcmd.Exec); !ok {
		t.Fatalf("default host = %T, want hostcmd.Exec", h.host)
	}

	custom := " /opt/cloudif/custom-authz.py "
	fr := &fakeRunner{}
	h = New(fr, custom)
	if h.path != "/opt/cloudif/custom-authz.py" {
		t.Fatalf("custom path = %q", h.path)
	}
	if _, err := h.Sync(context.Background(), Request{Project: "demo"}); err != nil {
		t.Fatalf("Sync error = %v", err)
	}
	if fr.calls[0].name != "/opt/cloudif/custom-authz.py" {
		t.Fatalf("runner name = %q", fr.calls[0].name)
	}
	if fr.calls[0].timeout != 90*time.Second {
		t.Fatalf("runner timeout = %s", fr.calls[0].timeout)
	}
}

func TestErrorString(t *testing.T) {
	err := &Error{Kind: KindExit, Code: CodeHelperFailed, Detail: "boom", ExitCode: 7}
	got := err.Error()
	for _, want := range []string{"exit", CodeHelperFailed, "exit 7", "boom"} {
		if !strings.Contains(got, want) {
			t.Fatalf("Error() = %q, missing %q", got, want)
		}
	}
}
