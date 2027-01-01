package forgejo

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"cloudiff.local/agents/komodo-agent/internal/config"
)

func TestBranchOpsRequireToken(t *testing.T) {
	c := New(config.Forgejo{URL: "http://127.0.0.1:1"}, nil)
	res := c.CreateBranch(context.Background(), "cloudif", "cloudif-demo", "b", "abc1234")
	if res.OK || res.Error != "token_not_configured" {
		t.Fatalf("res = %+v", res)
	}
}

func TestBranchOpsShapes(t *testing.T) {
	var method, path, body, auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method, path = r.Method, r.URL.EscapedPath()
		auth = r.Header.Get("Authorization")
		if r.Method == http.MethodPost {
			raw := make([]byte, r.ContentLength)
			_, _ = r.Body.Read(raw)
			body = string(raw)
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"name":"cloudif-rollback/demo"}`))
	}))
	defer srv.Close()

	c := New(config.Forgejo{URL: srv.URL, Token: "tok"}, nil)
	res := c.CreateBranch(context.Background(), "cloudif", "cloudif-demo", "cloudif-rollback/demo", "abcdef1")
	if !res.OK || res.Status != http.StatusCreated {
		t.Fatalf("res = %+v", res)
	}
	if method != http.MethodPost || !strings.HasSuffix(path, "/api/v1/repos/cloudif/cloudif-demo/branches") {
		t.Fatalf("method/path = %s %s", method, path)
	}
	if auth != "token tok" {
		t.Fatalf("auth = %q", auth)
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(body), &payload); err != nil {
		t.Fatal(err)
	}
	if payload["new_branch_name"] != "cloudif-rollback/demo" || payload["old_ref_name"] != "abcdef1" {
		t.Fatalf("payload = %#v", payload)
	}
	var decoded struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(res.Data, &decoded); err != nil || decoded.Name != "cloudif-rollback/demo" {
		t.Fatalf("data = %s err=%v", res.Data, err)
	}
}

func TestBranchOpsErrorEnvelopes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/missing") {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"not found"}`))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`not json`))
	}))
	defer srv.Close()
	c := New(config.Forgejo{URL: srv.URL, Token: "tok"}, nil)

	res := c.Branch(context.Background(), "owner", "repo", "missing")
	if res.OK || res.Status != http.StatusNotFound || res.Error != "forgejo_status_404" {
		t.Fatalf("404 res = %+v", res)
	}
	var decoded map[string]any
	if err := json.Unmarshal(res.Data, &decoded); err != nil || decoded["message"] != "not found" {
		t.Fatalf("data = %s err=%v", res.Data, err)
	}

	res = c.DeleteBranch(context.Background(), "owner", "repo", "b")
	if !res.OK {
		t.Fatalf("non-json 200 must still be ok: %+v", res)
	}
	if err := json.Unmarshal(res.Data, &decoded); err != nil || decoded["raw"] != "not json" {
		t.Fatalf("data = %s err=%v", res.Data, err)
	}
}

func TestBranchOpsTransportFailure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	url := srv.URL
	srv.Close()
	c := New(config.Forgejo{URL: url, Token: "tok"}, nil)
	res := c.PatchRef(context.Background(), "owner", "repo", "b", "abc1234")
	if res.OK || res.Status != 0 || res.Error == "" {
		t.Fatalf("res = %+v", res)
	}
}
