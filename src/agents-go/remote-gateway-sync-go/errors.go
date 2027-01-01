package main

import (
	"context"
	"errors"
	"io/fs"
	"net"
	"net/url"
)

// FeedError carries a Python-compatible exception class name so journal lines
// keep the same `remote_gateway_sync_failed=<Class>` shape as the Python
// daemon.
type FeedError struct {
	Class  string
	Detail string
}

func (e *FeedError) Error() string {
	if e.Detail == "" {
		return e.Class
	}
	return e.Class + ": " + e.Detail
}

func classOf(err error) string {
	if err == nil {
		return ""
	}
	var fe *FeedError
	if errors.As(err, &fe) {
		return fe.Class
	}
	return "Exception"
}

func fileErrorClass(err error) string {
	if errors.Is(err, fs.ErrNotExist) {
		return "FileNotFoundError"
	}
	if errors.Is(err, fs.ErrPermission) {
		return "PermissionError"
	}
	return "OSError"
}

// transportClass maps a Go HTTP client error to the exception class Python's
// urllib would surface: TimeoutError for deadlines, URLError for everything
// else on the wire.
func transportClass(err error) string {
	if err == nil {
		return "URLError"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "TimeoutError"
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return "TimeoutError"
	}
	var ue *url.Error
	if errors.As(err, &ue) && ue.Timeout() {
		return "TimeoutError"
	}
	return "URLError"
}
