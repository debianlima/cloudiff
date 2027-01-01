package openbao

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"cloudiff.local/agents/mcp-shell-go/internal/logging"
)

type fakeOpenBao struct {
	server     *httptest.Server
	lookups    int32
	exchanges  int32
	mu         sync.Mutex
	lastLookup string
	lastLogin  map[string]any
}

func newFakeOpenBao(t *testing.T) *fakeOpenBao {
	t.Helper()
	f := &fakeOpenBao{}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/auth/token/lookup-self", func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&f.lookups, 1)
		tok := r.Header.Get("X-Vault-Token")
		f.mu.Lock()
		f.lastLookup = tok
		f.mu.Unlock()
		switch tok {
		case "good-token":
			w.Write([]byte(`{"data":{"policies":["mcp-shell"],"meta":{"username":"alice"},"display_name":"Alice"}}`))
		case "root-token":
			w.Write([]byte(`{"data":{"policies":["mcp-shell","mcp-shell-root"],"display_name":"Root"}}`))
		case "denied-token":
			w.Write([]byte(`{"data":{"policies":["other"]}}`))
		case "nonjson":
			w.Write([]byte(`not-json`))
		default:
			http.Error(w, `{"errors":["permission denied"]}`, http.StatusForbidden)
		}
	})
	mux.HandleFunc("/v1/auth/", func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/login") || r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		atomic.AddInt32(&f.exchanges, 1)
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		f.lastLogin = body
		f.mu.Unlock()
		jwt, _ := body["jwt"].(string)
		switch jwt {
		case "idp-jwt-good":
			w.Write([]byte(`{"auth":{"client_token":"ob-token","policies":["mcp-shell","mcp-shell-root"],"metadata":{"username":"idp-user"},"lease_duration":120}}`))
		case "idp-jwt-nometa":
			w.Write([]byte(`{"auth":{"client_token":"ob-token","policies":["mcp-shell"],"display_name":"Display","lease_duration":0}}`))
		case "idp-jwt-denied":
			w.Write([]byte(`{"auth":{"client_token":"ob-token","policies":["other"],"lease_duration":30}}`))
		case "idp-jwt-notoken":
			w.Write([]byte(`{"auth":{"policies":["mcp-shell"]}}`))
		default:
			http.Error(w, `{"errors":["invalid jwt"]}`, http.StatusBadRequest)
		}
	})
	f.server = httptest.NewServer(mux)
	t.Cleanup(f.server.Close)
	return f
}

func TestLookupCachesAndExpires(t *testing.T) {
	ob := newFakeOpenBao(t)
	log := logging.New(nil, nil)
	c := New(ob.server.URL+"/", "jwt", "mcp-user", log)
	now := time.Unix(1000, 0)
	c.Now = func() time.Time { return now }

	d1 := c.Lookup("good-token")
	if d1 == nil || d1["meta"].(map[string]any)["username"] != "alice" {
		t.Fatalf("unexpected lookup data: %v", d1)
	}
	d2 := c.Lookup("good-token")
	if d2 == nil {
		t.Fatal("cached lookup returned nil")
	}
	if got := atomic.LoadInt32(&ob.lookups); got != 1 {
		t.Errorf("lookup requests = %d, want 1 (cached)", got)
	}
	ob.mu.Lock()
	if ob.lastLookup != "good-token" {
		t.Errorf("X-Vault-Token = %q", ob.lastLookup)
	}
	ob.mu.Unlock()

	now = now.Add(31 * time.Second)
	if d := c.Lookup("good-token"); d == nil {
		t.Fatal("re-lookup failed")
	}
	if got := atomic.LoadInt32(&ob.lookups); got != 2 {
		t.Errorf("lookup requests after TTL = %d, want 2", got)
	}
}

func TestLookupFailuresNotCached(t *testing.T) {
	ob := newFakeOpenBao(t)
	c := New(ob.server.URL, "jwt", "mcp-user", logging.New(nil, nil))
	if d := c.Lookup("bad-token"); d != nil {
		t.Errorf("403 should return nil, got %v", d)
	}
	if d := c.Lookup("nonjson"); d != nil {
		t.Errorf("invalid JSON should return nil, got %v", d)
	}
	if got := atomic.LoadInt32(&ob.lookups); got != 2 {
		t.Errorf("failures must not be cached: %d lookups", got)
	}
	// Empty data object is cached (Python returns {} and caches it).
	if d := c.Lookup("denied-token"); d == nil || d["policies"] == nil {
		t.Errorf("denied-token data missing: %v", d)
	}
}

func TestLookupUnreachable(t *testing.T) {
	c := New("http://127.0.0.1:1", "jwt", "mcp-user", logging.New(nil, nil))
	if d := c.Lookup("x"); d != nil {
		t.Errorf("unreachable lookup should be nil, got %v", d)
	}
}

func TestExchangeSuccessAndCache(t *testing.T) {
	ob := newFakeOpenBao(t)
	var srvLog bytes.Buffer
	c := New(ob.server.URL, "custom-mount", "custom-role", logging.New(&srvLog, nil))
	now := time.Unix(2000, 0)
	c.Now = func() time.Time { return now }

	info := c.Exchange("idp-jwt-good")
	if info == nil {
		t.Fatalf("exchange failed, log=%s", srvLog.String())
	}
	if info["identity"] != "idp-user" {
		t.Errorf("identity = %v", info["identity"])
	}
	pol, _ := info["policies"].([]any)
	if len(pol) != 2 || pol[0] != "mcp-shell" {
		t.Errorf("policies = %v", info["policies"])
	}
	if got := atomic.LoadInt32(&ob.exchanges); got != 1 {
		t.Errorf("exchange requests = %d", got)
	}
	ob.mu.Lock()
	if ob.lastLogin["role"] != "custom-role" || ob.lastLogin["jwt"] != "idp-jwt-good" {
		t.Errorf("login body = %v", ob.lastLogin)
	}
	ob.mu.Unlock()
	if !strings.Contains(srvLog.String(), `"event":"jwt_ok"`) {
		t.Errorf("expected jwt_ok log, got %s", srvLog.String())
	}

	// Cached for lease_duration (120 s).
	now = now.Add(100 * time.Second)
	if info := c.Exchange("idp-jwt-good"); info == nil || atomic.LoadInt32(&ob.exchanges) != 1 {
		t.Error("exchange should be cached within lease")
	}
	now = now.Add(30 * time.Second)
	if info := c.Exchange("idp-jwt-good"); info == nil || atomic.LoadInt32(&ob.exchanges) != 2 {
		t.Errorf("exchange cache should expire after lease; count=%d", ob.exchanges)
	}
}

func TestExchangeLeaseZeroAndDisplayName(t *testing.T) {
	ob := newFakeOpenBao(t)
	c := New(ob.server.URL, "", "", logging.New(nil, nil))
	if c.Mount != "jwt" || c.Role != "mcp-user" {
		t.Errorf("defaults = %q/%q", c.Mount, c.Role)
	}
	info := c.Exchange("idp-jwt-nometa")
	if info == nil || info["identity"] != "Display" {
		t.Fatalf("info = %v", info)
	}
}

func TestExchangeFailuresLog(t *testing.T) {
	ob := newFakeOpenBao(t)
	var srvLog bytes.Buffer
	c := New(ob.server.URL, "jwt", "mcp-user", logging.New(&srvLog, nil))

	if info := c.Exchange("idp-jwt-bad"); info != nil {
		t.Errorf("bad jwt should fail, got %v", info)
	}
	line := srvLog.String()
	if !strings.Contains(line, `"event":"jwt_exchange_fail"`) || !strings.Contains(line, `"http":400`) {
		t.Errorf("expected jwt_exchange_fail http=400, got %s", line)
	}
	if !strings.Contains(line, "invalid jwt") {
		t.Errorf("expected upstream detail in log, got %s", line)
	}

	srvLog.Reset()
	if info := c.Exchange("idp-jwt-notoken"); info != nil {
		t.Errorf("missing client_token should fail, got %v", info)
	}
	if strings.Contains(srvLog.String(), "jwt_ok") {
		t.Errorf("must not log jwt_ok without token: %s", srvLog.String())
	}

	srvLog.Reset()
	c2 := New("http://127.0.0.1:1", "jwt", "mcp-user", logging.New(&srvLog, nil))
	if info := c2.Exchange("anything"); info != nil {
		t.Errorf("unreachable exchange should be nil")
	}
	if !strings.Contains(srvLog.String(), `"http":0`) {
		t.Errorf("expected http=0 in failure log, got %s", srvLog.String())
	}
}
