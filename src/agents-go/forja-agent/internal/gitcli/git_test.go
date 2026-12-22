package gitcli

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestEphemeralAuthKeepsCredentialsOutOfTheURL(t *testing.T) {
	auth, err := EphemeralAuth("https://cloudiff.duckdns.org/git", "cloudif", "cloudif-projeto-a", "cloudif-bot", "s3cr3t")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(auth.URL, "s3cr3t") || strings.Contains(auth.URL, "@") {
		t.Fatalf("remote URL leaks credentials: %s", auth.URL)
	}
	if auth.URL != "https://cloudiff.duckdns.org/git/cloudif/cloudif-projeto-a.git" {
		t.Fatalf("url = %s", auth.URL)
	}
	env := strings.Join(auth.Env, "\n")
	if !strings.Contains(env, "GIT_CONFIG_COUNT=2") {
		t.Fatalf("missing GIT_CONFIG_COUNT: %v", auth.Env)
	}
	if !strings.Contains(env, "http."+auth.URL+".extraHeader") {
		t.Fatalf("extraHeader is not scoped to the repository URL: %v", auth.Env)
	}
	if !strings.Contains(env, "Authorization: Basic ") {
		t.Fatalf("missing basic authorization: %v", auth.Env)
	}
	if !strings.Contains(env, "http.followRedirects") || !strings.Contains(env, "GIT_CONFIG_VALUE_1=false") {
		t.Fatalf("redirects must be disabled: %v", auth.Env)
	}
	if !strings.Contains(env, "GIT_TERMINAL_PROMPT=0") {
		t.Fatalf("terminal prompt must be disabled: %v", auth.Env)
	}
	// base64("cloudif-bot:s3cr3t")
	if !strings.Contains(env, "Y2xvdWRpZi1ib3Q6czNjcjN0") {
		t.Fatalf("credential encoding changed: %v", auth.Env)
	}
}

func TestEphemeralAuthRejectsUnsafeInputs(t *testing.T) {
	cases := []struct {
		name string
		base string
		own  string
		repo string
		user string
		tok  string
	}{
		{"plain http", "http://git.local", "cloudif", "repo", "bot", "t"},
		{"userinfo", "https://user:" + "pass@git.local/git", "cloudif", "repo", "bot", "t"},
		{"query", "https://git.local/git?x=1", "cloudif", "repo", "bot", "t"},
		{"fragment", "https://git.local/git#x", "cloudif", "repo", "bot", "t"},
		{"empty segment", "https://git.local//git", "cloudif", "repo", "bot", "t"},
		{"dot segment", "https://git.local/git/../x", "cloudif", "repo", "bot", "t"},
		{"percent", "https://git.local/g%69t", "cloudif", "repo", "bot", "t"},
		{"backslash", `https://git.local/git`, `cloudif\`, "repo", "bot", "t"},
		{"dotdot repo", "https://git.local/git", "cloudif", "..", "bot", "t"},
		{"empty token", "https://git.local/git", "cloudif", "repo", "bot", ""},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			if _, err := EphemeralAuth(test.base, test.own, test.repo, test.user, test.tok); err == nil {
				t.Fatal("expected rejection")
			}
		})
	}
	if _, err := EphemeralAuth("", "cloudif", "repo", "bot", "t"); err == nil {
		t.Fatal("empty base must be rejected")
	}
}

func TestRedactorMasksEveryCredentialShape(t *testing.T) {
	redactor := Redactor{Token: "s3cr3t", ServiceUser: "cloudif-bot"}
	input := strings.Join([]string{
		"fatal: could not read from https://cloudif-bot:" + "s3cr3t@git.local/git/o/r.git",
		"URL with query https://git.local/git/o/r.git?token=s3cr3t#frag",
		"header Authorization: Bearer abcdef",
		"raw s3cr3t and encoded s3cr3t",
		"scp git@git.local:cloudif-bot:s3cr3t@git.local/git/o/r.git",
	}, "\n")
	out := redactor.Mask(input)
	for _, secret := range []string{"s3cr3t", "abcdef"} {
		if strings.Contains(out, secret) {
			t.Fatalf("secret %q survived redaction:\n%s", secret, out)
		}
	}
	if !strings.Contains(out, "[auth-redacted]@git.local") {
		t.Fatalf("userinfo not masked:\n%s", out)
	}
	if !strings.Contains(out, "[query-redacted]") {
		t.Fatalf("query not masked:\n%s", out)
	}
	if !strings.Contains(out, "Authorization: Bearer [auth-redacted]") {
		t.Fatalf("authorization header not masked:\n%s", out)
	}
	if !strings.Contains(out, "cloudif-bot:***") {
		t.Fatalf("service user password not masked:\n%s", out)
	}
}

func TestExecAvailableMatchesLookPath(t *testing.T) {
	exec := Exec{Binary: "git"}
	_ = exec.Available() // must not panic and must not require git
	if (Exec{Binary: "definitely-not-a-git-binary"}).Available() {
		t.Fatal("missing binary reported as available")
	}
}

func TestExecRunReportsExitCode(t *testing.T) {
	// `git --version` is the one invocation every installation supports. Skip
	// when git is not installed instead of failing the suite.
	exec := Exec{}
	if !exec.Available() {
		t.Skip("git not installed")
	}
	result := exec.Run(context.Background(), "", nil, 10*time.Second, "--version")
	if !result.OK() || !strings.Contains(result.Stdout, "git version") {
		t.Fatalf("git --version = %+v", result)
	}
}
