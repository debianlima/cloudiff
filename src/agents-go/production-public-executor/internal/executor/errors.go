// Package executor implements the production-public blue-green contract:
// request validation, image proof, hardened container creation, internal and
// external smoke, alias switch, rollback and status.
package executor

import (
	"errors"
)

// ValidationError maps to HTTP 400 and returns its Code verbatim in the
// `error` field, exactly like the Python ValueError path.
type ValidationError struct {
	Code string
}

func (e *ValidationError) Error() string { return e.Code }

// ExecutionError maps to HTTP 502 and exposes only a Python-compatible class
// name. Detail stays in structured logs.
type ExecutionError struct {
	Class  string
	Detail string
	Err    error
}

func (e *ExecutionError) Error() string {
	if e.Detail != "" {
		return e.Class + ": " + e.Detail
	}
	return e.Class
}

func (e *ExecutionError) Unwrap() error { return e.Err }

func invalid(code string) error { return &ValidationError{Code: code} }

func executionError(class, detail string, err error) error {
	return &ExecutionError{Class: class, Detail: detail, Err: err}
}

// ClassOf returns the public error class for an error. It is used by the HTTP
// layer and by tests.
func ClassOf(err error) (class string, detail string, ok bool) {
	var ee *ExecutionError
	if errors.As(err, &ee) {
		return ee.Class, ee.Detail, true
	}
	return "", "", false
}

// CodeOf returns the public validation code for an error.
func CodeOf(err error) (code string, ok bool) {
	var ve *ValidationError
	if errors.As(err, &ve) {
		return ve.Code, true
	}
	return "", false
}
