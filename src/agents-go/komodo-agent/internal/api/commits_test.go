package api

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"cloudiff.local/agents/komodo-agent/internal/config"
	"cloudiff.local/agents/komodo-agent/internal/forgejo"
)

func TestCommitsRoute(t *testing.T) {
	env := newTestEnv(t, nil)
	rec := env.do(http.MethodGet, "/komodo/project/commits?project=demo&limit=5", "", agentAuth())
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body)
	}
	body := decodeBody(t, rec)
	if body["ok"] != true || body["project"] != "demo" || body["repo"] != "cloudif/cloudif-demo" {
		t.Fatalf("body = %#v", body)
	}
	items, _ := body["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("items = %#v", items)
	}
	item := items[0].(map[string]any)
	if item["short"] != "0123456" || item["author"] != "Ana" {
		t.Fatalf("item = %#v", item)
	}
}

func TestCommitsValidation(t *testing.T) {
	env := newTestEnv(t, nil)
	if rec := env.do(http.MethodGet, "/komodo/project/commits", "", agentAuth()); rec.Code != http.StatusBadRequest {
		t.Fatalf("missing project = %d", rec.Code)
	}
	for _, limit := range []string{"0", "101", "abc"} {
		rec := env.do(http.MethodGet, "/komodo/project/commits?project=demo&limit="+limit, "", agentAuth())
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("limit %s = %d body=%s", limit, rec.Code, rec.Body)
		}
	}
}

func TestCommitsWithoutForgejoToken(t *testing.T) {
	env := newTestEnv(t, nil)
	env.api.forgejo = forgejo.New(config.Forgejo{URL: "http://127.0.0.1:1"}, nil)
	rec := env.do(http.MethodGet, "/komodo/project/commits?project=demo", "", agentAuth())
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body)
	}
	body := decodeBody(t, rec)
	if body["error"] != "forgejo_token_not_configured" {
		t.Fatalf("body = %#v", body)
	}
}

func TestCommitsWithoutClient(t *testing.T) {
	env := newTestEnv(t, nil)
	env.api.forgejo = nil
	rec := env.do(http.MethodGet, "/komodo/project/commits?project=demo", "", agentAuth())
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body)
	}
}

func TestCommitsForgejoError(t *testing.T) {
	env := newTestEnv(t, nil)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"message":"down"}`))
	}))
	defer upstream.Close()
	env.api.forgejo = forgejo.New(config.Forgejo{URL: upstream.URL, Token: "t", Timeout: 2 * time.Second}, nil)
	rec := env.do(http.MethodGet, "/komodo/project/commits?project=demo", "", agentAuth())
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body)
	}
	body := decodeBody(t, rec)
	if body["error"] != "forgejo_unavailable" || body["upstream_status"] != float64(503) {
		t.Fatalf("body = %#v", body)
	}
}
