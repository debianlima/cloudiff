// Package domain holds the frozen contract vocabulary of the
// production-homologation executor: error codes, release records, and the
// JSON envelopes documented in CONTRACT.md.
package domain

import (
	"errors"
	"fmt"
)

// Code is the stable machine-readable identifier returned in the "error"
// field of the v1 JSON envelope. Values are frozen by CONTRACT.md; changing
// one is a contract break.
type Code string

const (
	CodeInvalidRequest              Code = "invalid_request"
	CodeProjectNotAllowed           Code = "project_not_allowed"
	CodeInvalidExecutionID          Code = "invalid_execution_id"
	CodeInvalidImageID              Code = "invalid_image_id"
	CodeImageNotFound               Code = "image_not_found"
	CodeImageNotRootless            Code = "image_not_rootless"
	CodeCurrentReleaseMissing       Code = "current_release_missing"
	CodePreviousReleaseMissing      Code = "previous_release_missing"
	CodeCandidateNotRunning         Code = "candidate_not_running"
	CodeCandidateIPMissing          Code = "candidate_ip_missing"
	CodeCandidateSmokeFailed        Code = "candidate_smoke_failed"
	CodePreviousContainerNotRunning Code = "previous_container_not_running"
	CodeOperationFailed             Code = "operation_failed"
	CodeUnauthorized                Code = "unauthorized"
	CodeInvalidJSON                 Code = "invalid_json"
	CodeNotFound                    Code = "not_found"
	CodePayloadTooLarge             Code = "payload_too_large"
	CodeMethodNotAllowed            Code = "method_not_allowed"
)

// ValidationError maps to HTTP 400 in the v1 contract, mirroring the Python
// executor's ValueError handling. The code is returned verbatim to clients.
type ValidationError struct {
	Code Code
}

func (e *ValidationError) Error() string { return string(e.Code) }

// Invalid builds a validation error (HTTP 400).
func Invalid(c Code) error { return &ValidationError{Code: c} }

// AsValidation reports whether err is (or wraps) a validation error.
func AsValidation(err error) (*ValidationError, bool) {
	var v *ValidationError
	if errors.As(err, &v) {
		return v, true
	}
	return nil, false
}

// OperationalError maps to HTTP 502 operation_failed. Code and Op are for
// logs and metrics only; the HTTP body never carries them, so internal
// details (paths, image ids, stderr) do not leak to clients.
type OperationalError struct {
	Code Code
	Op   string
	Err  error
}

func (e *OperationalError) Error() string {
	if e.Op == "" {
		return fmt.Sprintf("%s: %v", e.Code, e.Err)
	}
	return fmt.Sprintf("%s (%s): %v", e.Code, e.Op, e.Err)
}

func (e *OperationalError) Unwrap() error { return e.Err }

// Operational builds an operational error (HTTP 502).
func Operational(code Code, op string, err error) error {
	return &OperationalError{Code: code, Op: op, Err: err}
}

// AsOperational reports whether err is (or wraps) an operational error.
func AsOperational(err error) (*OperationalError, bool) {
	var o *OperationalError
	if errors.As(err, &o) {
		return o, true
	}
	return nil, false
}

// CodeOf returns the contract code for err. Unknown errors are treated as
// operation_failed, matching the Python executor's catch-all branch.
func CodeOf(err error) Code {
	if v, ok := AsValidation(err); ok {
		return v.Code
	}
	if o, ok := AsOperational(err); ok {
		return o.Code
	}
	return CodeOperationFailed
}
