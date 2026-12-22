package komodo

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"cloudiff.local/agents/komodo-agent/internal/config"
)

func testConfig(url string) config.Komodo {
	return config.Komodo{
		CoreURL:     url,
		ReadPath:    "/read",
		WritePath:   "/write",
		ExecutePath: "/execute",
		APIKey:      "key",
		APISecret:   "secret",
		ReadRetries: 0,
	}
}

func TestCallSendsFrozenEnvelopeAndHeaders(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/read" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		if r.Header.Get("X-Api-Key") != "key" || r.Header.Get("X-Api-Secret") != "secret" {
			t.Errorf("missing api key headers: %v", r.Header)
		}
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &gotBody)
		_, _ = w.Write([]byte(`{"ok":true,"items":[{"name":"cloudif-demo"}]}`))
	}))
	defer srv.Close()

	c := New(testConfig(srv.URL), nil)
	res := c.Call(context.Background(), Read, "ListStacks", map[string]any{"x": 1})
	if !res.OK || res.Status != 200 {
		t.Fatalf("result = %+v", res)
	}
	if gotBody["type"] != "ListStacks" {
		t.Fatalf("body = %#v", gotBody)
	}
	params, _ := gotBody["params"].(map[string]any)
	if params["x"] != float64(1) {
		t.Fatalf("params = %#v", gotBody["params"])
	}
	var decoded map[string]any
	if err := res.Decode(&decoded); err != nil {
		t.Fatal(err)
	}
	if decoded["ok"] != true {
		t.Fatalf("decoded = %#v", decoded)
	}
}

func TestBearerFallback(t *testing.T) {
	var auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	cfg := testConfig(srv.URL)
	cfg.APIKey, cfg.APISecret, cfg.Token = "", "", "tok"
	c := New(cfg, nil)
	if c.AuthMethod() != "bearer_token" {
		t.Fatalf("method = %s", c.AuthMethod())
	}
	_ = c.Call(context.Background(), Read, "ListStacks", nil)
	if auth != "Bearer tok" {
		t.Fatalf("authorization = %q", auth)
	}
}

func TestNon2xxKeepsStatusAndError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(401)
		_, _ = w.Write([]byte(`{"error":"bad credentials"}`))
	}))
	defer srv.Close()
	c := New(testConfig(srv.URL), nil)
	res := c.Call(context.Background(), Write, "UpdateStack", map[string]any{})
	if res.OK || res.Status != 401 || res.Error != "bad credentials" {
		t.Fatalf("result = %+v", res)
	}
}

func TestReadRetriesButExecuteDoesNot(t *testing.T) {
	var reads atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/read" {
			if reads.Add(1) == 1 {
				w.WriteHeader(503)
				_, _ = w.Write([]byte(`{"error":"busy"}`))
				return
			}
			_, _ = w.Write([]byte(`{"ok":true}`))
			return
		}
		w.WriteHeader(503)
		_, _ = w.Write([]byte(`{"error":"busy"}`))
	}))
	defer srv.Close()
	cfg := testConfig(srv.URL)
	cfg.ReadRetries = 2
	c := New(cfg, nil)

	res := c.Call(context.Background(), Read, "ListStacks", nil)
	if !res.OK || reads.Load() != 2 {
		t.Fatalf("read result=%+v attempts=%d", res, reads.Load())
	}

	var executes atomic.Int32
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		executes.Add(1)
		w.WriteHeader(503)
	}))
	defer srv2.Close()
	cfg2 := testConfig(srv2.URL)
	cfg2.ReadRetries = 3
	c2 := New(cfg2, nil)
	if res := c2.Call(context.Background(), Execute, "DeployStack", nil); res.OK {
		t.Fatal("execute should not succeed")
	}
	if executes.Load() != 1 {
		t.Fatalf("execute attempts = %d, want 1", executes.Load())
	}
}

func TestNonJSONBodyBecomesRaw(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("upstream said no"))
	}))
	defer srv.Close()
	c := New(testConfig(srv.URL), nil)
	res := c.Call(context.Background(), Read, "ListStacks", nil)
	if !res.OK {
		t.Fatalf("result = %+v", res)
	}
	var raw map[string]string
	if err := res.Decode(&raw); err != nil || !strings.Contains(raw["raw"], "upstream said no") {
		t.Fatalf("raw = %#v err=%v", raw, err)
	}
}

func TestTimeoutIsClassified(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(80 * time.Millisecond)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	c := New(testConfig(srv.URL), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	res := c.Call(ctx, Read, "ListStacks", nil)
	if res.OK || res.Error != "timeout" || res.Status != 0 {
		t.Fatalf("result = %+v", res)
	}
}

func TestCheckAuthWithoutCredentials(t *testing.T) {
	c := New(config.Komodo{CoreURL: "http://127.0.0.1:1"}, nil)
	res := c.CheckAuth(context.Background())
	if res.OK || res.Method != "none" || !strings.Contains(res.Message, "KOMODO_API_KEY") {
		t.Fatalf("auth = %+v", res)
	}
}
