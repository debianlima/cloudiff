package dockerops

import (
	"errors"
	"strconv"
)

// Sentinel errors. Callers classify failures with errors.Is.
var (
	// ErrInvalid reports malformed input (syntax, bounds, path traversal).
	ErrInvalid = errors.New("dockerops: invalid input")
	// ErrNotAllowed reports input that is well formed but outside the
	// compiled Policy allowlist.
	ErrNotAllowed = errors.New("dockerops: not allowlisted")
	// ErrNotFound reports a missing container, image or network attachment.
	ErrNotFound = errors.New("dockerops: not found")
	// ErrConflict reports a state conflict (name already in use, container
	// running, already connected to the network).
	ErrConflict = errors.New("dockerops: conflict")
	// ErrUnavailable reports a missing dependency (no hostcmd runner).
	ErrUnavailable = errors.New("dockerops: unavailable")
	// ErrUnexpected reports docker output that did not match the expected
	// shape.
	ErrUnexpected = errors.New("dockerops: unexpected output")
)

// InputError reports a rejected field. It never carries the rejected value, so
// a secret accidentally passed as a name cannot leak into an error string or
// log line.
type InputError struct {
	Field  string
	Reason string
	Err    error // ErrInvalid or ErrNotAllowed
}

// Error implements error.
func (e *InputError) Error() string {
	if e.Field == "" {
		return "dockerops: " + e.Reason
	}
	return "dockerops: " + e.Field + ": " + e.Reason
}

// Unwrap exposes ErrInvalid or ErrNotAllowed.
func (e *InputError) Unwrap() error { return e.Err }

// CommandError reports a docker process that failed to start, timed out or
// exited non-zero. Detail is a bounded, whitespace-collapsed excerpt of the
// process output; it never contains argv or stdin.
type CommandError struct {
	Op       string
	ExitCode int
	Detail   string
	Err      error
}

// Error implements error.
func (e *CommandError) Error() string {
	msg := "dockerops: " + e.Op + ": docker exit " + strconv.Itoa(e.ExitCode)
	if e.Detail != "" {
		msg += ": " + e.Detail
	} else if e.Err != nil {
		msg += ": " + e.Err.Error()
	}
	return msg
}

// Unwrap exposes the launch error (for example context.DeadlineExceeded).
func (e *CommandError) Unwrap() error { return e.Err }

// ResponseError reports docker output that did not match the expected shape.
// It never echoes the payload: `docker inspect` output contains container
// environment values, which may include secrets.
type ResponseError struct {
	Op     string
	Reason string
}

// Error implements error.
func (e *ResponseError) Error() string { return "dockerops: " + e.Op + ": " + e.Reason }

// Unwrap exposes ErrUnexpected.
func (e *ResponseError) Unwrap() error { return ErrUnexpected }

// NotFoundError reports that the addressed object does not exist. Kind is
// "container", "image" or "network attachment".
type NotFoundError struct {
	Kind string
}

// Error implements error.
func (e *NotFoundError) Error() string { return "dockerops: " + e.Kind + " not found" }

// Unwrap exposes ErrNotFound.
func (e *NotFoundError) Unwrap() error { return ErrNotFound }
