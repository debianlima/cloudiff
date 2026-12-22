package forgejo

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"cloudiff.local/agents/komodo-agent/internal/config"
)

func TestCommitsMapsLegacyShape(t *testing.T) {
	var gotPath, gotAuth, gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotQuery = r.URL.RawQuery
		_, _ = w.Write([]byte(`[
			{"sha":"0123456789abcdef","html_url":"https://git/commit/1",
			 "commit":{"message":"  hello\n","author":{"name":"Ana","date":"2026-12-13T00:00:00Z"}}}
		]`))
	}))
	defer srv.Close()

	c := New(config.Forgejo{URL: srv.URL, Token: "tok"}, nil)
	items, err := c.Commits(context.Background(), "cloudif", "cloudif-demo", 7)
	if err != nil {
		t.Fatal(err)
	}
	if gotPath != "/api/v1/repos/cloudif/cloudif-demo/commits" {
		t.Fatalf("path = %s", gotPath)
	}
	if gotQuery != "sha=main&limit=7" {
		t.Fatalf("query = %s", gotQuery)
	}
	if gotAuth != "token tok" {
		t.Fatalf("auth = %s", gotAuth)
	}
	if len(items) != 1 || items[0].Short != "0123456" || items[0].Message != "hello" || items[0].Author != "Ana" {
		t.Fatalf("items = %+v", items)
	}
}

func TestCommitsWithoutToken(t *testing.T) {
	c := New(config.Forgejo{URL: "http://127.0.0.1:1"}, nil)
	_, err := c.Commits(context.Background(), "cloudif", "x", 20)
	if !errors.Is(err, ErrTokenNotConfigured) {
		t.Fatalf("err = %v", err)
	}
}

func TestCommitsHTTPError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(404)
		_, _ = w.Write([]byte(`{"message":"not found"}`))
	}))
	defer srv.Close()
	c := New(config.Forgejo{URL: srv.URL, Token: "tok"}, nil)
	_, err := c.Commits(context.Background(), "cloudif", "x", 20)
	var he *HTTPError
	if !errors.As(err, &he) || he.Status != 404 {
		t.Fatalf("err = %v", err)
	}
}
