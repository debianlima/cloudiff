package mcpserver

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"cloudiff.local/agents/mcp-shell-go/internal/config"
	"cloudiff.local/agents/mcp-shell-go/internal/oauth"
)

type fakeOB struct {
	server    *httptest.Server
	lookups   int32
	exchanges int32
}

func newFakeOB(t *testing.T) *fakeOB {
	t.Helper()
	f := &fakeOB{}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/auth/token/lookup-self", func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&f.lookups, 1)
		switch r.Header.Get("X-Vault-Token") {
		case "ob-good":
			_, _ = w.Write([]byte(`{"data":{"policies":["mcp-shell"],"meta":{"username":"alice"},"display_name":"Alice"}}`))
		case "ob-root":
			_, _ = w.Write([]byte(`{"data":{"policies":["mcp-shell","mcp-shell-root"],"display_name":"Root"}}`))
		case "ob-denied":
			_, _ = w.Write([]byte(`{"data":{"policies":["other"]}}`))
		default:
			http.Error(w, `{"errors":["permission denied"]}`, http.StatusForbidden)
		}
	})
	mux.HandleFunc("/v1/auth/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/login") {
			http.NotFound(w, r)
			return
		}
		atomic.AddInt32(&f.exchanges, 1)
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		switch body["jwt"] {
		case "idp.jwt.good":
			_, _ = w.Write([]byte(`{"auth":{"client_token":"tok","policies":["mcp-shell","mcp-shell-root"],"metadata":{"username":"authentik-alice"},"lease_duration":60}}`))
		case "idp.jwt.denied":
			_, _ = w.Write([]byte(`{"auth":{"client_token":"tok","policies":["other"],"lease_duration":60}}`))
		default:
			http.Error(w, `{"errors":["invalid jwt"]}`, http.StatusBadRequest)
		}
	})
	f.server = httptest.NewServer(mux)
	t.Cleanup(f.server.Close)
	return f
}

func authWith(t *testing.T, s *Server, authorization string) authResult {
	t.Helper()
	req := httptest.NewRequest("POST", "/mcp", nil)
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	return s.authorize(req)
}

func TestAuthorizeOpenBaoTokens(t *testing.T) {
	ob := newFakeOB(t)
	s, _ := newTestServer(t, map[string]any{"openbao_addr": ob.server.URL})

	res := authWith(t, s, "Bearer ob-good")
	if !res.OK || res.Identity != "alice" || res.Reason != "" {
		t.Errorf("ob-good = %+v", res)
	}
	if len(res.Policies) != 1 || res.Policies[0] != "mcp-shell" {
		t.Errorf("ob-good policies = %v", res.Policies)
	}
	res = authWith(t, s, "Bearer ob-root")
	if !res.OK || res.Identity != "Root" || len(res.Policies) != 2 {
		t.Errorf("ob-root = %+v", res)
	}
	res = authWith(t, s, "Bearer ob-denied")
	if res.OK || res.Reason != "policy_denied" {
		t.Errorf("ob-denied = %+v", res)
	}
	if pol, _ := res.Meta["policies"].([]string); len(pol) != 1 || pol[0] != "other" {
		t.Errorf("ob-denied meta = %v", res.Meta)
	}
	res = authWith(t, s, "Bearer unknown-token")
	if res.OK || res.Reason != "invalid_token" {
		t.Errorf("unknown token = %+v", res)
	}
	res = authWith(t, s, "")
	if res.OK || res.Reason != "missing_token" {
		t.Errorf("missing header = %+v", res)
	}
}

func TestAuthorizeJWTExchange(t *testing.T) {
	ob := newFakeOB(t)
	s, _ := newTestServer(t, map[string]any{"openbao_addr": ob.server.URL})

	res := authWith(t, s, "Bearer idp.jwt.good")
	if !res.OK || res.Identity != "authentik-alice" {
		t.Errorf("exchange good = %+v", res)
	}
	if len(res.Policies) != 2 || res.Policies[1] != "mcp-shell-root" {
		t.Errorf("exchange policies = %v", res.Policies)
	}
	res = authWith(t, s, "Bearer idp.jwt.denied")
	if res.OK || res.Reason != "policy_denied" {
		t.Errorf("exchange denied = %+v", res)
	}
	res = authWith(t, s, "Bearer idp.jwt.bad")
	if res.OK || res.Reason != "invalid_token" {
		t.Errorf("exchange failure = %+v", res)
	}
	// Second call for the same JWT uses the exchange cache.
	before := atomic.LoadInt32(&ob.exchanges)
	authWith(t, s, "Bearer idp.jwt.good")
	if after := atomic.LoadInt32(&ob.exchanges); after != before {
		t.Errorf("exchange cache miss: %d -> %d", before, after)
	}
}

func TestAuthorizeOpenBaoUnreachable(t *testing.T) {
	s, _ := newTestServer(t, map[string]any{"openbao_addr": "http://127.0.0.1:1"})
	res := authWith(t, s, "Bearer some-opaque-token")
	if res.OK || res.Reason != "invalid_token" {
		t.Errorf("unreachable = %+v", res)
	}
	res = authWith(t, s, "Bearer a.b.c")
	if res.OK || res.Reason != "invalid_token" {
		t.Errorf("unreachable jwt = %+v", res)
	}
}

func TestAuthorizeRequiredPolicyConfig(t *testing.T) {
	ob := newFakeOB(t)
	s, _ := newTestServer(t, map[string]any{"openbao_addr": ob.server.URL, "required_policy": "mcp-shell-root"})
	if res := authWith(t, s, "Bearer ob-good"); res.OK || res.Reason != "policy_denied" {
		t.Errorf("required root policy: %+v", res)
	}
	if res := authWith(t, s, "Bearer ob-root"); !res.OK {
		t.Errorf("root token should pass: %+v", res)
	}
}

func TestVerifyLocalJWT(t *testing.T) {
	s, cfg := newTestServer(t, nil)
	now := time.Now()
	s.Now = func() time.Time { return now }

	tok := localToken(t, cfg, "alice", []string{"mcp-shell"}, nil)
	if claims := s.verifyLocalJWT(tok); claims == nil || claims["sub"] != "alice" {
		t.Errorf("valid token rejected: %v", claims)
	}
	// Admin group claims flow into policies.
	rootTok, _ := oauth.Sign(cfg.Lookup, "root", "root@example.test", 3600, []string{"mcp-shell", "mcp-shell-root"}, []string{"admins"}, now)
	if claims := s.verifyLocalJWT(rootTok); claims == nil {
		t.Error("root token rejected")
	} else if pol, _ := claims["policies"].([]any); len(pol) != 2 {
		t.Errorf("claims policies = %v", claims["policies"])
	}

	// Aud must be public_base + "/mcp".
	wrongAud, _ := oauth.Sign(func(k string) any {
		if k == "public_base" {
			return "https://other.example"
		}
		return cfg.Lookup(k)
	}, "alice", nil, 3600, nil, nil, now)
	if s.verifyLocalJWT(wrongAud) != nil {
		t.Error("wrong aud accepted")
	}
	// Expiry.
	expired, _ := oauth.Sign(cfg.Lookup, "alice", nil, -1, nil, nil, now)
	if s.verifyLocalJWT(expired) != nil {
		t.Error("expired token accepted")
	}
	// Wrong secret.
	wrongSecret, _ := oauth.Sign(func(k string) any {
		if k == "local_jwt_secret" {
			return "other"
		}
		return cfg.Lookup(k)
	}, "alice", nil, 3600, nil, nil, now)
	if s.verifyLocalJWT(wrongSecret) != nil {
		t.Error("wrong secret accepted")
	}
	// Empty secret disables local JWT validation entirely.
	s2, _ := newTestServer(t, map[string]any{"local_jwt_secret": ""})
	if s2.verifyLocalJWT(tok) != nil {
		t.Error("empty secret must reject local JWT")
	}
	if s.verifyLocalJWT("a.b") != nil || s.verifyLocalJWT("a.b.c.d") != nil {
		t.Error("malformed tokens must be rejected")
	}
	// Missing public_base means expected aud is "/mcp".
	s3, _ := newTestServer(t, map[string]any{"public_base": ""})
	bareAud, _ := oauth.Sign(func(k string) any {
		if k == "public_base" {
			return ""
		}
		return cfg.Lookup(k)
	}, "alice", nil, 3600, nil, nil, now)
	// claims aud == "/mcp"; verifyLocalJWT also expects "/mcp".
	if s3.verifyLocalJWT(bareAud) == nil {
		t.Error("aud /mcp should be accepted when public_base is empty")
	}
}

// fakeIDToken builds an unsigned JWT used as the IdP id_token.
func fakeIDToken(claims map[string]any) string {
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`))
	payload, _ := json.Marshal(claims)
	return header + "." + base64.RawURLEncoding.EncodeToString(payload) + ".sig"
}

func TestOpaqueOAuthFlowThroughServer(t *testing.T) {
	var idp *httptest.Server
	idp = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issuer":                 idp.URL,
				"authorization_endpoint": idp.URL + "/auth",
				"token_endpoint":         idp.URL + "/token",
				"userinfo_endpoint":      idp.URL + "/userinfo",
			})
		case "/token":
			_ = r.ParseForm()
			if r.PostForm.Get("code") == "bad-code" {
				w.WriteHeader(400)
				_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
				return
			}
			idToken := fakeIDToken(map[string]any{
				"sub": "alice", "email": "alice@example.test", "groups": []any{"admins"},
				"exp": time.Now().Add(time.Hour).Unix(),
			})
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token": "upstream", "id_token": idToken,
				"refresh_token": "refresh-1", "expires_in": 600,
			})
		case "/userinfo":
			_ = json.NewEncoder(w).Encode(map[string]any{"sub": "upstream-user"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer idp.Close()

	s, cfg := newTestServer(t, map[string]any{
		"idp_issuer":    idp.URL,
		"idp_client_id": "mcp-public",
		"admin_group":   "admins",
		"oauth_scopes":  []any{"openid", "mcp"},
		"public_base":   "https://mcp.example",
	})

	// 1. Dynamic client registration through the server route.
	rec := do(t, s, "POST", "/register", `{"redirect_uris":["https://chatgpt.com/cb"]}`, nil)
	if rec.Code != 201 {
		t.Fatalf("register: %d %s", rec.Code, rec.Body.String())
	}
	cid := decodeJSON(t, rec)["client_id"].(string)

	// 2. Authorize -> redirect to IdP.
	verifier := "integration-verifier-0123456789abcdefghijklmnop"
	challenge := oauth.PKCEChallenge(verifier)
	q := url.Values{}
	q.Set("client_id", cid)
	q.Set("redirect_uri", "https://chatgpt.com/cb")
	q.Set("state", "client-state")
	q.Set("code_challenge", challenge)
	rec = do(t, s, "GET", "/authorize?"+q.Encode(), "", nil)
	if rec.Code != 302 {
		t.Fatalf("authorize: %d %s", rec.Code, rec.Body.String())
	}
	loc, _ := url.Parse(rec.Header().Get("Location"))
	ourState := loc.Query().Get("state")
	if loc.String() == "" || len(ourState) != 32 {
		t.Fatalf("authorize location = %q", rec.Header().Get("Location"))
	}

	// 3. Callback -> redirect back to client with our code.
	cq := url.Values{}
	cq.Set("code", "idp-code")
	cq.Set("state", ourState)
	rec = do(t, s, "GET", "/auth/callback?"+cq.Encode(), "", nil)
	if rec.Code != 302 {
		t.Fatalf("callback: %d %s", rec.Code, rec.Body.String())
	}
	cbLoc, _ := url.Parse(rec.Header().Get("Location"))
	ourCode := cbLoc.Query().Get("code")
	if ourCode == "" || cbLoc.Query().Get("state") != "client-state" {
		t.Fatalf("callback location = %s", rec.Header().Get("Location"))
	}

	// 4. Token exchange -> opaque mcp_ token.
	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", ourCode)
	form.Set("code_verifier", verifier)
	form.Set("redirect_uri", "https://chatgpt.com/cb")
	rec = do(t, s, "POST", "/token", form.Encode(), map[string]string{"Content-Type": "application/x-www-form-urlencoded"})
	if rec.Code != 200 {
		t.Fatalf("token: %d %s", rec.Code, rec.Body.String())
	}
	access := decodeJSON(t, rec)["access_token"].(string)
	if !strings.HasPrefix(access, "mcp_") {
		t.Fatalf("access = %q", access)
	}

	// 5. The opaque token authorizes MCP calls and carries the admin group.
	rec = rpcCall(t, s, access, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize"})
	if rec.Code != 200 {
		t.Fatalf("initialize with opaque: %d %s", rec.Code, rec.Body.String())
	}
	rec = rpcCall(t, s, access, map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/list"})
	if rec.Code != 200 || len(decodeJSON(t, rec)["result"].(map[string]any)["tools"].([]any)) != 3 {
		t.Errorf("tools/list with opaque: %d %s", rec.Code, rec.Body.String())
	}
	dir := t.TempDir()
	rec = rpcCall(t, s, access, map[string]any{
		"jsonrpc": "2.0", "id": 3, "method": "tools/call",
		"params": map[string]any{"name": "list_files", "arguments": map[string]any{"path": dir}},
	})
	if rec.Code != 200 {
		t.Fatalf("list_files with opaque: %d", rec.Code)
	}
	result := decodeJSON(t, rec)["result"].(map[string]any)
	if result["isError"] != false {
		t.Errorf("list_files result = %v", result)
	}

	// 6. userinfo resolves the opaque token locally.
	rec = do(t, s, "GET", "/userinfo", "", map[string]string{"Authorization": "Bearer " + access})
	if rec.Code != 200 {
		t.Fatalf("userinfo: %d %s", rec.Code, rec.Body.String())
	}
	ui := decodeJSON(t, rec)
	if ui["sub"] != "alice" || ui["email"] != "alice@example.test" || ui["preferred_username"] != "alice" {
		t.Errorf("userinfo = %v", ui)
	}

	// 7. Refresh grant.
	rform := url.Values{}
	rform.Set("grant_type", "refresh_token")
	rform.Set("refresh_token", "refresh-1")
	rec = do(t, s, "POST", "/token", rform.Encode(), map[string]string{"Content-Type": "application/x-www-form-urlencoded"})
	if rec.Code != 200 {
		t.Fatalf("refresh: %d %s", rec.Code, rec.Body.String())
	}
	if !strings.HasPrefix(decodeJSON(t, rec)["access_token"].(string), "mcp_") {
		t.Errorf("refresh response = %s", rec.Body.String())
	}
	_ = cfg
}

func TestToolsCallHTTPShape(t *testing.T) {
	shell := findShell(t)
	if shell == "" {
		t.Skip("bash not available")
	}
	s, cfg := newTestServer(t, nil)
	rootTok := localToken(t, cfg, "alice", []string{"mcp-shell", "mcp-shell-root"}, nil)
	plainTok := localToken(t, cfg, "bob", []string{"mcp-shell"}, nil)
	dir := t.TempDir()

	rec := rpcCall(t, s, plainTok, map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": "list_files", "arguments": map[string]any{"path": dir}},
	})
	if rec.Code != 200 {
		t.Fatalf("status = %d", rec.Code)
	}
	doc := decodeJSON(t, rec)
	result := doc["result"].(map[string]any)
	if result["isError"] != false {
		t.Errorf("isError = %v", result["isError"])
	}
	content := result["content"].([]any)[0].(map[string]any)
	if content["type"] != "text" {
		t.Errorf("content type = %v", content["type"])
	}
	var payload struct {
		Path    string   `json:"path"`
		Entries []string `json:"entries"`
	}
	if err := json.Unmarshal([]byte(content["text"].(string)), &payload); err != nil || payload.Path != dir {
		t.Errorf("list text = %v (%v)", content["text"], err)
	}

	// run_shell without root policy.
	rec = rpcCall(t, s, plainTok, map[string]any{
		"jsonrpc": "2.0", "id": 2, "method": "tools/call",
		"params": map[string]any{"name": "run_shell", "arguments": map[string]any{"command": "echo hi"}},
	})
	result = decodeJSON(t, rec)["result"].(map[string]any)
	if result["isError"] != true || result["content"].([]any)[0].(map[string]any)["text"] != "root policy required" {
		t.Errorf("run_shell no root = %v", result)
	}

	// run_shell with root policy: result text is JSON without isError, and
	// the RPC result's isError is false.
	rec = rpcCall(t, s, rootTok, map[string]any{
		"jsonrpc": "2.0", "id": 3, "method": "tools/call",
		"params": map[string]any{"name": "run_shell", "arguments": map[string]any{"command": "echo hi"}},
	})
	result = decodeJSON(t, rec)["result"].(map[string]any)
	if result["isError"] != false {
		t.Errorf("run_shell isError = %v", result["isError"])
	}
	text := result["content"].([]any)[0].(map[string]any)["text"].(string)
	var cr map[string]any
	if err := json.Unmarshal([]byte(text), &cr); err != nil {
		t.Fatalf("run_shell text not JSON: %v (%q)", err, text)
	}
	if cr["exit_code"] != float64(0) || cr["timed_out"] != false || !strings.Contains(cr["output"].(string), "hi") {
		t.Errorf("run_shell result = %v", cr)
	}
	if _, has := cr["isError"]; has {
		t.Error("run_shell payload must not contain isError")
	}

	// Unknown tool.
	rec = rpcCall(t, s, plainTok, map[string]any{
		"jsonrpc": "2.0", "id": 4, "method": "tools/call",
		"params": map[string]any{"name": "nope", "arguments": map[string]any{}},
	})
	result = decodeJSON(t, rec)["result"].(map[string]any)
	if result["isError"] != true || result["content"].([]any)[0].(map[string]any)["text"] != "unknown tool: nope" {
		t.Errorf("unknown tool = %v", result)
	}

	// tools/call with missing params behaves as empty args (unknown tool).
	rec = rpcCall(t, s, plainTok, map[string]any{"jsonrpc": "2.0", "id": 5, "method": "tools/call"})
	result = decodeJSON(t, rec)["result"].(map[string]any)
	if result["isError"] != true {
		t.Errorf("missing params = %v", result)
	}
}

func TestHMACSignatureFormatMatchesPython(t *testing.T) {
	// Fixed vector: token signed with test-secret at a fixed timestamp must be
	// byte-identical to the Python implementation's output.
	cfg := config.Config{"public_base": "https://mcp.example", "local_jwt_secret": "test-secret"}
	now := time.Unix(1_700_000_000, 0)
	tok, err := oauth.Sign(cfg.Lookup, "alice", "alice@example.test", 3600, []string{"mcp-shell"}, []string{}, now)
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(tok, ".")
	header, _ := base64.RawURLEncoding.DecodeString(parts[0])
	if string(header) != `{"alg":"HS256","typ":"JWT"}` {
		t.Fatalf("header = %s", header)
	}
	payload, _ := base64.RawURLEncoding.DecodeString(parts[1])
	wantPayload := `{"iss":"https://mcp.example","aud":"https://mcp.example/mcp","sub":"alice","email":"alice@example.test","iat":1700000000,"exp":1700003600,"policies":["mcp-shell"],"groups":[]}`
	if string(payload) != wantPayload {
		t.Errorf("payload = %s, want %s", payload, wantPayload)
	}
	mac := hmac.New(sha256.New, []byte("test-secret"))
	mac.Write([]byte(parts[0] + "." + parts[1]))
	if parts[2] != base64.RawURLEncoding.EncodeToString(mac.Sum(nil)) {
		t.Error("signature mismatch")
	}
}
