// Package httpx centralises JSON/SSE responses and body reading so the MCP
// server and the embedded OAuth provider share one wire format.
package httpx

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
)

// Marshal encodes v as compact JSON without HTML escaping (ensure_ascii=False
// equivalent: non-ASCII stays raw UTF-8).
func Marshal(v any) []byte {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return []byte("null")
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
}

// WriteJSON writes a JSON response with Content-Type and Content-Length,
// matching BaseHTTPRequestHandler._json.
func WriteJSON(w http.ResponseWriter, status int, payload any, extra map[string]string) {
	body := Marshal(payload)
	h := w.Header()
	h.Set("Content-Type", "application/json; charset=utf-8")
	h.Set("Content-Length", strconv.Itoa(len(body)))
	for k, v := range extra {
		h.Set(k, v)
	}
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

// WriteSSE writes a single streamable-HTTP SSE event, matching _rpc's
// text/event-stream branch.
func WriteSSE(w http.ResponseWriter, status int, payload any, extra map[string]string) {
	body := "event: message\ndata: " + string(Marshal(payload)) + "\n\n"
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	for k, v := range extra {
		h.Set(k, v)
	}
	h.Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(status)
	_, _ = w.Write([]byte(body))
}

// WriteEmpty writes a bodyless response (e.g. 202 for notifications).
func WriteEmpty(w http.ResponseWriter, status int) {
	w.Header().Set("Content-Length", "0")
	w.WriteHeader(status)
}

// ReadBody reads the whole request body; net/http already de-chunks chunked
// transfer encoding and honours Content-Length.
func ReadBody(r *http.Request) []byte {
	if r == nil || r.Body == nil {
		return nil
	}
	b, err := io.ReadAll(r.Body)
	if err != nil {
		return b
	}
	return b
}
