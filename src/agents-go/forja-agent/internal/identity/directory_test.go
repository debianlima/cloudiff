package identity

import (
	"context"
	"errors"
	"strings"
	"testing"
)

type stubRunner struct {
	stdout string
	stderr string
	err    error
	args   []string
	name   string
}

func (s *stubRunner) Run(ctx context.Context, name string, args ...string) (string, string, error) {
	s.name = name
	s.args = args
	return s.stdout, s.stderr, s.err
}

func TestDockerExecLookupParsesJSONLine(t *testing.T) {
	runner := &stubRunner{stdout: "INFO something\n" + `{"ok":true,"query":"ana","type":"user","items":[{"type":"user","principal":"ana","username":"ana","label":"ana","full_name":"Ana","mail":"ana@example.test","email":"ana@example.test","groups":["dev"],"source":"authentik"}]}` + "\n"}
	dir := DockerExec{Container: "authentik-server-1", Runner: runner}
	result, err := dir.Lookup(context.Background(), "ana", "user")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !result.OK || len(result.Items) != 1 || result.Items[0].Principal != "ana" {
		t.Fatalf("result = %+v", result)
	}
	if result.SecretsExposed == nil || *result.SecretsExposed {
		t.Fatal("secrets_exposed must be false")
	}
	if runner.name != "docker" {
		t.Fatalf("runner name = %q", runner.name)
	}
	want := []string{"exec", "authentik-server-1", "ak", "shell", "-c"}
	for index, value := range want {
		if runner.args[index] != value {
			t.Fatalf("args[%d] = %q, want %q", index, runner.args[index], value)
		}
	}
	script := runner.args[len(runner.args)-1]
	if !strings.Contains(script, `q = "ana"`) || !strings.Contains(script, `stype = "user"`) {
		t.Fatalf("script did not embed the query: %s", script)
	}
}

func TestDockerExecLookupFailures(t *testing.T) {
	t.Run("runner error", func(t *testing.T) {
		dir := DockerExec{Runner: &stubRunner{err: errors.New("boom")}}
		result, err := dir.Lookup(context.Background(), "ana", "all")
		if err == nil {
			t.Fatal("expected error")
		}
		if result.OK || result.Error != "authentik_lookup_failed" || result.ErrorType != "subprocess" {
			t.Fatalf("result = %+v", result)
		}
	})
	t.Run("no json", func(t *testing.T) {
		dir := DockerExec{Runner: &stubRunner{stdout: "Traceback"}}
		result, err := dir.Lookup(context.Background(), "ana", "all")
		if err == nil || result.Error != "authentik_lookup_invalid_response" {
			t.Fatalf("result = %+v err=%v", result, err)
		}
	})
}

func TestScriptEscapesQuery(t *testing.T) {
	script := Script("a\"b\\c\nd", "group")
	if !strings.Contains(script, `q = "a\"b\\c\nd"`) {
		t.Fatalf("script = %s", script)
	}
	if !strings.Contains(script, `stype = "group"`) {
		t.Fatalf("script = %s", script)
	}
}

func TestDisabledFailsClosed(t *testing.T) {
	result, err := Disabled{}.Lookup(context.Background(), "ana", "all")
	if err == nil {
		t.Fatal("expected error")
	}
	if result.OK || result.Error != "identity_lookup_disabled" {
		t.Fatalf("result = %+v", result)
	}
}

func TestNormalizeKindAndValidQuery(t *testing.T) {
	if NormalizeKind(" USER ") != "user" {
		t.Fatal("kind normalization failed")
	}
	if NormalizeKind("admin") != "all" {
		t.Fatal("unknown kinds must become all")
	}
	if ValidQuery("a") || ValidQuery(strings.Repeat("a", 121)) {
		t.Fatal("length window must be enforced")
	}
	if !ValidQuery("ab") {
		t.Fatal("two characters must be accepted")
	}
}

func TestDockerProvisionerCommand(t *testing.T) {
	runner := &stubRunner{}
	prov := DockerProvisioner{Container: "cloudif-forgejo", Runner: runner}
	if err := prov.CreateUser(context.Background(), "ana", "ana@example.test", "Ana"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	joined := strings.Join(runner.args, " ")
	want := "exec cloudif-forgejo forgejo admin user create --username ana --email ana@example.test --fullname Ana --random-password --must-change-password=false"
	if joined != want {
		t.Fatalf("command = %q\nwant %q", joined, want)
	}
}
