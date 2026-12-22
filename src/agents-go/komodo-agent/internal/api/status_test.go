package api

import (
	"net/http"
	"testing"
)

func TestStatusEndpoint(t *testing.T) {
	env := newTestEnv(t, nil)
	rec := env.do(http.MethodGet, "/status", "", agentAuth())
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body)
	}
	body := decodeBody(t, rec)
	if body["ok"] != true || body["method"] != "api_key" {
		t.Fatalf("body = %#v", body)
	}
	stacks, _ := body["stacks"].(map[string]any)
	if stacks["count"] != float64(1) || stacks["status"] != float64(200) {
		t.Fatalf("stacks = %#v", stacks)
	}
	servers, _ := body["servers"].(map[string]any)
	if servers["ok"] != true {
		t.Fatalf("servers = %#v", servers)
	}
}

func TestStatusReturns502WhenKomodoFails(t *testing.T) {
	env := newTestEnv(t, nil)
	env.komodo.mu.Lock()
	env.komodo.force = http.StatusInternalServerError
	env.komodo.forceRaw = `{"error":"down"}`
	env.komodo.mu.Unlock()
	rec := env.do(http.MethodGet, "/status", "", agentAuth())
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body)
	}
	body := decodeBody(t, rec)
	if body["ok"] != false {
		t.Fatalf("body = %#v", body)
	}
	stacks, _ := body["stacks"].(map[string]any)
	if stacks["ok"] != false {
		t.Fatalf("stacks = %#v", stacks)
	}
}

func TestAuthTestEndpoint(t *testing.T) {
	env := newTestEnv(t, nil)
	rec := env.do(http.MethodGet, "/auth/test", "", agentAuth())
	if rec.Code != http.StatusOK {
		t.Fatalf("auth/test = %d body=%s", rec.Code, rec.Body)
	}
	body := decodeBody(t, rec)
	if body["ok"] != true || body["method"] != "api_key" {
		t.Fatalf("body = %#v", body)
	}

	env.komodo.mu.Lock()
	env.komodo.force = http.StatusUnauthorized
	env.komodo.forceRaw = `{"error":"bad credentials"}`
	env.komodo.mu.Unlock()
	rec = env.do(http.MethodGet, "/auth/test", "", agentAuth())
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("failed auth/test = %d body=%s", rec.Code, rec.Body)
	}
}
