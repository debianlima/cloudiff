package komodo

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestHealthFallsThroughPaths(t *testing.T) {
	var tried []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tried = append(tried, r.URL.Path)
		if r.Header.Get("Authorization") != "Bearer komodo-token" {
			t.Errorf("authorization = %q", r.Header.Get("Authorization"))
		}
		if r.URL.Path != "/health" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	}))
	defer server.Close()
	client := New(Config{BaseURL: server.URL, Token: "komodo-token", Timeout: 2 * time.Second})
	result, err := client.Health(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !result.OK || result.Path != "/health" || result.Status != http.StatusOK {
		t.Fatalf("result = %+v", result)
	}
	if len(tried) != 2 || tried[0] != "/api/health" {
		t.Fatalf("tried = %v", tried)
	}
}

func TestHealthNotConfigured(t *testing.T) {
	client := New(Config{})
	if client.Configured() {
		t.Fatal("must not be configured")
	}
	if _, err := client.Health(context.Background()); err == nil {
		t.Fatal("expected error")
	}
}

func TestCreateWebhookTriesLegacyEndpoints(t *testing.T) {
	var tried []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tried = append(tried, r.URL.Path)
		raw, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(raw), `"cloudif-projeto"`) {
			t.Errorf("payload = %s", raw)
		}
		if r.URL.Path != "/project/webhooks" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"id":"w1"}`))
	}))
	defer server.Close()
	client := New(Config{BaseURL: server.URL, Token: "komodo-token", Timeout: 2 * time.Second})
	result, err := client.CreateWebhook(context.Background(), map[string]any{"name": "cloudif-projeto"})
	if err != nil || !result.OK {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	if result.Path != "/project/webhooks" {
		t.Fatalf("path = %q", result.Path)
	}
	if len(tried) != 2 {
		t.Fatalf("tried = %v", tried)
	}
}

func TestAgentURLTrimsAtKomodoPrefix(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/komodo/project/ensure" {
			t.Errorf("path = %q", r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer agent-token" {
			t.Errorf("authorization = %q", r.Header.Get("Authorization"))
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer server.Close()
	client := New(Config{
		AgentURL:   server.URL + "/komodo/project/ensure",
		AgentToken: "agent-token",
		Timeout:    2 * time.Second,
	})
	result, err := client.Call(context.Background(), "/komodo/project/ensure", map[string]any{"project_slug": "x"})
	if err != nil || !result.OK {
		t.Fatalf("result=%+v err=%v", result, err)
	}
}

func TestAgentFallsBackToKomodoToken(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer shared" {
			t.Errorf("authorization = %q", r.Header.Get("Authorization"))
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	defer server.Close()
	client := New(Config{AgentURL: server.URL, Token: "shared", Timeout: 2 * time.Second})
	if _, err := client.Call(context.Background(), "/komodo/stack/pull", map[string]any{}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestTriggerRequiresURL(t *testing.T) {
	client := New(Config{Token: "x"})
	if _, err := client.Trigger(context.Background(), "", map[string]any{}); err == nil {
		t.Fatal("expected error for empty URL")
	}
}

func TestTransportFailure(t *testing.T) {
	client := New(Config{BaseURL: "http://127.0.0.1:1", Token: "x", Timeout: 100 * time.Millisecond})
	result, err := client.Health(context.Background())
	if err == nil {
		t.Fatal("expected error")
	}
	if result.OK || result.Status != 0 || result.Error == "" {
		t.Fatalf("result = %+v", result)
	}
}
