// Package identity looks users up in the Authentik directory.
//
// The legacy agent shells into the Authentik container:
//
//	docker exec authentik-server-1 ak shell -c "<script>"
//
// That mechanism is preserved behind the Directory interface and a Runner
// interface, so tests never execute docker and a future adapter can call the
// Authentik REST API without changing the HTTP contract. The exact REST
// surface and service credential are not documented in the source material;
// see STATUS.md.
package identity

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
)

// Item is one directory hit, with every field the legacy script emits.
type Item struct {
	Type      string   `json:"type"`
	Principal string   `json:"principal"`
	Username  string   `json:"username,omitempty"`
	Label     string   `json:"label"`
	FullName  string   `json:"full_name"`
	Mail      string   `json:"mail"`
	Email     string   `json:"email"`
	Groups    []string `json:"groups"`
	Source    string   `json:"source"`
}

// Result is the lookup response. Query and Type are always present; Items is
// an empty array (never null) so the JSON matches the Python output.
type Result struct {
	OK             bool   `json:"ok"`
	Query          string `json:"query"`
	Type           string `json:"type"`
	Items          []Item `json:"items"`
	Error          string `json:"error,omitempty"`
	ErrorType      string `json:"error_type,omitempty"`
	SecretsExposed *bool  `json:"secrets_exposed,omitempty"`
}

// Directory resolves directory queries.
type Directory interface {
	Lookup(ctx context.Context, query, kind string) (Result, error)
}

// Runner executes one command. os/exec is the production implementation; tests
// inject a stub.
type Runner interface {
	Run(ctx context.Context, name string, args ...string) (stdout, stderr string, err error)
}

// ExecRunner runs commands on the host.
type ExecRunner struct{}

// Run implements Runner.
func (ExecRunner) Run(ctx context.Context, name string, args ...string) (string, string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	var out, errBuf strings.Builder
	cmd.Stdout = &out
	cmd.Stderr = &errBuf
	err := cmd.Run()
	return out.String(), errBuf.String(), err
}

// DockerExec queries Authentik through `docker exec <container> ak shell -c`.
type DockerExec struct {
	Container string
	Runner    Runner
	Docker    string
}

// Lookup implements Directory.
func (d DockerExec) Lookup(ctx context.Context, query, kind string) (Result, error) {
	container := d.Container
	if container == "" {
		container = "authentik-server-1"
	}
	docker := d.Docker
	if docker == "" {
		docker = "docker"
	}
	runner := d.Runner
	if runner == nil {
		runner = ExecRunner{}
	}
	stdout, stderr, err := runner.Run(ctx, docker, "exec", container, "ak", "shell", "-c", Script(query, kind))
	if err != nil {
		return Result{OK: false, Error: "authentik_lookup_failed", ErrorType: "subprocess"}, fmt.Errorf("identity: docker exec %s: %w (%s)", container, err, strings.TrimSpace(stderr))
	}
	payload := lastJSONLine(stdout)
	if payload == "" {
		return Result{OK: false, Error: "authentik_lookup_invalid_response"}, fmt.Errorf("identity: no JSON line in ak shell output")
	}
	var result Result
	if err := json.Unmarshal([]byte(payload), &result); err != nil {
		return Result{OK: false, Error: "authentik_lookup_invalid_response"}, fmt.Errorf("identity: decode ak shell output: %w", err)
	}
	if result.Items == nil {
		result.Items = []Item{}
	}
	exposed := false
	result.SecretsExposed = &exposed
	return result, nil
}

// Disabled is the fail-closed directory used when FORJA_IDENTITY_MODE=disabled.
type Disabled struct{}

// Lookup implements Directory.
func (Disabled) Lookup(ctx context.Context, query, kind string) (Result, error) {
	return Result{OK: false, Error: "identity_lookup_disabled"}, fmt.Errorf("identity: lookup disabled by configuration")
}

// Script builds the ak shell script. Query and kind are embedded as Python
// string literals; everything else is constant.
func Script(query, kind string) string {
	return fmt.Sprintf(`
import json
from django.db.models import Q
from authentik.core.models import User, Group
q = %s
stype = %s
out = []
if stype in ('all','user'):
    qs = User.objects.filter(is_active=True).filter(Q(username__icontains=q)|Q(name__icontains=q)|Q(email__icontains=q)).order_by('username')[:50]
    for u in qs:
        out.append({'type':'user','principal':u.username,'username':u.username,'label':u.username,'full_name':u.name or u.username,'mail':u.email or '','email':u.email or '','groups':sorted(g.name for g in u.ak_groups.all()),'source':'authentik'})
if stype in ('all','group'):
    qs = Group.objects.filter(name__icontains=q).order_by('name')[:50]
    for g in qs:
        out.append({'type':'group','principal':g.name,'label':g.name,'full_name':g.name,'mail':'','email':'','groups':[],'source':'authentik'})
print(json.dumps({'ok':True,'query':q,'type':stype,'items':out},ensure_ascii=False,separators=(',',':')))
`, pythonString(query), pythonString(kind))
}

// NormalizeKind mirrors the agent: anything outside all|user|group becomes
// "all".
func NormalizeKind(kind string) string {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "user":
		return "user"
	case "group":
		return "group"
	default:
		return "all"
	}
}

// ValidQuery reports whether the query length is inside the legacy 2..120
// window. Short queries return an empty result, not an error.
func ValidQuery(query string) bool {
	n := len([]rune(query))
	return n >= 2 && n <= 120
}

func lastJSONLine(out string) string {
	var found string
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "{") {
			found = strings.TrimSpace(line)
		}
	}
	return found
}

// pythonString renders a Python string literal: double quotes, escaped
// backslash/quote/control characters, UTF-8 kept as-is.
func pythonString(value string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range value {
		switch r {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if r < 0x20 {
				fmt.Fprintf(&b, `\x%02x`, r)
				continue
			}
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}
