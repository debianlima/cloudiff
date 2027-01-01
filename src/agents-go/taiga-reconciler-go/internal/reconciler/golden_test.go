package reconciler

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"strconv"
	"testing"
	"time"

	"cloudiff.local/agents/taiga-reconciler/internal/django"
	"cloudiff.local/agents/taiga-reconciler/internal/py"
)

type fakeCall struct {
	op      django.Operation
	stdin   string
	timeout time.Duration
}

type fakeRunner struct {
	calls []fakeCall
	fn    func(op django.Operation, stdin []byte, timeout time.Duration) (django.Result, error)
}

func (f *fakeRunner) Run(ctx context.Context, op django.Operation, stdin []byte, timeout time.Duration) (django.Result, error) {
	f.calls = append(f.calls, fakeCall{op: op, stdin: string(stdin), timeout: timeout})
	return f.fn(op, stdin, timeout)
}

func normalize(t *testing.T, v any) any {
	t.Helper()
	b, err := py.MarshalCompactNoEscape(v)
	if err != nil {
		t.Fatalf("normalize marshal: %v", err)
	}
	out, err := py.DecodeJSON(b)
	if err != nil {
		t.Fatalf("normalize decode: %v", err)
	}
	return out
}

// TestPythonGolden replays every vector recorded from taiga-reconciler.py
// (scripts/generate_python_golden.py) against the Go service: exact stdin
// JSON, argv/script, timeout, subprocess result parsing and final JSON body.
func TestPythonGolden(t *testing.T) {
	raw, err := os.ReadFile("testdata/python-golden.json")
	if err != nil {
		t.Fatalf("read golden: %v", err)
	}
	decoded, err := py.DecodeJSON(raw)
	if err != nil {
		t.Fatalf("decode golden: %v", err)
	}
	doc := decoded.(map[string]any)
	if doc["source_lines"].(json.Number) != "329" {
		t.Fatalf("golden was not generated from the 329-line Python source: %v", doc["source_lines"])
	}
	cases := doc["cases"].([]any)
	if len(cases) != 51 {
		t.Fatalf("golden has %d cases, want 51", len(cases))
	}

	for _, rawCase := range cases {
		c := rawCase.(map[string]any)
		name := c["name"].(string)
		kind := c["kind"].(string)
		slug := c["slug"].(string)

		rcNum := c["fake_rc"].(json.Number)
		rc, err := strconv.Atoi(string(rcNum))
		if err != nil {
			t.Fatalf("%s: fake_rc: %v", name, err)
		}
		fakeStdout, hasStdout := c["fake_stdout"].(string)

		runner := &fakeRunner{}
		runner.fn = func(op django.Operation, stdin []byte, timeout time.Duration) (django.Result, error) {
			if hasStdout {
				return django.Result{Stdout: []byte(fakeStdout), ExitCode: rc}, nil
			}
			payload, err := py.DecodeJSON(stdin)
			if err != nil {
				return django.Result{Stdout: []byte(`{"ok":false,"error":"stub_invalid_stdin"}`)}, nil
			}
			b, err := py.MarshalCompactNoEscape(map[string]any{"ok": true, "op": string(op), "echo": payload})
			if err != nil {
				t.Fatalf("%s: echo marshal: %v", name, err)
			}
			return django.Result{Stdout: append(b, '\n'), ExitCode: rc}, nil
		}

		svc := New(runner, DefaultTimeouts())
		var got map[string]any
		switch kind {
		case "reconcile":
			got = svc.Reconcile(context.Background(), slug, c["payload"])
		case "grant":
			got = svc.GrantAccess(context.Background(), slug, c["payload"])
		case "delete":
			got = svc.DeleteProject(context.Background(), slug)
		case "summary":
			subject, _ := c["subject"].(string)
			include, _ := c["include_members"].(bool)
			got = svc.ProjectSummary(context.Background(), slug, subject, include)
		default:
			t.Fatalf("%s: unknown kind %q", name, kind)
		}

		if !reflect.DeepEqual(normalize(t, got), normalize(t, c["result"])) {
			t.Errorf("%s: result mismatch\n got: %v\nwant: %v", name, normalize(t, got), normalize(t, c["result"]))
		}

		wantStdin, hasStdin := c["want_stdin"].(string)
		if !hasStdin {
			if len(runner.calls) != 0 {
				t.Errorf("%s: subprocess called %d times, want 0", name, len(runner.calls))
			}
			continue
		}
		if len(runner.calls) != 1 {
			t.Errorf("%s: subprocess called %d times, want 1", name, len(runner.calls))
			continue
		}
		call := runner.calls[0]

		wantOp := map[string]django.Operation{
			"reconcile": django.OpReconcile,
			"grant":     django.OpGrant,
			"delete":    django.OpDelete,
			"summary":   django.OpSummary,
		}[kind]
		if call.op != wantOp {
			t.Errorf("%s: op = %s, want %s", name, call.op, wantOp)
		}
		if call.stdin != wantStdin {
			t.Errorf("%s: stdin mismatch\n got: %s\nwant: %s", name, call.stdin, wantStdin)
		}
		if wt, ok := c["want_timeout"].(json.Number); ok {
			secs, err := strconv.ParseFloat(string(wt), 64)
			if err != nil {
				t.Fatalf("%s: want_timeout: %v", name, err)
			}
			wantTimeout := time.Duration(secs * float64(time.Second))
			if call.timeout != wantTimeout {
				t.Errorf("%s: timeout = %s, want %s", name, call.timeout, wantTimeout)
			}
		}
		if rawArgv, ok := c["want_argv"].([]any); ok {
			argv := make([]string, len(rawArgv))
			for i, v := range rawArgv {
				argv[i] = v.(string)
			}
			if len(argv) != 9 {
				t.Errorf("%s: python argv len = %d, want 9", name, len(argv))
				continue
			}
			script, _ := django.Script(call.op)
			wantArgv := []string{
				"docker", "exec", "-i", argv[3],
				django.ContainerPython, django.ContainerScript, "shell", "-c", script,
			}
			if !reflect.DeepEqual(argv, wantArgv) {
				t.Errorf("%s: argv mismatch (script/args)\n got: %#v\nwant: %#v", name, argv, wantArgv)
			}
		}
	}
}

func TestTimeoutAndStartErrorMapping(t *testing.T) {
	t.Run("timeout", func(t *testing.T) {
		runner := &fakeRunner{fn: func(django.Operation, []byte, time.Duration) (django.Result, error) {
			return django.Result{ExitCode: -1, TimedOut: true}, context.DeadlineExceeded
		}}
		svc := New(runner, DefaultTimeouts())
		got := svc.DeleteProject(context.Background(), "demo")
		want := map[string]any{"ok": false, "error": "django_delete_failed", "error_type": "timeout"}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("got %#v want %#v", got, want)
		}
	})

	t.Run("spawn error", func(t *testing.T) {
		runner := &fakeRunner{fn: func(django.Operation, []byte, time.Duration) (django.Result, error) {
			return django.Result{ExitCode: -1}, errors.New("exec: docker: not found")
		}}
		svc := New(runner, DefaultTimeouts())
		got := svc.GrantAccess(context.Background(), "demo", map[string]any{"username": "alice"})
		want := map[string]any{
			"ok": false, "error": "django_grant_failed",
			"error_type": "subprocess", "returncode": -1,
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("got %#v want %#v", got, want)
		}
	})

	t.Run("zero timeouts fall back to python defaults", func(t *testing.T) {
		svc := New(&fakeRunner{}, Timeouts{})
		if svc.timeouts != DefaultTimeouts() {
			t.Fatalf("timeouts = %+v", svc.timeouts)
		}
	})
}
