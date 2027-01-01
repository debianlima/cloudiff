package httpx

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestMarshalNoHTMLEscape(t *testing.T) {
	b := Marshal(map[string]any{"x": "<a>&"})
	if string(b) != `{"x":"<a>&"}` {
		t.Errorf("Marshal = %s", b)
	}
}

func TestWriteJSON(t *testing.T) {
	rec := httptest.NewRecorder()
	WriteJSON(rec, 201, map[string]any{"ok": true}, map[string]string{"X-Test": "1"})
	if rec.Code != 201 {
		t.Errorf("status = %d", rec.Code)
	}
	if got := rec.Header().Get("Content-Type"); got != "application/json; charset=utf-8" {
		t.Errorf("content-type = %q", got)
	}
	if got := rec.Header().Get("Content-Length"); got != "11" {
		t.Errorf("content-length = %q", got)
	}
	if rec.Header().Get("X-Test") != "1" {
		t.Error("extra header missing")
	}
}

func TestWriteSSE(t *testing.T) {
	rec := httptest.NewRecorder()
	WriteSSE(rec, 200, map[string]any{"id": 1}, map[string]string{"Mcp-Session-Id": "abc"})
	body := rec.Body.String()
	if !strings.HasPrefix(body, "event: message\ndata: ") || !strings.HasSuffix(body, "\n\n") {
		t.Errorf("unexpected SSE body %q", body)
	}
	payload := strings.TrimSuffix(strings.TrimPrefix(body, "event: message\ndata: "), "\n\n")
	var doc map[string]any
	if err := json.Unmarshal([]byte(payload), &doc); err != nil || doc["id"] != float64(1) {
		t.Errorf("SSE payload invalid: %v %v", payload, err)
	}
	if rec.Header().Get("Content-Type") != "text/event-stream" || rec.Header().Get("Cache-Control") != "no-cache" {
		t.Errorf("SSE headers: %v", rec.Header())
	}
	if rec.Header().Get("Content-Length") != "31" {
		t.Errorf("SSE content-length = %q (body len %d)", rec.Header().Get("Content-Length"), len(body))
	}
}

func TestWriteEmpty(t *testing.T) {
	rec := httptest.NewRecorder()
	WriteEmpty(rec, http.StatusAccepted)
	if rec.Code != 202 || rec.Body.Len() != 0 || rec.Header().Get("Content-Length") != "0" {
		t.Errorf("WriteEmpty: code=%d body=%q cl=%q", rec.Code, rec.Body.String(), rec.Header().Get("Content-Length"))
	}
}

func TestReadBodyChunked(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(ReadBody(r))
	}))
	defer srv.Close()
	body := `{"jsonrpc":"2.0"}`
	req, _ := http.NewRequest(http.MethodPost, srv.URL, strings.NewReader(body))
	req.ContentLength = -1 // forces chunked transfer encoding
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	got, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != body {
		t.Errorf("chunked body = %q", got)
	}
}
