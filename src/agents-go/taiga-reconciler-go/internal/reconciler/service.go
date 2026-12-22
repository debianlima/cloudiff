// Package reconciler implements the business rules of the Python service
// cloudif-taiga-reconciler v0.4.1: input validation/normalisation, the
// canonical JSON sent to Django, and the mapping of subprocess outcomes.
package reconciler

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"time"

	"cloudiff.local/agents/taiga-reconciler/internal/django"
	"cloudiff.local/agents/taiga-reconciler/internal/py"
)

// Identity constants of the legacy service (health body and Server header).
const (
	ServiceName = "cloudif-taiga-reconciler"
	Version     = "0.4.1"
)

// SLUG (line 9) and the username/subject pattern (lines 112, 169, 269).
var (
	slugRe     = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
	usernameRe = regexp.MustCompile(`^[A-Za-z0-9_.@-]{1,150}$`)
)

// Timeouts are the subprocess deadlines from the Python source.
type Timeouts struct {
	Reconcile time.Duration
	Grant     time.Duration
	Delete    time.Duration
	Summary   time.Duration
}

// DefaultTimeouts matches subprocess.run(timeout=...): reconcile 120s,
// grant_access 60s, delete_project 120s, project_summary 120s.
func DefaultTimeouts() Timeouts {
	return Timeouts{
		Reconcile: 120 * time.Second,
		Grant:     60 * time.Second,
		Delete:    120 * time.Second,
		Summary:   120 * time.Second,
	}
}

func (t Timeouts) withDefaults() Timeouts {
	d := DefaultTimeouts()
	if t.Reconcile <= 0 {
		t.Reconcile = d.Reconcile
	}
	if t.Grant <= 0 {
		t.Grant = d.Grant
	}
	if t.Delete <= 0 {
		t.Delete = d.Delete
	}
	if t.Summary <= 0 {
		t.Summary = d.Summary
	}
	return t
}

// Service is the protocol layer between HTTP and the Django subprocess.
type Service struct {
	runner   django.Runner
	timeouts Timeouts
}

// New builds a Service. Zero timeout fields fall back to the Python defaults.
func New(runner django.Runner, timeouts Timeouts) *Service {
	return &Service{runner: runner, timeouts: timeouts.withDefaults()}
}

func errorMap(code string) map[string]any {
	return map[string]any{"ok": false, "error": code}
}

func (s *Service) run(ctx context.Context, op django.Operation, stdin []byte, timeout time.Duration, failureCode string) map[string]any {
	res, err := s.runner.Run(ctx, op, stdin, timeout)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || res.TimedOut {
			// Python raises subprocess.TimeoutExpired out of the handler and
			// drops the connection without a response. Go answers with a
			// declared divergence instead (see README, lacunas de paridade).
			return map[string]any{"ok": false, "error": failureCode, "error_type": "timeout"}
		}
		return map[string]any{"ok": false, "error": failureCode, "error_type": "subprocess", "returncode": -1}
	}
	if res.ExitCode != 0 {
		return map[string]any{"ok": false, "error": failureCode, "error_type": "subprocess", "returncode": res.ExitCode}
	}
	obj, code := django.ParseResponse(res.Stdout)
	if code != "" {
		return errorMap(code)
	}
	return obj
}

// Reconcile ports reconcile(payload) (lines 102-119). The path slug overrides
// payload["slug"] exactly like line 325 of the handler.
func (s *Service) Reconcile(ctx context.Context, slug string, payload any) map[string]any {
	obj, ok := payload.(map[string]any)
	if !ok {
		return errorMap("invalid_payload")
	}
	// Work on a shallow copy so callers keep their original map; the handler
	// in Python mutates payload['slug'] = <path slug>.
	input := make(map[string]any, len(obj)+1)
	for k, v := range obj {
		input[k] = v
	}
	input["slug"] = slug

	slugVal := py.Str(py.Or(input["slug"], ""))
	if !slugRe.MatchString(slugVal) {
		return errorMap("invalid_slug")
	}

	rawMembers := py.Or(input["desired_members"], []any{})
	members, ok := rawMembers.([]any)
	if !ok || len(members) > 500 {
		return errorMap("invalid_members")
	}

	name := py.Runes(py.Str(py.Or(input["name"], slugVal)), 200)
	description := py.Runes(py.Str(py.Or(input["description"], "")), 2000)
	owner := py.Runes(py.Str(py.Or(input["owner"], "")), 150)

	desired := make([]any, 0, len(members))
	for _, item := range members {
		x, ok := item.(map[string]any)
		if !ok {
			continue
		}
		username := py.Lower(py.Strip(py.Str(py.Or(x["username"], ""))))
		if !usernameRe.MatchString(username) {
			continue
		}
		// Python slices before lowercasing: str(email)[:320].lower()
		email := py.Lower(py.Runes(py.Str(py.Or(x["email"], "")), 320))
		fullName := py.Runes(py.Str(py.Or(x["full_name"], username)), 200)
		desired = append(desired, py.Object{
			{Key: "username", Value: username},
			{Key: "email", Value: email},
			{Key: "full_name", Value: fullName},
			{Key: "is_owner", Value: py.Truthy(x["is_owner"])},
		})
	}

	stdin, err := py.Dump(py.Object{
		{Key: "slug", Value: slugVal},
		{Key: "name", Value: name},
		{Key: "description", Value: description},
		{Key: "owner", Value: owner},
		{Key: "desired_members", Value: desired},
	})
	if err != nil {
		return errorMap("invalid_payload")
	}
	return s.run(ctx, django.OpReconcile, stdin, s.timeouts.Reconcile, "django_reconcile_failed")
}

// GrantAccess ports grant_access(slug, payload) (lines 163-177).
func (s *Service) GrantAccess(ctx context.Context, slug string, payload any) map[string]any {
	if !slugRe.MatchString(slug) {
		return errorMap("invalid_slug")
	}
	obj, ok := payload.(map[string]any)
	if !ok {
		return errorMap("invalid_payload")
	}
	username := py.Lower(py.Strip(py.Str(py.Or(obj["username"], ""))))
	email := py.Lower(py.Strip(py.Str(py.Or(obj["email"], ""))))
	fullName := py.Strip(py.Str(py.Or(obj["full_name"], username)))
	if !usernameRe.MatchString(username) {
		return errorMap("invalid_username")
	}
	if email != "" && (py.RuneLen(email) > 320 || !strings.Contains(email, "@")) {
		return errorMap("invalid_email")
	}
	stdin, err := py.Dump(py.Object{
		{Key: "slug", Value: slug},
		{Key: "username", Value: username},
		{Key: "email", Value: py.Runes(email, 320)},
		{Key: "full_name", Value: py.Runes(fullName, 200)},
	})
	if err != nil {
		return errorMap("invalid_payload")
	}
	return s.run(ctx, django.OpGrant, stdin, s.timeouts.Grant, "django_grant_failed")
}

// DeleteProject ports delete_project(slug) (lines 196-208).
func (s *Service) DeleteProject(ctx context.Context, slug string) map[string]any {
	if !slugRe.MatchString(slug) {
		return errorMap("invalid_slug")
	}
	stdin, err := py.Dump(py.Object{{Key: "slug", Value: slug}})
	if err != nil {
		return errorMap("invalid_slug")
	}
	return s.run(ctx, django.OpDelete, stdin, s.timeouts.Delete, "django_delete_failed")
}

// ProjectSummary ports project_summary(slug, subject, include_members)
// (lines 266-276).
func (s *Service) ProjectSummary(ctx context.Context, slug, subject string, includeMembers bool) map[string]any {
	if !slugRe.MatchString(slug) {
		return errorMap("invalid_slug")
	}
	subject = py.Lower(py.Strip(py.Str(py.Or(subject, ""))))
	if subject != "" && !usernameRe.MatchString(subject) {
		return errorMap("invalid_subject")
	}
	stdin, err := py.Dump(py.Object{
		{Key: "slug", Value: slug},
		{Key: "subject", Value: subject},
		{Key: "include_members", Value: includeMembers},
	})
	if err != nil {
		return errorMap("invalid_payload")
	}
	return s.run(ctx, django.OpSummary, stdin, s.timeouts.Summary, "django_summary_failed")
}
