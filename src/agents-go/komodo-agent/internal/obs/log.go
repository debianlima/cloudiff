// Package obs provides structured logging and a dependency-free Prometheus
// registry for the agent.
package obs

import (
	"context"
	"io"
	"log/slog"
	"os"
	"regexp"
	"strings"
)

var secretPattern = regexp.MustCompile(`(?i)(token|password|secret|authorization|api[_-]?key|api[_-]?secret)\b\s*["']?\s*[:=]\s*["']?\s*(?:(?:bearer|token)\s+)?[^\s,;"'}]+`)

// sensitiveKey reports whether an attribute name itself names a credential, so
// the value must be replaced wholesale instead of regex-scanned.
func sensitiveKey(key string) bool {
	k := strings.ToLower(strings.TrimSpace(key))
	k = strings.ReplaceAll(k, "-", "_")
	return strings.Contains(k, "token") ||
		strings.Contains(k, "password") ||
		strings.Contains(k, "secret") ||
		strings.Contains(k, "authorization") ||
		strings.Contains(k, "api_key")
}

// Redact removes credential-looking values from free text. It is a last line of
// defence: callers must not log request bodies or secret configuration at all.
func Redact(s string) string {
	if s == "" {
		return s
	}
	return secretPattern.ReplaceAllString(s, "$1=<redacted>")
}

type redactingHandler struct {
	inner slog.Handler
}

func (h redactingHandler) Enabled(ctx context.Context, l slog.Level) bool {
	return h.inner.Enabled(ctx, l)
}

func (h redactingHandler) Handle(ctx context.Context, r slog.Record) error {
	clone := slog.NewRecord(r.Time, r.Level, Redact(r.Message), r.PC)
	r.Attrs(func(a slog.Attr) bool {
		clone.AddAttrs(redactAttr(a))
		return true
	})
	return h.inner.Handle(ctx, clone)
}

func (h redactingHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	out := make([]slog.Attr, 0, len(attrs))
	for _, a := range attrs {
		out = append(out, redactAttr(a))
	}
	return redactingHandler{inner: h.inner.WithAttrs(out)}
}

func (h redactingHandler) WithGroup(name string) slog.Handler {
	return redactingHandler{inner: h.inner.WithGroup(name)}
}

func redactAttr(a slog.Attr) slog.Attr {
	if sensitiveKey(a.Key) && a.Value.Kind() != slog.KindGroup {
		return slog.String(a.Key, "<redacted>")
	}
	switch a.Value.Kind() {
	case slog.KindString:
		return slog.String(a.Key, Redact(a.Value.String()))
	case slog.KindGroup:
		group := a.Value.Group()
		out := make([]any, 0, len(group)*2)
		for _, g := range group {
			rg := redactAttr(g)
			out = append(out, rg.Key, rg.Value.Any())
		}
		return slog.Group(a.Key, out...)
	default:
		return a
	}
}

// NewLogger builds a JSON logger. Unknown levels fall back to info.
func NewLogger(level string, w io.Writer) *slog.Logger {
	if w == nil {
		w = os.Stdout
	}
	var lvl slog.Level
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "debug":
		lvl = slog.LevelDebug
	case "warn", "warning":
		lvl = slog.LevelWarn
	case "error":
		lvl = slog.LevelError
	default:
		lvl = slog.LevelInfo
	}
	handler := slog.NewJSONHandler(w, &slog.HandlerOptions{Level: lvl})
	return slog.New(redactingHandler{inner: handler})
}
