// Package logging provides JSON logs, trace propagation and redaction.
//
// Rules (forja-code.md §10.3 rule 8): structured JSON, trace_id propagated from
// the caller, secrets redacted with the same regex as the Python sanitize(),
// never log request bodies or environment values.
package logging

import (
	"context"
	"io"
	"log/slog"
	"regexp"
	"strings"
)

// Header names accepted as a trace identifier. Brokers differ; the first
// non-empty one wins.
var traceHeaders = []string{"X-Cloudiff-Trace-Id", "X-Trace-Id", "X-Request-Id"}

const (
	maxRedactInput = 2048
	maxErrorOutput = 512
)

var (
	// Authorization needs its own rule: the value is "Bearer <token>" and a
	// plain \S+ would stop at the scheme and leave the token in the log.
	authRe   = regexp.MustCompile(`(?i)(authorization\s*[:=]\s*)(?:bearer\s+)?\S+`)
	secretRe = regexp.MustCompile(`(?i)(token|password|secret|api_key)(\s*[:=]\s*)\S+`)
)

// New builds a JSON logger writing to w (os.Stderr in production).
func New(level slog.Level, w io.Writer) *slog.Logger {
	handler := slog.NewJSONHandler(w, &slog.HandlerOptions{Level: level})
	return slog.New(handler)
}

// Discard is a silent logger for tests.
func Discard() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError + 1}))
}

type traceKey struct{}

// WithTraceID stores the trace identifier in the context.
func WithTraceID(ctx context.Context, id string) context.Context {
	if id == "" {
		return ctx
	}
	return context.WithValue(ctx, traceKey{}, id)
}

// TraceID reads the trace identifier from the context.
func TraceID(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	id, _ := ctx.Value(traceKey{}).(string)
	return id
}

// TraceFromHeaders picks a trace identifier from an incoming request.
func TraceFromHeaders(get func(string) string) string {
	if get == nil {
		return ""
	}
	for _, h := range traceHeaders {
		if v := strings.TrimSpace(get(h)); v != "" {
			if len(v) > 128 {
				v = v[:128]
			}
			return v
		}
	}
	return ""
}

// Redact removes secret-looking values and caps the length so an error string
// can be logged without leaking or flooding.
func Redact(s string) string {
	if len(s) > maxRedactInput {
		s = s[:maxRedactInput]
	}
	s = authRe.ReplaceAllString(s, "$1[redacted]")
	s = secretRe.ReplaceAllString(s, "$1$2[redacted]")
	if len(s) > maxErrorOutput {
		s = s[:maxErrorOutput]
	}
	return s
}
