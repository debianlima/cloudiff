package dokploy

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func newTestClient(t *testing.T, handler http.HandlerFunc) (*Client, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(handler)
	c, err := New(Config{BaseURL: srv.URL, APIKey: "test-key", Version: "0.29.0"})
	if err != nil {
		t.Fatal(err)
	}
	c.HTTP = srv.Client()
	return c, srv
}

func TestNewRejectsUnpinnedVersionAndMissingKey(t *testing.T) {
	if _, err := New(Config{BaseURL: "http://x", APIKey: "k", Version: "latest"}); err == nil {
		t.Fatal("latest must be rejected")
	}
	if _, err := New(Config{BaseURL: "http://x", APIKey: "k", Version: ""}); err == nil {
		t.Fatal("empty version must be rejected")
	}
	if _, err := New(Config{BaseURL: "http://x", APIKey: "", Version: "0.29.0"}); err == nil {
		t.Fatal("missing key must be rejected")
	}
	if _, err := New(Config{BaseURL: "", APIKey: "k", Version: "0.29.0"}); err == nil {
		t.Fatal("missing url must be rejected")
	}
}

func TestCallHeadersAndProjectCreate(t *testing.T) {
	var seenPath, seenKey, seenPin, seenCT string
	c, srv := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		seenPath = r.URL.Path
		seenKey = r.Header.Get("x-api-key")
		seenPin = r.Header.Get(ClientHeader)
		seenCT = r.Header.Get("Content-Type")
		_ = json.NewEncoder(w).Encode(map[string]any{"project": map[string]any{"projectId": "prj_1"}})
	})
	defer srv.Close()
	p, err := c.ProjectCreate(context.Background(), "ciff-demo", "desc")
	if err != nil {
		t.Fatal(err)
	}
	if p.ID != "prj_1" {
		t.Fatalf("id = %q", p.ID)
	}
	if seenPath != "/api/project.create" || seenKey != "test-key" || seenPin != "0.29.0" || seenCT != "application/json" {
		t.Fatalf("path=%s key=%s pin=%s ct=%s", seenPath, seenKey, seenPin, seenCT)
	}
}

func TestListAndErrorResponses(t *testing.T) {
	c, srv := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/project.all":
			_ = json.NewEncoder(w).Encode(map[string]any{"projects": []map[string]any{
				{"projectId": "p1", "name": "ciff-demo"},
			}})
		case "/api/application.byEnvironmentId":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"applicationId": "a1", "name": "ciff-demo-w-1"},
			})
		case "/api/application.rollback":
			http.Error(w, "nope", http.StatusBadRequest)
		default:
			http.NotFound(w, r)
		}
	})
	defer srv.Close()
	projects, err := c.ProjectAll(context.Background())
	if err != nil || len(projects) != 1 || projects[0].ID != "p1" {
		t.Fatalf("projects=%+v err=%v", projects, err)
	}
	apps, err := c.ApplicationsByEnvironment(context.Background(), "env1")
	if err != nil || len(apps) != 1 || apps[0].Name != "ciff-demo-w-1" {
		t.Fatalf("apps=%+v err=%v", apps, err)
	}
	if _, err := c.Rollback(context.Background(), "a1", "v1"); err == nil || !strings.Contains(err.Error(), "dokploy_http_400") {
		t.Fatalf("expected http error, got %v", err)
	}
}

func TestInvalidJSONRejected(t *testing.T) {
	c, srv := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("not-json"))
	})
	defer srv.Close()
	if _, err := c.Rollback(context.Background(), "a1", "v1"); err == nil || err.Error() != "dokploy_invalid_json" {
		t.Fatalf("expected invalid json, got %v", err)
	}
}
