// Package logging writes the JSON-lines events emitted by the Python service:
// server events go to stderr with a trailing ts field; oauth events go to
// stdout with event and ts first.
package logging

import (
	"bytes"
	"encoding/json"
	"io"
	"sync"
	"time"
)

// Logger serialises JSON-line events to the server and oauth streams.
type Logger struct {
	mu     sync.Mutex
	server io.Writer
	oauth  io.Writer
	now    func() time.Time
}

// New creates a Logger. serverOut and oauthOut may be nil to discard events.
func New(serverOut, oauthOut io.Writer) *Logger {
	return &Logger{server: serverOut, oauth: oauthOut, now: time.Now}
}

// SetNow overrides the clock (tests).
func (l *Logger) SetNow(fn func() time.Time) {
	if l == nil {
		return
	}
	l.mu.Lock()
	l.now = fn
	l.mu.Unlock()
}

func pyTimestamp(t time.Time) string {
	// Python time.strftime("%Y-%m-%dT%H:%M:%S%z") -> 2026-12-20T10:00:00-0300
	return t.Format("2006-01-02T15:04:05-0700")
}

func marshalLine(v any) []byte {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return []byte("{}\n")
	}
	return buf.Bytes()
}

// Server writes fields plus ts to the server stream (Python log_event).
func (l *Logger) Server(fields map[string]any) {
	if l == nil || l.server == nil {
		return
	}
	cp := make(map[string]any, len(fields)+1)
	for k, v := range fields {
		cp[k] = v
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	cp["ts"] = pyTimestamp(l.now())
	line := marshalLine(cp)
	_, _ = l.server.Write(line)
}

// OAuth writes event, ts and fields to the oauth stream (Python _log).
func (l *Logger) OAuth(event string, fields map[string]any) {
	if l == nil || l.oauth == nil {
		return
	}
	rec := make(map[string]any, len(fields)+2)
	rec["event"] = event
	l.mu.Lock()
	rec["ts"] = pyTimestamp(l.now())
	for k, v := range fields {
		rec[k] = v
	}
	line := marshalLine(rec)
	_, _ = l.oauth.Write(line)
	l.mu.Unlock()
}
