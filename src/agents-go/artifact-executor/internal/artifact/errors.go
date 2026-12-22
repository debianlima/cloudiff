// Package artifact implements the CloudIFF artifact executor: it receives
// build requests, validates them against the frozen contract and publishes
// static artifacts (image + SBOM + vulnerability scan) without exposing
// secrets, without SQLite state and without network access during builds.
package artifact

import "fmt"

// Error is the contract error type. It mirrors the Python ArtifactError:
// the HTTP layer renders {"ok":false,"error":<Dict>,"secrets_exposed":false}
// with the status carried here.
type Error struct {
	Status  int
	Code    string
	Message string
	Field   string
	Detail  any
}

func (e *Error) Error() string { return e.Code }

// Dict renders the error exactly like ArtifactError.as_dict().
func (e *Error) Dict() map[string]any {
	out := map[string]any{
		"code":          e.Code,
		"message":       e.Message,
		"field":         e.Field,
		"documentation": "multiservice-build-v1",
	}
	if e.Detail != nil {
		out["detail"] = e.Detail
	}
	return out
}

func artifactError(code, message, field string, status int, detail any) *Error {
	return &Error{Status: status, Code: code, Message: message, Field: field, Detail: detail}
}

// ValueError mirrors the Python ValueError surfaced as HTTP 400 with a plain
// string error body (legacy static build validation).
type ValueError struct{ Message string }

func (e *ValueError) Error() string { return e.Message }

func valueError(format string, args ...any) *ValueError {
	return &ValueError{Message: fmt.Sprintf(format, args...)}
}

// errTooLarge signals a request body above the configured limit.
type errTooLarge struct{}

func (errTooLarge) Error() string { return "body_too_large" }

// commandFailure mirrors the Python RuntimeError raised by the classic runner.
type commandFailure struct{ cause error }

func (e *commandFailure) Error() string {
	if e.cause != nil {
		return "command_failed: " + e.cause.Error()
	}
	return "command_failed"
}

func (e *commandFailure) Unwrap() error { return e.cause }

// proofFailure mirrors the Python AssertionError raised when the runtime proof
// container is not running.
type proofFailure struct{}

func (proofFailure) Error() string { return "runtime_proof_failed" }

// errorName reproduces the class name Python appends to the sanitized log.
func errorName(err error) string {
	switch err.(type) {
	case *commandFailure:
		return "RuntimeError"
	case proofFailure, *proofFailure:
		return "AssertionError"
	case *Error:
		return "ArtifactError"
	default:
		return "Error"
	}
}
