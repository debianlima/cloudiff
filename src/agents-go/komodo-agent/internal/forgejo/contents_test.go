package forgejo

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"cloudiff.local/agents/komodo-agent/internal/config"
)

func TestContentsShapes(t *testing.T) {
	var method, path, query, auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method, path, query = r.Method, r.URL.EscapedPath(), r.URL.RawQuery
		auth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"name":"docker-compose.yml","encoding":"base64","content":"c2VydmljZXM6IHt9Cg=="}`))
	}))
	defer srv.Close()

	c := New(config.Forgejo{URL: srv.URL, Token: "tok"}, nil)
	res := c.Contents(context.Background(), "cloudif", "cloudif-demo", "docker-compose.yml", "abc1234")
	if !res.OK || res.Status != http.StatusOK {
		t.Fatalf("res = %+v", res)
	}
	if method != http.MethodGet || path != "/api/v1/repos/cloudif/cloudif-demo/contents/docker-compose.yml" {
		t.Fatalf("method/path = %s %s", method, path)
	}
	if query != "ref=abc1234" {
		t.Fatalf("query = %q", query)
	}
	if auth != "token tok" {
		t.Fatalf("auth = %q", auth)
	}
	var decoded map[string]any
	if err := json.Unmarshal(res.Data, &decoded); err != nil {
		t.Fatalf("data = %s err=%v", res.Data, err)
	}
	if decoded["content"] != "c2VydmljZXM6IHt9Cg==" {
		t.Fatalf("data = %#v", decoded)
	}
}

func TestContentsErrorsAndTokenRequired(t *testing.T) {
	c := New(config.Forgejo{URL: "http://127.0.0.1:1"}, nil)
	res := c.Contents(context.Background(), "cloudif", "cloudif-demo", "docker-compose.yml", "abc1234")
	if res.OK || res.Error != "token_not_configured" {
		t.Fatalf("no token res = %+v", res)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"not found"}`))
	}))
	defer srv.Close()
	c = New(config.Forgejo{URL: srv.URL, Token: "tok"}, nil)
	res = c.Contents(context.Background(), "cloudif", "cloudif-demo", "compose.yaml", "abc1234")
	if res.OK || res.Status != http.StatusNotFound || res.Error != "forgejo_status_404" {
		t.Fatalf("404 res = %+v", res)
	}
}
