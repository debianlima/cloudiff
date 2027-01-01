package obs

import (
	"bytes"
	"strings"
	"testing"
)

func TestRedactRemovesBearerAndAssignments(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"Authorization: Bearer supersecret", "supersecret"},
		{"token=abc123", "abc123"},
		{"KOMODO_API_SECRET=shh", "shh"},
		{`{"password":"hunter2"}`, "hunter2"},
		{"api_key: k-123, next=ok", "k-123"},
		{"nothing to redact here", ""},
	}
	for _, tc := range cases {
		got := Redact(tc.in)
		if tc.want != "" && strings.Contains(got, tc.want) {
			t.Errorf("Redact(%q) = %q still contains %q", tc.in, got, tc.want)
		}
		if tc.want != "" && !strings.Contains(got, "<redacted>") {
			t.Errorf("Redact(%q) = %q missing marker", tc.in, got)
		}
	}
}

func TestLoggerRedactsMessageAndAttrs(t *testing.T) {
	var buf bytes.Buffer
	logger := NewLogger("info", &buf)
	logger.Info("probe Authorization: Bearer abcdef", "token", "tok-123", "detail", "password=hunter2")
	out := buf.String()
	for _, leaked := range []string{"abcdef", "tok-123", "hunter2"} {
		if strings.Contains(out, leaked) {
			t.Fatalf("log leaked %q: %s", leaked, out)
		}
	}
	if !strings.Contains(out, "<redacted>") {
		t.Fatalf("log missing redaction marker: %s", out)
	}
	if !strings.Contains(out, `"level":"INFO"`) {
		t.Fatalf("not JSON logs: %s", out)
	}
}

func TestMetricsRenderAndLabels(t *testing.T) {
	m := NewMetrics()
	m.SetBuildInfo("1.2.3", "komodo-agent/1", "go1.26.3")
	m.Inc("cloudif_komodo_agent_http_requests_total", map[string]string{"route": "status", "method": "GET", "code": "200"})
	m.Observe("cloudif_komodo_agent_http_request_duration_seconds", map[string]string{"route": "status", "method": "GET"}, 0.012)
	m.SetGauge("cloudif_komodo_agent_ready", map[string]string{"component": "komodo"}, 1)
	m.SetGauge("cloudif_komodo_agent_start_time_seconds", nil, 1797213930)
	m.Add("cloudif_komodo_agent_http_inflight_requests", nil, 2)

	out := m.Render()
	for _, want := range []string{
		`cloudif_komodo_agent_build_info{contract="komodo-agent/1",go_version="go1.26.3",version="1.2.3"} 1`,
		`cloudif_komodo_agent_http_requests_total{code="200",method="GET",route="status"} 1`,
		`cloudif_komodo_agent_http_inflight_requests 2`,
		`cloudif_komodo_agent_ready{component="komodo"} 1`,
		`cloudif_komodo_agent_start_time_seconds 1797213930`,
		`cloudif_komodo_agent_http_request_duration_seconds_bucket{method="GET",route="status",le="0.025"} 1`,
		`cloudif_komodo_agent_http_request_duration_seconds_count{method="GET",route="status"} 1`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("metrics missing %q\n%s", want, out)
		}
	}
}

func TestMetricsLabelEscaping(t *testing.T) {
	m := NewMetrics()
	m.Inc("cloudif_komodo_agent_not_implemented_total", map[string]string{"route": "a\"b\nc"})
	out := m.Render()
	if !strings.Contains(out, `route="a\"b\nc"`) {
		t.Fatalf("label not escaped: %s", out)
	}
}
