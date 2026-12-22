package logging

import (
	"context"
	"strings"
	"testing"
)

func TestRedactRemovesSecretValues(t *testing.T) {
	cases := map[string]string{
		"token=abc123":              "token=[redacted]",
		"Authorization: Bearer xyz": "Authorization: [redacted]",
		"password = hunter2":        "password = [redacted]",
		"api_key: k-1":              "api_key: [redacted]",
		"secret:\tvalue":            "secret:\t[redacted]",
		"nothing to hide here":      "nothing to hide here",
	}
	for in, want := range cases {
		if got := Redact(in); got != want {
			t.Errorf("Redact(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRedactCapsLength(t *testing.T) {
	got := Redact(strings.Repeat("x", 10000))
	if len(got) != maxErrorOutput {
		t.Fatalf("len = %d, want %d", len(got), maxErrorOutput)
	}
}

func TestTraceRoundTrip(t *testing.T) {
	ctx := WithTraceID(context.Background(), "trace-1")
	if got := TraceID(ctx); got != "trace-1" {
		t.Fatalf("TraceID = %q", got)
	}
	if TraceID(context.Background()) != "" {
		t.Fatal("unexpected trace id")
	}
	if WithTraceID(context.Background(), "") == nil {
		t.Fatal("nil context")
	}
}

func TestTraceFromHeadersPrecedence(t *testing.T) {
	headers := map[string]string{
		"X-Request-Id":        "req-1",
		"X-Trace-Id":          "trace-2",
		"X-Cloudiff-Trace-Id": "cloudiff-3",
	}
	got := TraceFromHeaders(func(k string) string { return headers[k] })
	if got != "cloudiff-3" {
		t.Fatalf("got %q, want cloudiff-3", got)
	}
	delete(headers, "X-Cloudiff-Trace-Id")
	if got := TraceFromHeaders(func(k string) string { return headers[k] }); got != "trace-2" {
		t.Fatalf("got %q, want trace-2", got)
	}
	if got := TraceFromHeaders(nil); got != "" {
		t.Fatalf("nil getter = %q", got)
	}
	long := strings.Repeat("a", 300)
	if got := TraceFromHeaders(func(string) string { return long }); len(got) != 128 {
		t.Fatalf("len = %d, want 128", len(got))
	}
}
