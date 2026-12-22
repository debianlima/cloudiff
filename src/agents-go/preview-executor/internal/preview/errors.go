package preview

import (
	"errors"
	"net/http"
)

// APIError is a wire-level error: Status is the HTTP status code and Code is
// the literal string the legacy executor put in the "error" field. The legacy
// service used ValueError messages as the error vocabulary, so the codes here
// are stable identifiers, not human sentences.
type APIError struct {
	Status int
	Code   string
	// RetryAfterSeconds, when positive, is emitted as Retry-After.
	RetryAfterSeconds int
}

func (e *APIError) Error() string { return e.Code }

func apiError(status int, code string) *APIError {
	return &APIError{Status: status, Code: code}
}

// errInternal is the conservative mapping for unexpected storage failures.
// Python let those escape and closed the connection; returning a JSON 500 is
// an intentional, documented difference (CONTRACT.md, DR-7).
var errInternal = &APIError{Status: http.StatusInternalServerError, Code: "internal_error"}

func asAPIError(err error) *APIError {
	var ae *APIError
	if errors.As(err, &ae) {
		return ae
	}
	return errInternal
}
