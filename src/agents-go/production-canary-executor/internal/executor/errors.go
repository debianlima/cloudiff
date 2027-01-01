// Package executor implements the canary release state machine.
//
// It is a direct translation of cloudif-production-canary-executor.py
// (deploy, rollback, status). The wire contract is documented in CONTRACT.md;
// deliberate differences are listed in MIGRATION.md.
package executor

import (
	"context"
	"errors"
	"fmt"
	"net"
)

// Kind classifies an executor error for the HTTP layer.
type Kind int

const (
	// KindValidation is a client error: HTTP 400 with a stable code string.
	KindValidation Kind = iota
	// KindRuntime is a dependency or state failure: HTTP 502 with the Python
	// exception class name the original would have emitted.
	KindRuntime
	// KindBusy means the single mutation slot was not free in time: HTTP 503.
	KindBusy
)

// Wire names reproduced from the Python exception classes. A broker that logs
// error strings keeps seeing the same values.
const (
	WireCalledProcessError = "CalledProcessError"
	WireTimeoutExpired     = "TimeoutExpired"
	WireRuntimeError       = "RuntimeError"
	WireURLError           = "URLError"
	WireHTTPError          = "HTTPError"
	WireTypeError          = "TypeError"
	WireKeyError           = "KeyError"
	WireOperationalError   = "OperationalError"
)

// Validation codes, copied verbatim from the Python ValueErrors.
const (
	CodeInvalidRequest   = "invalid_request"
	CodeInvalidExecution = "invalid_execution_id"
	CodeInvalidImageID   = "invalid_image_id"
	CodeImageNotRootless = "image_not_rootless"
	CodeCurrentMissing   = "current_missing"
	CodePreviousMissing  = "previous_missing"
	CodeBusy             = "busy"
)

// Error carries the wire mapping of a failure.
type Error struct {
	Kind Kind
	Code string // set for KindValidation / KindBusy
	Wire string // set for KindRuntime
	Err  error
}

func (e *Error) Error() string {
	switch {
	case e.Code != "" && e.Err != nil:
		return fmt.Sprintf("%s: %v", e.Code, e.Err)
	case e.Code != "":
		return e.Code
	case e.Err != nil:
		return fmt.Sprintf("%s: %v", e.Wire, e.Err)
	default:
		return e.Wire
	}
}

// Unwrap exposes the cause for errors.Is/As and for logs.
func (e *Error) Unwrap() error { return e.Err }

func invalid(code string) *Error {
	return &Error{Kind: KindValidation, Code: code}
}

func invalidf(code string, err error) *Error {
	return &Error{Kind: KindValidation, Code: code, Err: err}
}

func runtimeErr(wire string, err error) *Error {
	return &Error{Kind: KindRuntime, Wire: wire, Err: err}
}

func busy() *Error {
	return &Error{Kind: KindBusy, Code: CodeBusy}
}

// IsValidation reports whether err is a client error.
func IsValidation(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.Kind == KindValidation
}

// Small wrappers keep call sites readable while preserving errors.Is/As
// semantics (no error string matching anywhere).
func isErr(err, target error) bool { return errors.Is(err, target) }

func errAs(err error, target any) bool { return errors.As(err, target) }

func isTimeout(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}
