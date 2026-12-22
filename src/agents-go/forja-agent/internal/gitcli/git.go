// Package gitcli wraps the git binary for the one route that cannot be served
// by the Forgejo Contents API: /project/import-bundle, which verifies and
// pushes a Git bundle.
//
// Two rules come straight from the legacy v119/v122 code and are enforced
// here rather than in the handlers:
//
//   - Credentials never enter the URL, the argument vector or .git/config.
//     Authentication is passed as a process-scoped http.<url>.extraHeader via
//     GIT_CONFIG_* environment variables, with http.followRedirects=false so a
//     redirect cannot forward the credential to another repository.
//   - Output is redacted before it is stored or returned: the configured
//     token, URL userinfo, query/fragment secrets, Authorization headers and
//     SCP-like credential strings are all masked.
//
// The Runner interface keeps tests away from a real git binary.
package gitcli

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"

	"cloudiff.local/agents/forja-agent/internal/domain"
)

// Result is one git invocation.
type Result struct {
	Code   int
	Stdout string
	Stderr string
	Err    error
}

// OK reports a zero exit code.
func (r Result) OK() bool { return r.Err == nil && r.Code == 0 }

// Detail is the redacted shape stored in an error document.
func (r Result) Detail() map[string]any {
	out := map[string]any{"returncode": r.Code, "stdout": r.Stdout, "stderr": r.Stderr}
	if r.Err != nil {
		out["error"] = r.Err.Error()
	}
	return out
}

// Runner executes git. Production uses Exec; tests inject a fake.
type Runner interface {
	Run(ctx context.Context, workdir string, env []string, timeout time.Duration, args ...string) Result
	Available() bool
}

// Exec runs the real binary.
type Exec struct {
	Binary string
}

// binary resolves the executable name.
func (e Exec) binary() string {
	if strings.TrimSpace(e.Binary) != "" {
		return e.Binary
	}
	return "git"
}

// Available reports whether the executable can be found.
func (e Exec) Available() bool {
	_, err := exec.LookPath(e.binary())
	return err == nil
}

// Run implements Runner.
func (e Exec) Run(ctx context.Context, workdir string, env []string, timeout time.Duration, args ...string) Result {
	if timeout <= 0 {
		timeout = 120 * time.Second
	}
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(callCtx, e.binary(), args...)
	if workdir != "" {
		cmd.Dir = workdir
	}
	if len(env) > 0 {
		cmd.Env = append(os.Environ(), env...)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	result := Result{Stdout: stdout.String(), Stderr: stderr.String(), Err: err}
	if err != nil {
		var exitErr *exec.ExitError
		switch {
		case errors.As(err, &exitErr):
			result.Code = exitErr.ExitCode()
		case errors.Is(err, context.DeadlineExceeded):
			result.Code = 999
			result.Err = fmt.Errorf("git: timeout after %s", timeout)
		default:
			result.Code = 999
		}
	}
	return result
}

// Auth is the pair a network git command needs: a credential-free remote URL
// and the process-scoped environment that carries the credential.
type Auth struct {
	URL string
	Env []string
}

// EphemeralAuth reproduces _v119_git_ephemeral_auth. The URL is canonical
// HTTPS without userinfo; the Basic credential lives only in the returned
// environment slice.
func EphemeralAuth(baseURL, owner, repo, serviceUser, token string) (Auth, error) {
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if baseURL == "" {
		return Auth{}, errors.New("git: FORGEJO_URL ausente")
	}
	if strings.TrimSpace(token) == "" {
		return Auth{}, errors.New("git: FORGEJO_TOKEN ausente")
	}
	parsed, err := url.Parse(baseURL)
	if err != nil {
		return Auth{}, fmt.Errorf("git: FORGEJO_URL inválida: %w", err)
	}
	if parsed.Scheme != "https" || parsed.Host == "" {
		return Auth{}, errors.New("git: FORGEJO_URL exige HTTPS canônica sem caminhos ambíguos")
	}
	if parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return Auth{}, errors.New("git: FORGEJO_URL exige HTTPS canônica sem caminhos ambíguos")
	}
	for _, r := range baseURL {
		if r < 0x20 || r == 0x7f {
			return Auth{}, errors.New("git: FORGEJO_URL contém caracteres de controle")
		}
	}
	if strings.Contains(parsed.EscapedPath(), "%") || strings.Contains(parsed.Path, `\`) {
		return Auth{}, errors.New("git: FORGEJO_URL exige HTTPS canônica sem caminhos ambíguos")
	}
	segments := strings.Split(parsed.Path, "/")
	for i, segment := range segments {
		if i == 0 {
			continue
		}
		if segment == "" || segment == "." || segment == ".." {
			return Auth{}, errors.New("git: FORGEJO_URL exige HTTPS canônica sem caminhos ambíguos")
		}
	}
	for _, segment := range []string{owner, repo} {
		if !ValidRepoSegment(segment) {
			return Auth{}, errors.New("git: caminho de repositório Forgejo inválido")
		}
	}
	if strings.TrimSpace(serviceUser) == "" {
		serviceUser = "cloudif-bot"
	}
	clean := (&url.URL{Scheme: parsed.Scheme, Host: parsed.Host, Path: parsed.Path}).String()
	target := clean + "/" + url.PathEscape(owner) + "/" + url.PathEscape(repo) + ".git"
	basic := base64.StdEncoding.EncodeToString([]byte(serviceUser + ":" + token))
	env := []string{
		"GIT_CONFIG_COUNT=2",
		"GIT_CONFIG_KEY_0=http." + target + ".extraHeader",
		"GIT_CONFIG_VALUE_0=Authorization: Basic " + basic,
		"GIT_CONFIG_KEY_1=http.followRedirects",
		"GIT_CONFIG_VALUE_1=false",
		"GIT_TERMINAL_PROMPT=0",
	}
	return Auth{URL: target, Env: env}, nil
}

// ValidRepoSegment accepts the owner/repository character set of the legacy
// helper and rejects dot navigation.
func ValidRepoSegment(value string) bool {
	if value == "" || value == "." || value == ".." {
		return false
	}
	return domain.RepoSegmentRe.MatchString(value)
}

// Redactor masks credentials in git output before it is returned or stored.
type Redactor struct {
	Token       string
	ServiceUser string
}

var (
	userinfoRe      = regexp.MustCompile(`(?i)\b((?:https?|ssh)://)[^\s/?#"']+@`)
	queryRe         = regexp.MustCompile(`(?i)\b((?:https?|ssh)://[^\s"'?#]+)[?#][^\s"']+`)
	authorizationRe = regexp.MustCompile(`(?i)(\bAuthorization\s*:\s*(?:Basic|Bearer)\s+)[^\s"']+`)
	scpLikeRe       = regexp.MustCompile(`(^|[^\w/])([^\s:@/]+:[^\s@/]+@)([\w.-]+:[^\s"']+)`)
)

// Mask applies every rule of _v119_mask.
func (r Redactor) Mask(text string) string {
	out := text
	if r.Token != "" {
		out = strings.ReplaceAll(out, r.Token, "***TOKEN_OCULTO***")
		for _, encoded := range []string{url.QueryEscape(r.Token), url.PathEscape(r.Token)} {
			if encoded != "" && encoded != r.Token {
				out = strings.ReplaceAll(out, encoded, "***")
			}
		}
	}
	if r.ServiceUser != "" {
		out = strings.ReplaceAll(out, r.ServiceUser+":", r.ServiceUser+":***")
	}
	out = userinfoRe.ReplaceAllString(out, "${1}[auth-redacted]@")
	out = queryRe.ReplaceAllString(out, "${1}[query-redacted]")
	out = authorizationRe.ReplaceAllString(out, "${1}[auth-redacted]")
	out = scpLikeRe.ReplaceAllString(out, "${1}[auth-redacted]@${3}")
	return out
}

// Redact applies the redactor to every textual field of a result.
func (r Redactor) Redact(result Result) Result {
	return Result{
		Code:   result.Code,
		Stdout: r.Mask(result.Stdout),
		Stderr: r.Mask(result.Stderr),
		Err:    result.Err,
	}
}
