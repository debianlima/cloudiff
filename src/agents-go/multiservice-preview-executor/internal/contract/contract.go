// Package contract holds the frozen wire contract of the multiservice
// preview executor: identifier grammars, payload limits and the JSON error
// envelope. Values mirror the legacy Python executor
// (cloudif-multiservice-preview-executor.py) literally.
package contract

import "regexp"

const (
	// MaxBody is the maximum request body and upstream response body accepted
	// by the executor (2 MiB, same as MAX_BODY in the reference).
	MaxBody = 2 * 1024 * 1024
	// MaxServices is the upper bound of applications in a single preview.
	MaxServices = 16
	// MinTTLSeconds and MaxTTLSeconds bound the preview lifetime.
	MinTTLSeconds = 300
	MaxTTLSeconds = 7200
	// Documentation is echoed in every structured error object.
	Documentation = "multiservice-preview-v1"
)

var (
	// PreviewID matches pv_<24 lowercase hex>.
	PreviewID = regexp.MustCompile(`^pv_[a-f0-9]{24}$`)
	// ProjectSlug matches the platform slug grammar.
	ProjectSlug = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
	// ServiceName matches a compose-friendly service name.
	ServiceName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)
	// ImageID matches an immutable image reference.
	ImageID = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
	// SHA256 matches a bare lowercase hex digest.
	SHA256 = regexp.MustCompile(`^[a-f0-9]{64}$`)
	// BuildJobID matches build_<24 lowercase hex>.
	BuildJobID = regexp.MustCompile(`^build_[a-f0-9]{24}$`)
)

// Error is a structured contract error. It serializes to the legacy envelope:
//
//	{"ok":false,"error":{"code":...,"message":...,"documentation":"multiservice-preview-v1","detail":...}}
type Error struct {
	Code    string
	Message string
	Status  int
	Detail  any
}

// Error implements the error interface.
func (e *Error) Error() string { return e.Code }

// Dict renders the error object exactly as the reference executor does.
func (e *Error) Dict() map[string]any {
	out := map[string]any{
		"code":          e.Code,
		"message":       e.Message,
		"documentation": Documentation,
	}
	if e.Detail != nil {
		out["detail"] = e.Detail
	}
	return out
}

// NewError builds a structured error.
func NewError(code, message string, status int, detail any) *Error {
	return &Error{Code: code, Message: message, Status: status, Detail: detail}
}

// BadRequest builds a 400 error.
func BadRequest(code, message string) *Error { return NewError(code, message, 400, nil) }

// Unprocessable builds the default 422 error used by payload validation.
func Unprocessable(code, message string) *Error { return NewError(code, message, 422, nil) }

// Conflict builds a 409 error.
func Conflict(code, message string, detail any) *Error {
	return NewError(code, message, 409, detail)
}

// NotFound builds a 404 error.
func NotFound(code, message string) *Error { return NewError(code, message, 404, nil) }
