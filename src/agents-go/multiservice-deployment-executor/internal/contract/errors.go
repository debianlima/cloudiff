package contract

import (
	"encoding/json"
	"net/http"
)

// Documentation is stamped on every typed error body, exactly like the Python
// DeploymentError.as_dict().
const Documentation = "multiservice-deployment-v1"

// Error mirrors DeploymentError: a stable code, a human message, an HTTP status
// and an optional structured detail. The default status in the reference
// implementation is 422, so constructors that do not pass one must keep 422.
type Error struct {
	Code    string
	Message string
	Status  int
	Detail  any
}

func (e *Error) Error() string { return e.Code }

// Payload renders the exact envelope consumed by the brokers:
//
//	{"ok":false,"error":{"code":...,"message":...,"documentation":...,"detail":...}}
func (e *Error) Payload() any {
	body := struct {
		OK    bool        `json:"ok"`
		Error errorObject `json:"error"`
	}{
		OK: false,
		Error: errorObject{
			Code:          e.Code,
			Message:       e.Message,
			Documentation: Documentation,
			Detail:        e.Detail,
		},
	}
	return body
}

type errorObject struct {
	Code          string `json:"code"`
	Message       string `json:"message"`
	Documentation string `json:"documentation"`
	Detail        any    `json:"detail,omitempty"`
}

// NewError builds a typed contract error.
func NewError(status int, code, message string, detail any) *Error {
	return &Error{Code: code, Message: message, Status: status, Detail: detail}
}

// Unprocessable is the reference default (status 422).
func Unprocessable(code, message string, detail any) *Error {
	return NewError(http.StatusUnprocessableEntity, code, message, detail)
}

// BadRequest is status 400.
func BadRequest(code, message string, detail any) *Error {
	return NewError(http.StatusBadRequest, code, message, detail)
}

// Conflict is status 409.
func Conflict(code, message string, detail any) *Error {
	return NewError(http.StatusConflict, code, message, detail)
}

// NotFound is status 404.
func NotFound(code, message string, detail any) *Error {
	return NewError(http.StatusNotFound, code, message, detail)
}

// Unauthorized is the single 401 shape used by every protected route.
func Unauthorized() *Error {
	return NewError(http.StatusUnauthorized, "unauthorized", "Credencial interna inválida.", nil)
}

// BadGateway is status 502.
func BadGateway(code, message string, detail any) *Error {
	return NewError(http.StatusBadGateway, code, message, detail)
}

// TooManyRequests is used when a concurrency guard rejects a deploy.
func TooManyRequests(code, message string, detail any) *Error {
	return NewError(http.StatusTooManyRequests, code, message, detail)
}

// GatewayTimeout is status 504.
func GatewayTimeout(code, message string, detail any) *Error {
	return NewError(http.StatusGatewayTimeout, code, message, detail)
}

// InternalFailure is the generic 500 body. The Python handler answers
// `deployment_executor_failed` for every non-DeploymentError, including JSON
// decoding failures; keeping that shape avoids a silent contract change.
func InternalFailure() *Error {
	return NewError(http.StatusInternalServerError, "deployment_executor_failed", "O executor falhou.", nil)
}

// AsError extracts a *contract.Error from an error chain.
func AsError(err error) (*Error, bool) {
	if err == nil {
		return nil, false
	}
	if typed, ok := err.(*Error); ok {
		return typed, true
	}
	return nil, false
}

// MarshalDetail encodes a detail value with the same no-HTML-escaping rule used
// by the wire encoder. It is a helper for callers that need a stable snapshot.
func MarshalDetail(detail any) json.RawMessage {
	if detail == nil {
		return nil
	}
	raw, err := json.Marshal(detail)
	if err != nil {
		return nil
	}
	return raw
}
