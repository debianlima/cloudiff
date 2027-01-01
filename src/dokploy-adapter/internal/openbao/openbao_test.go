package openbao

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestAPIKeyFromKVv2(t *testing.T) {
	var seenPath, seenToken string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenPath = r.URL.Path
		seenToken = r.Header.Get("X-Vault-Token")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{"data": map[string]any{"api_key": "dok-secret", "url": "http://dokploy"}},
		})
	}))
	defer srv.Close()
	c := &Client{Addr: srv.URL, Token: "tok-123", Mount: "homolog", HTTP: srv.Client()}
	key, err := c.APIKey(context.Background(), "credentials/dokploy/api", "api_key")
	if err != nil {
		t.Fatal(err)
	}
	if key != "dok-secret" {
		t.Fatalf("key = %q", key)
	}
	if seenPath != "/v1/homolog/data/credentials/dokploy/api" || seenToken != "tok-123" {
		t.Fatalf("path=%s token=%s", seenPath, seenToken)
	}
}

func TestErrorsDoNotLeakToken(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "denied", http.StatusForbidden)
	}))
	defer srv.Close()
	c := &Client{Addr: srv.URL, Token: "super-secret-token", Mount: "homolog", HTTP: srv.Client()}
	_, err := c.APIKey(context.Background(), "missing", "api_key")
	if err == nil {
		t.Fatal("expected error")
	}
	if err.Error() != "openbao_http_403" {
		t.Fatalf("unexpected error text: %v", err)
	}
	unconfigured := &Client{}
	if _, err := unconfigured.ReadKV(context.Background(), "x"); err == nil || err.Error() != "openbao_not_configured" {
		t.Fatalf("missing configured check: %v", err)
	}
	if _, err := c.ReadKV(context.Background(), "../bad"); err == nil {
		t.Fatal("expected path validation")
	}
}
