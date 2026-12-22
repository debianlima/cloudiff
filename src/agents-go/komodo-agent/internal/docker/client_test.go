package docker

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestListContainersAndHealth(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/containers/json" || r.URL.Query().Get("all") != "1" {
			t.Errorf("unexpected request %s", r.URL.String())
		}
		_, _ = w.Write([]byte(`[
			{"Id":"abc","Names":["/cloudif-demo-web-1"],"Image":"nginx",
			 "State":"running","Status":"Up 2 hours (healthy)","Labels":{"com.docker.compose.project":"cloudif-demo"}}
		]`))
	}))
	defer srv.Close()

	c, err := New(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	items, err := c.ListContainers(context.Background(), true)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 {
		t.Fatalf("items = %+v", items)
	}
	if items[0].Name() != "cloudif-demo-web-1" || items[0].Health() != "healthy" {
		t.Fatalf("container = %+v", items[0])
	}
}

func TestPing(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/_ping" {
			t.Errorf("path = %s", r.URL.Path)
		}
		_, _ = w.Write([]byte("OK"))
	}))
	defer srv.Close()
	c, _ := New(srv.URL)
	if err := c.Ping(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestUnsupportedHost(t *testing.T) {
	if _, err := New("npipe:////./pipe/docker_engine"); err == nil {
		t.Fatal("expected npipe to be rejected without extra dependencies")
	}
	if _, err := New("weird://x"); err == nil {
		t.Fatal("expected unknown scheme to be rejected")
	}
}
