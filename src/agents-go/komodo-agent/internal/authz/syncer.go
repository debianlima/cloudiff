// Package authz invokes the external Authentik/Komodo ACL helper
// (/usr/local/sbin/cloudif-komodo-project-authz.py) through a typed,
// fail-closed port.
//
// The helper runs directly through hostcmd with an explicit argv (no shell),
// receives the project payload as JSON on stdin and must print a JSON object
// on the last stdout line. Exit codes 0 and 3 are accepted; only an explicit
// boolean {"ok": true} is success. Every other outcome (launch error, timeout,
// unexpected exit, invalid or absent output, {"ok": false}) returns a *Error.
package authz

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"time"

	"cloudiff.local/agents/komodo-agent/internal/hostcmd"
	"cloudiff.local/agents/komodo-agent/internal/state"
)

const (
	// DefaultHelperPath is the fixed host helper invoked for ACL sync.
	DefaultHelperPath = "/usr/local/sbin/cloudif-komodo-project-authz.py"
	// Timeout bounds one helper invocation (legacy subprocess timeout=90).
	Timeout = 90 * time.Second
	// maxDetail caps synthesized diagnostic text (legacy [:500] / [-500:]).
	maxDetail = 500
)

// Error codes preserved from the legacy _cloudif_sync_project_authz response.
const (
	// CodeHelperFailed is used when the helper exits outside 0/3 without a
	// parsed {"ok": false} object.
	CodeHelperFailed = "authz_helper_failed"
	// CodeSyncFailed is used when the helper could not be launched, timed out,
	// or produced no usable JSON object.
	CodeSyncFailed = "komodo_authz_sync_failed"
	// CodeRejected is the fallback when the helper reports {"ok": false}
	// without an "error" field.
	CodeRejected = "authz_sync_failed"
)

// ErrorKind classifies a Sync failure without parsing message strings.
type ErrorKind string

const (
	// KindLaunch means the helper process could not be started.
	KindLaunch ErrorKind = "launch"
	// KindTimeout means the helper exceeded Timeout.
	KindTimeout ErrorKind = "timeout"
	// KindCanceled means the caller context was canceled.
	KindCanceled ErrorKind = "canceled"
	// KindExit means the helper exited outside 0/3 without a parsed
	// {"ok": false} object.
	KindExit ErrorKind = "exit"
	// KindOutput means stdout had no JSON object on its last non-empty line,
	// or the object had no boolean "ok" field.
	KindOutput ErrorKind = "output"
	// KindRejected means the helper answered a JSON object with "ok": false.
	KindRejected ErrorKind = "rejected"
	// KindInput means the request could not be encoded as JSON.
	KindInput ErrorKind = "input"
)

// ACLEntry is one membership grant in the helper payload.
type ACLEntry struct {
	Type    string `json:"type"`
	Subject string `json:"subject"`
}

// Request is the helper payload mapped from the legacy
// _cloudif_sync_project_authz arguments. Project and Owner are normalized by
// the Helper before encoding (legacy safe_slug and strip().lower()).
type Request struct {
	Project  string
	Owner    string
	ACL      []ACLEntry
	StackID  string
	StackIDs []string
	RepoID   string
	ServerID string
}

type wirePayload struct {
	Project  string     `json:"project"`
	Owner    string     `json:"owner"`
	ACL      []ACLEntry `json:"acl"`
	StackID  string     `json:"stack_id"`
	StackIDs []string   `json:"stack_ids"`
	RepoID   string     `json:"repo_id"`
	ServerID string     `json:"server_id"`
}

// payload maps Request to the legacy helper JSON shape. A nil StackIDs list
// falls back to [StackID] when StackID is set, matching the legacy
// expression; an explicitly empty list stays empty.
func (r Request) payload() wirePayload {
	p := wirePayload{
		Project:  state.NormalizeProject(r.Project),
		Owner:    strings.ToLower(strings.TrimSpace(r.Owner)),
		ACL:      []ACLEntry{},
		StackID:  r.StackID,
		RepoID:   r.RepoID,
		ServerID: r.ServerID,
	}
	if r.ACL != nil {
		p.ACL = append([]ACLEntry{}, r.ACL...)
	}
	switch {
	case r.StackIDs != nil:
		p.StackIDs = append([]string{}, r.StackIDs...)
	case r.StackID != "":
		p.StackIDs = []string{r.StackID}
	default:
		p.StackIDs = []string{}
	}
	return p
}

func (r Request) encodePayload() (string, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(r.payload()); err != nil {
		return "", err
	}
	return strings.TrimRight(buf.String(), "\n"), nil
}

// Result is the JSON object printed on the helper's last stdout line. It is
// kept as a map so handler responses preserve helper-specific fields.
type Result map[string]any

// OK reports whether the helper returned an explicit boolean "ok": true.
func (r Result) OK() bool {
	v, ok := r["ok"].(bool)
	return ok && v
}

// Pending reports the helper's "pending" flag, if present.
func (r Result) Pending() bool {
	v, _ := r["pending"].(bool)
	return v
}

// ErrorCode returns the helper's string "error" field, if any.
func (r Result) ErrorCode() string {
	if s, ok := r["error"].(string); ok {
		return strings.TrimSpace(s)
	}
	return ""
}

// DetailText returns the helper's string "detail" field, if any.
func (r Result) DetailText() string {
	if s, ok := r["detail"].(string); ok {
		return s
	}
	return ""
}

// Error is the typed fail-closed failure returned by Sync. Code carries the
// legacy wire error string; Kind classifies the failure for Go callers.
type Error struct {
	Kind     ErrorKind
	Code     string
	Detail   string
	ExitCode int
	// Result is the parsed helper object when one was available (for example
	// a {"ok": false, "pending": true} answer).
	Result Result
	// Err is the underlying launch/timeout/cancel error, if any.
	Err error
}

func (e *Error) Error() string {
	msg := "authz: " + string(e.Kind)
	if e.Code != "" {
		msg += ": " + e.Code
	}
	if e.ExitCode >= 0 && e.Kind != KindRejected && e.Kind != KindOutput {
		msg += fmt.Sprintf(" (exit %d)", e.ExitCode)
	}
	if e.Detail != "" {
		msg += ": " + e.Detail
	}
	return msg
}

// Unwrap exposes launch/timeout/cancel errors to errors.Is/errors.As.
func (e *Error) Unwrap() error { return e.Err }

// Response returns the object the legacy helper path returned on failure. When
// the helper supplied its own {"ok": false} object, that object is preserved;
// otherwise the legacy synthesized envelope
// {"ok": false, "error": code, "detail": detail} is returned.
func (e *Error) Response() Result {
	if e.Result != nil {
		return cloneResult(e.Result)
	}
	return Result{"ok": false, "error": e.Code, "detail": e.Detail}
}

// AuthzSyncer is the port handlers use to synchronize a project's
// Authentik/Komodo ACLs. Sync is fail-closed: only an explicit {"ok": true}
// helper result returns a nil error.
type AuthzSyncer interface {
	Sync(ctx context.Context, req Request) (Result, error)
}

// Syncer is a short alias for AuthzSyncer.
type Syncer = AuthzSyncer

// Helper is the production AuthzSyncer. It executes the host helper via
// hostcmd.Runner with an empty argv (no shell), JSON on stdin and a 90s
// timeout.
type Helper struct {
	host hostcmd.Runner
	path string
}

var _ AuthzSyncer = (*Helper)(nil)

// New builds a Helper. A nil host selects hostcmd.Exec{}; an empty helperPath
// selects DefaultHelperPath.
func New(host hostcmd.Runner, helperPath string) *Helper {
	if host == nil {
		host = hostcmd.Exec{}
	}
	helperPath = strings.TrimSpace(helperPath)
	if helperPath == "" {
		helperPath = DefaultHelperPath
	}
	return &Helper{host: host, path: helperPath}
}

// Sync runs the helper once and classifies the outcome. It never treats an
// unexpected exit, missing output or {"ok": false} answer as success.
func (h *Helper) Sync(ctx context.Context, req Request) (Result, error) {
	host := h.host
	if host == nil {
		host = hostcmd.Exec{}
	}
	path := h.path
	if path == "" {
		path = DefaultHelperPath
	}
	stdin, err := req.encodePayload()
	if err != nil {
		return nil, &Error{Kind: KindInput, Code: CodeSyncFailed, Detail: hostcmd.ClipHead(err.Error(), maxDetail), ExitCode: -1}
	}
	res := host.Run(ctx, path, nil, stdin, Timeout)
	return classify(res)
}

func classify(res hostcmd.Result) (Result, error) {
	switch {
	case errors.Is(res.Err, context.DeadlineExceeded):
		return nil, &Error{
			Kind:     KindTimeout,
			Code:     CodeSyncFailed,
			Detail:   fmt.Sprintf("helper timed out after %d seconds", int(Timeout/time.Second)),
			ExitCode: res.ExitCode,
			Err:      res.Err,
		}
	case errors.Is(res.Err, context.Canceled):
		return nil, &Error{
			Kind:     KindCanceled,
			Code:     CodeSyncFailed,
			Detail:   "helper canceled: " + context.Canceled.Error(),
			ExitCode: res.ExitCode,
			Err:      res.Err,
		}
	}
	var exitErr *exec.ExitError
	if res.ExitCode < 0 || (res.Err != nil && !errors.As(res.Err, &exitErr)) {
		return nil, launchError(res)
	}

	accepted := res.ExitCode == 0 || res.ExitCode == 3
	parsed, parseErr := parseLastJSONLine(res.Stdout)
	if parseErr != nil {
		// Legacy coerces empty stdout to "{}" before checking the exit code,
		// so a non-accepted exit with empty stdout becomes authz_helper_failed.
		if !accepted && res.Stdout == "" {
			return nil, exitFailure(res)
		}
		return nil, &Error{
			Kind:     KindOutput,
			Code:     CodeSyncFailed,
			Detail:   outputDetail(parseErr, res),
			ExitCode: res.ExitCode,
		}
	}
	if !accepted {
		// Legacy keeps a parsed {"ok": false} object as-is; any other answer
		// is replaced by authz_helper_failed.
		if ok, isBool := parsed["ok"].(bool); isBool && !ok {
			return parsed, rejectedError(parsed, res.ExitCode)
		}
		return nil, exitFailure(res)
	}
	if ok, isBool := parsed["ok"].(bool); isBool {
		if ok {
			return parsed, nil
		}
		return parsed, rejectedError(parsed, res.ExitCode)
	}
	return parsed, &Error{
		Kind:     KindOutput,
		Code:     CodeSyncFailed,
		Detail:   `helper output has no boolean "ok" field`,
		ExitCode: res.ExitCode,
		Result:   parsed,
	}
}

func launchError(res hostcmd.Result) *Error {
	detail := ""
	if res.Err != nil {
		detail = strings.TrimSpace(res.Err.Error())
	}
	if detail == "" {
		detail = strings.TrimSpace(res.Stderr)
	}
	if detail == "" {
		detail = fmt.Sprintf("helper failed to start (exit %d)", res.ExitCode)
	}
	return &Error{
		Kind:     KindLaunch,
		Code:     CodeSyncFailed,
		Detail:   hostcmd.ClipHead(detail, maxDetail),
		ExitCode: res.ExitCode,
		Err:      res.Err,
	}
}

func exitFailure(res hostcmd.Result) *Error {
	text := res.Stderr
	if text == "" {
		text = res.Stdout
	}
	detail := hostcmd.ClipTail(text, maxDetail)
	if strings.TrimSpace(detail) == "" {
		detail = fmt.Sprintf("helper exited with code %d", res.ExitCode)
	}
	return &Error{
		Kind:     KindExit,
		Code:     CodeHelperFailed,
		Detail:   detail,
		ExitCode: res.ExitCode,
		Err:      res.Err,
	}
}

func rejectedError(r Result, exitCode int) *Error {
	code := r.ErrorCode()
	if code == "" {
		code = CodeRejected
	}
	return &Error{
		Kind:     KindRejected,
		Code:     hostcmd.ClipHead(code, 120),
		Detail:   r.DetailText(),
		ExitCode: exitCode,
		Result:   r,
	}
}

func outputDetail(parseErr error, res hostcmd.Result) string {
	detail := "invalid helper output: " + parseErr.Error()
	if stderr := strings.TrimSpace(res.Stderr); stderr != "" {
		detail += "; stderr: " + hostcmd.ClipTail(stderr, 200)
	}
	return hostcmd.ClipHead(detail, maxDetail)
}

// parseLastJSONLine decodes the last non-empty stdout line as a JSON object,
// using json.Number so helper integers survive a round trip.
func parseLastJSONLine(stdout string) (Result, error) {
	lines := strings.Split(stdout, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(strings.TrimSuffix(lines[i], "\r"))
		if line == "" {
			continue
		}
		return decodeResultObject(line)
	}
	return nil, errors.New("stdout is empty")
}

func decodeResultObject(line string) (Result, error) {
	dec := json.NewDecoder(strings.NewReader(line))
	dec.UseNumber()
	var raw any
	if err := dec.Decode(&raw); err != nil {
		return nil, err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, errors.New("unexpected data after the JSON object")
	}
	obj, ok := raw.(map[string]any)
	if !ok || obj == nil {
		return nil, fmt.Errorf("last stdout line is %s, want a JSON object", jsonKind(raw))
	}
	return Result(obj), nil
}

func jsonKind(v any) string {
	switch v.(type) {
	case nil:
		return "null"
	case []any:
		return "an array"
	case string:
		return "a string"
	case json.Number, float64:
		return "a number"
	case bool:
		return "a boolean"
	default:
		return fmt.Sprintf("%T", v)
	}
}

func cloneResult(r Result) Result {
	if r == nil {
		return nil
	}
	out := make(Result, len(r))
	for k, v := range r {
		out[k] = v
	}
	return out
}

func cloneRequest(r Request) Request {
	if r.ACL != nil {
		r.ACL = append([]ACLEntry{}, r.ACL...)
	}
	if r.StackIDs != nil {
		r.StackIDs = append([]string{}, r.StackIDs...)
	}
	return r
}
