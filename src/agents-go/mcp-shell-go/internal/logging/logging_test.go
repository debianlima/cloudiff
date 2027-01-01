package logging

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestServerAndOAuthEventShape(t *testing.T) {
	var server, oauth bytes.Buffer
	l := New(&server, &oauth)
	fixed := time.Date(2026, 12, 20, 10, 0, 0, 0, time.FixedZone("BRT", -3*3600))
	l.SetNow(func() time.Time { return fixed })

	l.Server(map[string]any{"event": "req", "verb": "GET", "path": "/health"})
	l.OAuth("oauth_authorize", map[string]any{"client_id": "dcr-1"})

	var srec map[string]any
	if err := json.Unmarshal(server.Bytes(), &srec); err != nil {
		t.Fatalf("server log not JSON: %v (%q)", err, server.String())
	}
	if srec["event"] != "req" || srec["verb"] != "GET" {
		t.Errorf("server fields: %v", srec)
	}
	if srec["ts"] != "2026-12-20T10:00:00-0300" {
		t.Errorf("server ts = %v", srec["ts"])
	}
	if !strings.HasSuffix(server.String(), "\n") || strings.Count(server.String(), "\n") != 1 {
		t.Errorf("server log should be one line: %q", server.String())
	}

	var orec map[string]any
	if err := json.Unmarshal(oauth.Bytes(), &orec); err != nil {
		t.Fatalf("oauth log not JSON: %v (%q)", err, oauth.String())
	}
	if orec["event"] != "oauth_authorize" || orec["client_id"] != "dcr-1" || orec["ts"] != "2026-12-20T10:00:00-0300" {
		t.Errorf("oauth fields: %v", orec)
	}
}

func TestNonASCIIAndNilLogger(t *testing.T) {
	var buf bytes.Buffer
	l := New(&buf, nil)
	l.Server(map[string]any{"event": "x", "msg": "política"})
	if !strings.Contains(buf.String(), "política") {
		t.Errorf("expected raw UTF-8, got %q", buf.String())
	}
	var nilLogger *Logger
	nilLogger.Server(map[string]any{"event": "x"})
	nilLogger.OAuth("x", nil)
}

func TestNoSharedMutation(t *testing.T) {
	var buf bytes.Buffer
	l := New(&buf, &buf)
	fields := map[string]any{"event": "x"}
	l.Server(fields)
	if _, ok := fields["ts"]; ok {
		t.Error("Server must not mutate the caller map")
	}
}
