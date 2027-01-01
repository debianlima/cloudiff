package oauth

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"cloudiff.local/agents/mcp-shell-go/internal/config"
	"cloudiff.local/agents/mcp-shell-go/internal/logging"
)

func b64urlTest(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

// fakeJWT builds a header.payload.signature token whose payload is claims.
func fakeJWT(claims map[string]any) string {
	payload, _ := json.Marshal(claims)
	return b64urlTest([]byte(`{"alg":"HS256","typ":"JWT"}`)) + "." + b64urlTest(payload) + ".sig"
}

type tokenFormRecord struct {
	form url.Values
}

type fakeIdP struct {
	server *httptest.Server
	mu     sync.Mutex

	discoveryFail   bool
	discoveryStatus int
	discoveryBody   map[string]any
	discoveryRaw    string
	userinfoURL     string

	tokenStatus   int
	tokenResponse map[string]any

	userinfoStatus   int
	userinfoResponse map[string]any
	userinfoRaw      string
	userinfoCalls    []string

	tokenForms []url.Values
}

func newFakeIdP(t *testing.T) *fakeIdP {
	t.Helper()
	f := &fakeIdP{}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		fail, status, body, raw, override := f.discoveryFail, f.discoveryStatus, f.discoveryBody, f.discoveryRaw, f.userinfoURL
		f.mu.Unlock()
		if fail {
			if status == 0 {
				status = 500
			}
			if raw != "" {
				w.WriteHeader(status)
				_, _ = w.Write([]byte(raw))
				return
			}
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"error":"discovery_fail"}`))
			return
		}
		base := f.server.URL
		doc := map[string]any{
			"issuer":                 base,
			"authorization_endpoint": base + "/authorize",
			"token_endpoint":         base + "/token",
			"userinfo_endpoint":      base + "/userinfo",
			"jwks_uri":               base + "/jwks",
		}
		if override != "" {
			doc["userinfo_endpoint"] = override
		}
		for k, v := range body {
			doc[k] = v
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(doc)
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		f.mu.Lock()
		f.tokenForms = append(f.tokenForms, r.PostForm)
		status, resp := f.tokenStatus, f.tokenResponse
		f.mu.Unlock()
		if status == 0 {
			status = 200
		}
		if resp == nil {
			idToken := fakeJWT(map[string]any{
				"sub": "alice", "email": "alice@example.test",
				"groups": []any{"admins"}, "aud": "mcp-public",
			})
			resp = map[string]any{
				"access_token":  "upstream-access",
				"token_type":    "Bearer",
				"expires_in":    600,
				"refresh_token": "fake-refresh",
				"id_token":      idToken,
			}
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(resp)
	})
	mux.HandleFunc("/userinfo", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.userinfoCalls = append(f.userinfoCalls, r.Header.Get("Authorization"))
		status, resp, raw := f.userinfoStatus, f.userinfoResponse, f.userinfoRaw
		f.mu.Unlock()
		if status == 0 {
			status = 200
		}
		if resp == nil {
			resp = map[string]any{"sub": "upstream-sub", "email": "up@example.test", "preferred_username": "up"}
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if raw != "" {
			_, _ = w.Write([]byte(raw))
			return
		}
		_ = json.NewEncoder(w).Encode(resp)
	})
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"keys":[]}`))
	})
	f.server = httptest.NewServer(mux)
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeIdP) lastTokenForm() url.Values {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.tokenForms) == 0 {
		return nil
	}
	return f.tokenForms[len(f.tokenForms)-1]
}

func (f *fakeIdP) setToken(status int, resp map[string]any) {
	f.mu.Lock()
	f.tokenStatus, f.tokenResponse = status, resp
	f.mu.Unlock()
}

func testConfig(idpURL string) config.Config {
	return config.Config{
		"public_base":      "https://mcp.example",
		"local_jwt_secret": "test-secret",
		"idp_issuer":       idpURL,
		"idp_client_id":    "mcp-public",
		"oauth_scopes":     []any{"openid", "profile", "email", "mcp", "offline_access"},
		"admin_group":      "admins",
		"root_users":       []any{"root@example.test"},
	}
}

func callHandle(t *testing.T, p *Provider, cfg config.Config, method, target string, body string, headers map[string]string) (*httptest.ResponseRecorder, bool) {
	t.Helper()
	var rdr io.Reader
	if body != "" {
		rdr = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, target, rdr)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	handled := p.Handle(rec, req, cfg.Lookup)
	return rec, handled
}

func decodeBody(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatalf("body not JSON: %v (%q)", err, rec.Body.String())
	}
	return doc
}

func TestMetadataEndpoints(t *testing.T) {
	idp := newFakeIdP(t)
	cfg := testConfig(idp.server.URL)
	p := New(logging.New(nil, nil))

	for _, path := range []string{"/.well-known/oauth-protected-resource", "/.well-known/oauth-protected-resource/mcp", "/.well-known/oauth-protected-resource/"} {
		rec, handled := callHandle(t, p, cfg, "GET", path, "", nil)
		if !handled || rec.Code != 200 {
			t.Fatalf("%s: handled=%v code=%d", path, handled, rec.Code)
		}
		doc := decodeBody(t, rec)
		if doc["resource"] != "https://mcp.example/mcp" {
			t.Errorf("%s resource = %v", path, doc["resource"])
		}
		servers, _ := doc["authorization_servers"].([]any)
		if len(servers) != 1 || servers[0] != "https://mcp.example" {
			t.Errorf("%s authorization_servers = %v", path, doc["authorization_servers"])
		}
		methods, _ := doc["bearer_methods_supported"].([]any)
		if len(methods) != 1 || methods[0] != "header" {
			t.Errorf("%s bearer_methods = %v", path, doc["bearer_methods_supported"])
		}
		scopes, _ := doc["scopes_supported"].([]any)
		if len(scopes) != 5 || scopes[3] != "mcp" {
			t.Errorf("%s scopes = %v", path, doc["scopes_supported"])
		}
	}

	for _, path := range []string{"/.well-known/oauth-authorization-server", "/.well-known/openid-configuration", "/.well-known/oauth-authorization-server/mcp"} {
		rec, handled := callHandle(t, p, cfg, "GET", path, "", nil)
		if !handled || rec.Code != 200 {
			t.Fatalf("%s: handled=%v code=%d", path, handled, rec.Code)
		}
		doc := decodeBody(t, rec)
		want := map[string]any{
			"issuer":                                "https://mcp.example",
			"authorization_endpoint":                "https://mcp.example/authorize",
			"token_endpoint":                        "https://mcp.example/token",
			"registration_endpoint":                 "https://mcp.example/register",
			"userinfo_endpoint":                     "https://mcp.example/userinfo",
			"jwks_uri":                              idp.server.URL + "/jwks",
			"code_challenge_methods_supported":      []any{"S256"},
			"token_endpoint_auth_methods_supported": []any{"none"},
			"response_types_supported":              []any{"code"},
			"grant_types_supported":                 []any{"authorization_code", "refresh_token"},
		}
		for k, v := range want {
			gotJSON, _ := json.Marshal(doc[k])
			wantJSON, _ := json.Marshal(v)
			if string(gotJSON) != string(wantJSON) {
				t.Errorf("%s %s = %s, want %s", path, k, gotJSON, wantJSON)
			}
		}
	}

	if rec, handled := callHandle(t, p, cfg, "GET", "/nope", "", nil); handled {
		t.Errorf("unknown GET handled: %d %s", rec.Code, rec.Body.String())
	}
	if rec, handled := callHandle(t, p, cfg, "POST", "/nope", "{}", nil); handled {
		t.Errorf("unknown POST handled: %d %s", rec.Code, rec.Body.String())
	}
	// HEAD is handled like GET in oauth_provider.handle.
	if rec, handled := callHandle(t, p, cfg, "HEAD", "/.well-known/oauth-protected-resource", "", nil); !handled || rec.Code != 200 {
		t.Errorf("HEAD handled=%v code=%d", handled, rec.Code)
	}
	// Without public_base the provider stays dormant.
	noBase := config.Config{"idp_issuer": idp.server.URL}
	if _, handled := callHandle(t, p, noBase, "GET", "/.well-known/oauth-protected-resource", "", nil); handled {
		t.Error("provider must not handle without public_base")
	}
	// Custom scopes.
	custom := testConfig(idp.server.URL)
	custom["oauth_scopes"] = []any{"a", "b"}
	rec, _ := callHandle(t, p, custom, "GET", "/.well-known/oauth-protected-resource", "", nil)
	if doc := decodeBody(t, rec); len(doc["scopes_supported"].([]any)) != 2 {
		t.Errorf("custom scopes = %v", doc["scopes_supported"])
	}
	// Discovery failure yields empty jwks_uri but metadata still served.
	idp.mu.Lock()
	idp.discoveryFail = true
	idp.mu.Unlock()
	rec, handled := callHandle(t, p, cfg, "GET", "/.well-known/oauth-authorization-server", "", nil)
	if !handled || rec.Code != 200 {
		t.Fatalf("metadata with failing discovery: handled=%v code=%d", handled, rec.Code)
	}
	if doc := decodeBody(t, rec); doc["jwks_uri"] != "" {
		t.Errorf("jwks_uri with failing discovery = %v", doc["jwks_uri"])
	}
}

func TestRegister(t *testing.T) {
	idp := newFakeIdP(t)
	cfg := testConfig(idp.server.URL)
	var oauthLog bytes.Buffer
	p := New(logging.New(nil, &oauthLog))

	rec, handled := callHandle(t, p, cfg, "POST", "/register",
		`{"redirect_uris":["https://chatgpt.com/cb"],"client_name":"Probe"}`, nil)
	if !handled || rec.Code != 201 {
		t.Fatalf("register: handled=%v code=%d body=%s", handled, rec.Code, rec.Body.String())
	}
	doc := decodeBody(t, rec)
	cid, _ := doc["client_id"].(string)
	if !strings.HasPrefix(cid, "dcr-") || len(cid) != 4+24 {
		t.Errorf("client_id = %q", cid)
	}
	if doc["client_name"] != "Probe" || doc["token_endpoint_auth_method"] != "none" {
		t.Errorf("register doc = %v", doc)
	}
	if doc["scope"] != "openid profile email mcp offline_access" {
		t.Errorf("scope = %v", doc["scope"])
	}
	if _, ok := doc["client_id_issued_at"].(float64); !ok {
		t.Errorf("issued_at = %v", doc["client_id_issued_at"])
	}
	if !strings.Contains(oauthLog.String(), `"event":"oauth_dcr"`) {
		t.Errorf("expected oauth_dcr log, got %s", oauthLog.String())
	}

	// Default client name.
	rec, _ = callHandle(t, p, cfg, "POST", "/register", `{"redirect_uris":["https://chatgpt.com/a"]}`, nil)
	if doc := decodeBody(t, rec); doc["client_name"] != "ChatGPT MCP" {
		t.Errorf("default client_name = %v", doc["client_name"])
	}

	errCases := []struct {
		name string
		body string
		want string
	}{
		{"invalid json", "{bad", "invalid_client_metadata"},
		{"non-object", "[]", "invalid_client_metadata"},
		{"empty body", "", "invalid_redirect_uri"},
		{"empty list", `{"redirect_uris":[]}`, "invalid_redirect_uri"},
		{"string redirect", `{"redirect_uris":"https://chatgpt.com/x"}`, "invalid_redirect_uri"},
	}
	for _, c := range errCases {
		rec, handled := callHandle(t, p, cfg, "POST", "/register", c.body, nil)
		if !handled || rec.Code != 400 {
			t.Errorf("%s: handled=%v code=%d", c.name, handled, rec.Code)
			continue
		}
		if doc := decodeBody(t, rec); doc["error"] != c.want {
			t.Errorf("%s: error = %v, want %s", c.name, doc["error"], c.want)
		}
	}
}

// registerClient creates a DCR client and returns its id.
func registerClient(t *testing.T, p *Provider, cfg config.Config, redirects ...string) string {
	t.Helper()
	payload, _ := json.Marshal(map[string]any{"redirect_uris": redirects})
	rec, handled := callHandle(t, p, cfg, "POST", "/register", string(payload), nil)
	if !handled || rec.Code != 201 {
		t.Fatalf("register failed: %d %s", rec.Code, rec.Body.String())
	}
	return decodeBody(t, rec)["client_id"].(string)
}

// startAuth runs /authorize for a registered client and returns the our_state
// parameter plus the location URL.
func startAuth(t *testing.T, p *Provider, cfg config.Config, clientID, redirectURI, state, challenge string) (string, *url.URL) {
	t.Helper()
	q := url.Values{}
	q.Set("client_id", clientID)
	q.Set("redirect_uri", redirectURI)
	q.Set("state", state)
	q.Set("code_challenge", challenge)
	q.Set("code_challenge_method", "S256")
	q.Set("scope", "openid mcp")
	rec, handled := callHandle(t, p, cfg, "GET", "/authorize?"+q.Encode(), "", nil)
	if !handled || rec.Code != 302 {
		t.Fatalf("authorize: handled=%v code=%d body=%s", handled, rec.Code, rec.Body.String())
	}
	loc, err := url.Parse(rec.Header().Get("Location"))
	if err != nil {
		t.Fatalf("location parse: %v", err)
	}
	return loc.Query().Get("state"), loc
}

// callback runs /auth/callback and returns the redirect query.
func callback(t *testing.T, p *Provider, cfg config.Config, code, ourState string) *httptest.ResponseRecorder {
	t.Helper()
	q := url.Values{}
	q.Set("code", code)
	q.Set("state", ourState)
	rec, handled := callHandle(t, p, cfg, "GET", "/auth/callback?"+q.Encode(), "", nil)
	if !handled {
		t.Fatal("callback not handled")
	}
	return rec
}

func TestAuthorizeFullFlow(t *testing.T) {
	idp := newFakeIdP(t)
	cfg := testConfig(idp.server.URL)
	var oauthLog bytes.Buffer
	p := New(logging.New(nil, &oauthLog))
	cid := registerClient(t, p, cfg, "https://chatgpt.com/cb")

	verifier := "my-client-verifier-0123456789abcdefghijklmnopqrstuvwxyz"
	challenge := PKCEChallenge(verifier)
	ourState, loc := startAuth(t, p, cfg, cid, "https://chatgpt.com/cb", "client-state-1", challenge)

	if loc.Scheme != "http" || loc.Path != "/authorize" || !strings.HasPrefix(loc.String(), idp.server.URL+"/authorize?") {
		t.Fatalf("authorize location = %s", loc)
	}
	q := loc.Query()
	if q.Get("response_type") != "code" || q.Get("client_id") != "mcp-public" {
		t.Errorf("authorize params = %v", q)
	}
	if q.Get("redirect_uri") != "https://mcp.example/auth/callback" {
		t.Errorf("idp redirect_uri = %q", q.Get("redirect_uri"))
	}
	if q.Get("scope") != "openid profile email mcp offline_access" {
		t.Errorf("scope = %q", q.Get("scope"))
	}
	if q.Get("code_challenge_method") != "S256" || len(q.Get("code_challenge")) != 43 {
		t.Errorf("pkce params = %v", q)
	}
	if len(ourState) != 32 || q.Get("state") != ourState {
		t.Errorf("state = %q", ourState)
	}
	if !strings.Contains(oauthLog.String(), `"event":"oauth_authorize"`) {
		t.Errorf("missing oauth_authorize log: %s", oauthLog.String())
	}

	// Pending record holds our PKCE verifier and the client's challenge.
	p.mu.Lock()
	pend := p.pending[ourState]
	p.mu.Unlock()
	if pend == nil {
		t.Fatal("pending record missing")
	}
	if PKCEChallenge(pend.Verifier) != q.Get("code_challenge") {
		t.Error("stored verifier does not match code_challenge")
	}
	if pend.ClientChallenge != challenge || pend.ClientState != "client-state-1" || pend.ClientID != cid {
		t.Errorf("pending = %+v", pend)
	}

	// Callback exchanges the IdP code using the stored verifier.
	rec := callback(t, p, cfg, "idp-code-1", ourState)
	if rec.Code != 302 {
		t.Fatalf("callback code=%d body=%s", rec.Code, rec.Body.String())
	}
	loc2, _ := url.Parse(rec.Header().Get("Location"))
	q2 := loc2.Query()
	if loc2.Scheme != "https" || loc2.Host != "chatgpt.com" || loc2.Path != "/cb" {
		t.Errorf("callback redirect = %s", loc2)
	}
	if q2.Get("state") != "client-state-1" || q2.Get("iss") != "https://mcp.example" || len(q2.Get("code")) != 43 {
		t.Errorf("callback params = %v", q2)
	}
	form := idp.lastTokenForm()
	if form.Get("grant_type") != "authorization_code" || form.Get("code") != "idp-code-1" ||
		form.Get("redirect_uri") != "https://mcp.example/auth/callback" ||
		form.Get("client_id") != "mcp-public" || form.Get("code_verifier") != pend.Verifier {
		t.Errorf("upstream token form = %v", form)
	}
	if !strings.Contains(oauthLog.String(), `"event":"oauth_callback_ok"`) {
		t.Errorf("missing oauth_callback_ok log: %s", oauthLog.String())
	}

	// Replaying the callback state fails.
	if rec := callback(t, p, cfg, "idp-code-1", ourState); rec.Code != 400 || decodeBody(t, rec)["error"] != "invalid_state" {
		t.Errorf("callback replay: code=%d body=%s", rec.Code, rec.Body.String())
	}

	// Token exchange with the client's PKCE verifier.
	ourCode := q2.Get("code")
	tokForm := url.Values{}
	tokForm.Set("grant_type", "authorization_code")
	tokForm.Set("code", ourCode)
	tokForm.Set("code_verifier", verifier)
	tokForm.Set("redirect_uri", "https://chatgpt.com/cb")
	rec, handled := callHandle(t, p, cfg, "POST", "/token", tokForm.Encode(),
		map[string]string{"Content-Type": "application/x-www-form-urlencoded"})
	if !handled || rec.Code != 200 {
		t.Fatalf("token: handled=%v code=%d body=%s", handled, rec.Code, rec.Body.String())
	}
	doc := decodeBody(t, rec)
	access, _ := doc["access_token"].(string)
	if !strings.HasPrefix(access, "mcp_") || len(access) != 47 {
		t.Errorf("access_token = %q", access)
	}
	if doc["token_type"] != "Bearer" || doc["expires_in"] != float64(3600) ||
		doc["scope"] != "openid mcp" || doc["refresh_token"] != "fake-refresh" {
		t.Errorf("token doc = %v", doc)
	}
	if !strings.Contains(oauthLog.String(), `"event":"oauth_token_ok"`) {
		t.Errorf("missing oauth_token_ok log: %s", oauthLog.String())
	}

	recInfo := p.LookupToken(access)
	if recInfo == nil {
		t.Fatal("LookupToken returned nil")
	}
	if recInfo["sub"] != "alice" || recInfo["email"] != "alice@example.test" {
		t.Errorf("token claims = %v", recInfo)
	}
	pol, _ := recInfo["policies"].([]string)
	if len(pol) != 2 || pol[0] != "mcp-shell" || pol[1] != "mcp-shell-root" {
		t.Errorf("policies = %v", recInfo["policies"])
	}
	groups, _ := recInfo["groups"].([]any)
	if len(groups) != 1 || groups[0] != "admins" {
		t.Errorf("groups = %v", recInfo["groups"])
	}

	// Code replay fails (consumed).
	rec, _ = callHandle(t, p, cfg, "POST", "/token", tokForm.Encode(),
		map[string]string{"Content-Type": "application/x-www-form-urlencoded"})
	if rec.Code != 400 || decodeBody(t, rec)["error"] != "invalid_grant" {
		t.Errorf("code replay: %d %s", rec.Code, rec.Body.String())
	}

	// Refresh token grant.
	refForm := url.Values{}
	refForm.Set("grant_type", "refresh_token")
	refForm.Set("refresh_token", "fake-refresh")
	rec, handled = callHandle(t, p, cfg, "POST", "/token", refForm.Encode(),
		map[string]string{"Content-Type": "application/x-www-form-urlencoded"})
	if !handled || rec.Code != 200 {
		t.Fatalf("refresh: handled=%v code=%d body=%s", handled, rec.Code, rec.Body.String())
	}
	refDoc := decodeBody(t, rec)
	newAccess, _ := refDoc["access_token"].(string)
	if !strings.HasPrefix(newAccess, "mcp_") || newAccess == access {
		t.Errorf("refresh access_token = %q", newAccess)
	}
	if refDoc["refresh_token"] != "fake-refresh" || refDoc["expires_in"] != float64(3600) {
		t.Errorf("refresh doc = %v", refDoc)
	}
	if _, hasScope := refDoc["scope"]; hasScope {
		t.Errorf("refresh response must not include scope: %v", refDoc)
	}
	if form := idp.lastTokenForm(); form.Get("grant_type") != "refresh_token" ||
		form.Get("refresh_token") != "fake-refresh" || form.Get("client_id") != "mcp-public" {
		t.Errorf("upstream refresh form = %v", form)
	}
	if info := p.LookupToken(newAccess); info == nil || info["sub"] != "alice" {
		t.Errorf("refreshed token lookup = %v", info)
	}
}

func TestRefreshWithoutIDTokenFallsBackToKnown(t *testing.T) {
	idp := newFakeIdP(t)
	cfg := testConfig(idp.server.URL)
	p := New(logging.New(nil, nil))
	cid := registerClient(t, p, cfg, "https://chatgpt.com/cb")
	verifier := "verifier-for-refresh-test-0123456789abcdefghijklmn"
	ourState, _ := startAuth(t, p, cfg, cid, "https://chatgpt.com/cb", "s", PKCEChallenge(verifier))
	rec := callback(t, p, cfg, "idp-code", ourState)
	ourCode := parseQuery(t, rec.Header().Get("Location")).Get("code")
	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", ourCode)
	form.Set("code_verifier", verifier)
	rec, _ = callHandle(t, p, cfg, "POST", "/token", form.Encode(), nil)
	if rec.Code != 200 {
		t.Fatalf("code exchange failed: %s", rec.Body.String())
	}

	// The IdP now returns a refresh response without id_token: policies and
	// identity come from the stored refresh record.
	idp.setToken(200, map[string]any{"access_token": "upstream-new", "expires_in": 600})
	refForm := url.Values{}
	refForm.Set("grant_type", "refresh_token")
	refForm.Set("refresh_token", "fake-refresh")
	rec, _ = callHandle(t, p, cfg, "POST", "/token", refForm.Encode(), nil)
	if rec.Code != 200 {
		t.Fatalf("refresh failed: %s", rec.Body.String())
	}
	doc := decodeBody(t, rec)
	if _, hasRefresh := doc["refresh_token"]; hasRefresh {
		t.Errorf("refresh response should omit upstream refresh_token: %v", doc)
	}
	info := p.LookupToken(doc["access_token"].(string))
	if info == nil || info["sub"] != "alice" || info["email"] != "alice@example.test" {
		t.Errorf("refreshed claims = %v", info)
	}
	pol, _ := info["policies"].([]string)
	if len(pol) != 2 {
		t.Errorf("policies = %v", info["policies"])
	}

	// Unknown refresh token + no id_token: defaults apply.
	unknown := url.Values{}
	unknown.Set("grant_type", "refresh_token")
	unknown.Set("refresh_token", "never-seen")
	rec, _ = callHandle(t, p, cfg, "POST", "/token", unknown.Encode(), nil)
	if rec.Code != 200 {
		t.Fatalf("unknown refresh failed: %s", rec.Body.String())
	}
	doc = decodeBody(t, rec)
	info = p.LookupToken(doc["access_token"].(string))
	if info == nil || info["sub"] != "mcp-user" {
		t.Errorf("unknown refresh claims = %v", info)
	}
	pol, _ = info["policies"].([]string)
	if len(pol) != 1 || pol[0] != "mcp-shell" {
		t.Errorf("unknown refresh policies = %v", info["policies"])
	}
}

func parseQuery(t *testing.T, location string) url.Values {
	t.Helper()
	u, err := url.Parse(location)
	if err != nil {
		t.Fatalf("bad location %q: %v", location, err)
	}
	return u.Query()
}

func TestAuthorizeValidation(t *testing.T) {
	idp := newFakeIdP(t)
	cfg := testConfig(idp.server.URL)
	p := New(logging.New(nil, nil))

	// Unknown client without chatgpt redirect.
	rec, handled := callHandle(t, p, cfg, "GET", "/authorize?client_id=x&redirect_uri="+url.QueryEscape("https://evil.example/cb"), "", nil)
	if !handled || rec.Code != 400 || decodeBody(t, rec)["error"] != "invalid_client" {
		t.Errorf("unknown client: handled=%v code=%d body=%s", handled, rec.Code, rec.Body.String())
	}
	// Unknown client with chatgpt.com redirect is accepted.
	rec, _ = callHandle(t, p, cfg, "GET", "/authorize?client_id=x&redirect_uri="+url.QueryEscape("https://chatgpt.com/cb")+"&state=s&code_challenge=c", "", nil)
	if rec.Code != 302 {
		t.Errorf("chatgpt redirect: code=%d body=%s", rec.Code, rec.Body.String())
	}
	// Registered client with a different redirect_uri.
	cid := registerClient(t, p, cfg, "https://chatgpt.com/cb")
	rec, _ = callHandle(t, p, cfg, "GET", "/authorize?client_id="+url.QueryEscape(cid)+"&redirect_uri="+url.QueryEscape("https://evil.example/cb"), "", nil)
	if rec.Code != 400 || decodeBody(t, rec)["detail"] != "redirect_uri" {
		t.Errorf("registered bad redirect: %d %s", rec.Code, rec.Body.String())
	}
}

func TestTokenAndCallbackErrors(t *testing.T) {
	idp := newFakeIdP(t)
	cfg := testConfig(idp.server.URL)
	p := New(logging.New(nil, nil))
	cid := registerClient(t, p, cfg, "https://chatgpt.com/cb")
	verifier := "verifier-errors-0123456789abcdefghijklmnopqrstuvwxyz"
	challenge := PKCEChallenge(verifier)

	newCode := func() (string, string) {
		ourState, _ := startAuth(t, p, cfg, cid, "https://chatgpt.com/cb", "st", challenge)
		rec := callback(t, p, cfg, "idp-code", ourState)
		if rec.Code != 302 {
			t.Fatalf("callback failed: %d %s", rec.Code, rec.Body.String())
		}
		return parseQuery(t, rec.Header().Get("Location")).Get("code"), ourState
	}

	// Unknown code.
	rec, _ := callHandle(t, p, cfg, "POST", "/token", "grant_type=authorization_code&code=nope", nil)
	if rec.Code != 400 || decodeBody(t, rec)["error"] != "invalid_grant" {
		t.Errorf("unknown code: %d %s", rec.Code, rec.Body.String())
	}

	// Wrong redirect_uri.
	code, _ := newCode()
	form := url.Values{"grant_type": {"authorization_code"}, "code": {code}, "code_verifier": {verifier}, "redirect_uri": {"https://evil.example/cb"}}
	rec, _ = callHandle(t, p, cfg, "POST", "/token", form.Encode(), nil)
	if rec.Code != 400 || decodeBody(t, rec)["detail"] != "redirect_uri" {
		t.Errorf("wrong redirect: %d %s", rec.Code, rec.Body.String())
	}

	// Wrong PKCE verifier.
	code, _ = newCode()
	form = url.Values{"grant_type": {"authorization_code"}, "code": {code}, "code_verifier": {"wrong"}, "redirect_uri": {"https://chatgpt.com/cb"}}
	rec, _ = callHandle(t, p, cfg, "POST", "/token", form.Encode(), nil)
	if rec.Code != 400 || decodeBody(t, rec)["detail"] != "pkce" {
		t.Errorf("wrong pkce: %d %s", rec.Code, rec.Body.String())
	}

	// Empty verifier fails PKCE too.
	code, _ = newCode()
	form = url.Values{"grant_type": {"authorization_code"}, "code": {code}}
	rec, _ = callHandle(t, p, cfg, "POST", "/token", form.Encode(), nil)
	if rec.Code != 400 || decodeBody(t, rec)["detail"] != "pkce" {
		t.Errorf("empty verifier: %d %s", rec.Code, rec.Body.String())
	}

	// Callback error parameter.
	rec, handled := callHandle(t, p, cfg, "GET", "/auth/callback?error=access_denied&error_description="+strings.Repeat("x", 250), "", nil)
	if !handled || rec.Code != 400 {
		t.Errorf("callback error: handled=%v code=%d", handled, rec.Code)
	}
	doc := decodeBody(t, rec)
	if doc["error"] != "access_denied" || len(doc["detail"].(string)) != 180 {
		t.Errorf("callback error doc = %v", doc)
	}

	// Callback with an unknown state.
	rec, _ = callHandle(t, p, cfg, "GET", "/auth/callback?code=c&state=unknown", "", nil)
	if rec.Code != 400 || decodeBody(t, rec)["error"] != "invalid_state" {
		t.Errorf("bad state: %d %s", rec.Code, rec.Body.String())
	}

	// Upstream token endpoint refuses the code.
	idp.setToken(400, map[string]any{"error": "invalid_grant"})
	ourState, _ := startAuth(t, p, cfg, cid, "https://chatgpt.com/cb", "st", challenge)
	rec = callback(t, p, cfg, "idp-code-bad", ourState)
	if rec.Code != 400 || decodeBody(t, rec)["error"] != "upstream_token_failed" {
		t.Errorf("upstream callback fail: %d %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(decodeBody(t, rec)["detail"].(string), "invalid_grant") {
		t.Errorf("upstream detail = %v", decodeBody(t, rec)["detail"])
	}

	// Refresh rejected by upstream (still configured to 400).
	refForm := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {"bad-refresh"}}
	rec, _ = callHandle(t, p, cfg, "POST", "/token", refForm.Encode(), nil)
	if rec.Code != 400 || decodeBody(t, rec)["error"] != "invalid_grant" {
		t.Errorf("upstream refresh fail: %d %s", rec.Code, rec.Body.String())
	}
	idp.setToken(200, nil)

	// Discovery failure in /token and /authorize -> 502 (Go; Python crashed).
	idp.mu.Lock()
	idp.discoveryFail = true
	idp.mu.Unlock()
	rec, _ = callHandle(t, p, cfg, "POST", "/token", "grant_type=refresh_token&refresh_token=x", nil)
	if rec.Code != 502 || decodeBody(t, rec)["error"] != "idp_discovery_failed" {
		t.Errorf("token discovery fail: %d %s", rec.Code, rec.Body.String())
	}
	rec, _ = callHandle(t, p, cfg, "GET", "/authorize?client_id=x&redirect_uri="+url.QueryEscape("https://chatgpt.com/cb"), "", nil)
	if rec.Code != 502 || decodeBody(t, rec)["error"] != "idp_discovery_failed" {
		t.Errorf("authorize discovery fail: %d %s", rec.Code, rec.Body.String())
	}
}

func TestUnknownGrantTriesDiscoveryAndFailsLikeCodeFlow(t *testing.T) {
	idp := newFakeIdP(t)
	cfg := testConfig(idp.server.URL)
	p := New(logging.New(nil, nil))
	rec, _ := callHandle(t, p, cfg, "POST", "/token", "grant_type=client_credentials", nil)
	if rec.Code != 400 || decodeBody(t, rec)["error"] != "invalid_grant" {
		t.Errorf("unknown grant: %d %s", rec.Code, rec.Body.String())
	}
}

func TestCallbackQueryRedirectAppend(t *testing.T) {
	idp := newFakeIdP(t)
	cfg := testConfig(idp.server.URL)
	p := New(logging.New(nil, nil))
	cid := registerClient(t, p, cfg, "https://chatgpt.com/cb?existing=1")
	verifier := "verifier-query-0123456789abcdefghijklmnopqrstuvwxyz"
	ourState, _ := startAuth(t, p, cfg, cid, "https://chatgpt.com/cb?existing=1", "s1", PKCEChallenge(verifier))
	rec := callback(t, p, cfg, "idp-code", ourState)
	loc := rec.Header().Get("Location")
	if !strings.HasPrefix(loc, "https://chatgpt.com/cb?existing=1&code=") {
		t.Errorf("location = %s", loc)
	}
}

func TestUserinfo(t *testing.T) {
	idp := newFakeIdP(t)
	cfg := testConfig(idp.server.URL)
	p := New(logging.New(nil, nil))
	now := time.Unix(1_800_000_000, 0)
	p.SetNow(func() time.Time { return now })

	// Local JWT path.
	tok, err := Sign(cfg.Lookup, "alice", "alice@example.test", 3600, []string{"mcp-shell"}, nil, now)
	if err != nil {
		t.Fatal(err)
	}
	rec, handled := callHandle(t, p, cfg, "GET", "/userinfo", "", map[string]string{"Authorization": "Bearer " + tok})
	if !handled || rec.Code != 200 {
		t.Fatalf("userinfo local: handled=%v code=%d body=%s", handled, rec.Code, rec.Body.String())
	}
	doc := decodeBody(t, rec)
	if doc["sub"] != "alice" || doc["email"] != "alice@example.test" || doc["preferred_username"] != "alice" {
		t.Errorf("userinfo local doc = %v", doc)
	}

	// Expired local JWT is forwarded upstream (same as Python).
	expired, _ := Sign(cfg.Lookup, "alice", "alice@example.test", -10, nil, nil, now)
	rec, _ = callHandle(t, p, cfg, "GET", "/userinfo", "", map[string]string{"Authorization": "Bearer " + expired})
	if rec.Code != 200 {
		t.Errorf("expired local should forward upstream: %d %s", rec.Code, rec.Body.String())
	}
	if doc := decodeBody(t, rec); doc["sub"] != "upstream-sub" {
		t.Errorf("forwarded userinfo = %v", doc)
	}

	// Upstream 401.
	idp.mu.Lock()
	idp.userinfoStatus = 401
	idp.mu.Unlock()
	rec, _ = callHandle(t, p, cfg, "GET", "/userinfo", "", map[string]string{"Authorization": "Bearer nope"})
	if rec.Code != 401 || decodeBody(t, rec)["error"] != "userinfo_failed" {
		t.Errorf("upstream 401: %d %s", rec.Code, rec.Body.String())
	}
	idp.mu.Lock()
	idp.userinfoStatus = 0
	idp.mu.Unlock()

	// No bearer at all -> 401 invalid_token.
	rec, _ = callHandle(t, p, cfg, "GET", "/userinfo", "", nil)
	if rec.Code != 401 || decodeBody(t, rec)["error"] != "invalid_token" {
		t.Errorf("no bearer: %d %s", rec.Code, rec.Body.String())
	}

	// Upstream unreachable -> 502.
	idp.mu.Lock()
	idp.userinfoURL = "http://127.0.0.1:1/userinfo"
	idp.mu.Unlock()
	rec, _ = callHandle(t, p, cfg, "GET", "/userinfo", "", map[string]string{"Authorization": "Bearer downstream"})
	if rec.Code != 502 || decodeBody(t, rec)["error"] != "userinfo_unreachable" {
		t.Errorf("unreachable userinfo: %d %s", rec.Code, rec.Body.String())
	}
	idp.mu.Lock()
	idp.userinfoURL = ""
	// Upstream 200 with invalid JSON -> 502.
	idp.userinfoRaw = "not-json"
	idp.mu.Unlock()
	rec, _ = callHandle(t, p, cfg, "GET", "/userinfo", "", map[string]string{"Authorization": "Bearer downstream"})
	if rec.Code != 502 || decodeBody(t, rec)["error"] != "userinfo_unreachable" {
		t.Errorf("invalid userinfo body: %d %s", rec.Code, rec.Body.String())
	}
	idp.mu.Lock()
	idp.userinfoRaw = ""
	idp.discoveryFail = true
	idp.mu.Unlock()
	rec, _ = callHandle(t, p, cfg, "GET", "/userinfo", "", map[string]string{"Authorization": "Bearer downstream"})
	if rec.Code != 401 || decodeBody(t, rec)["error"] != "invalid_token" {
		t.Errorf("discovery fail userinfo: %d %s", rec.Code, rec.Body.String())
	}
}

func TestOpaqueTokenLookupAndExpiry(t *testing.T) {
	p := New(logging.New(nil, nil))
	now := time.Unix(1000, 0)
	p.SetNow(func() time.Time { return now })
	p.mu.Lock()
	p.tokens["mcp_x"] = &tokenRec{Sub: "alice", Email: "a@x", Policies: []string{"mcp-shell"}, Groups: []any{"g"}, Exp: 1000 + 3600}
	p.mu.Unlock()
	if info := p.LookupToken("mcp_x"); info == nil || info["sub"] != "alice" {
		t.Fatalf("lookup = %v", info)
	}
	if info := p.LookupToken("missing"); info != nil {
		t.Errorf("missing token = %v", info)
	}
	now = now.Add(3601 * time.Second)
	if info := p.LookupToken("mcp_x"); info != nil {
		t.Errorf("expired token should be nil, got %v", info)
	}
	if _, still := p.tokens["mcp_x"]; still {
		t.Error("expired token should be evicted")
	}
}

func TestPoliciesFor(t *testing.T) {
	cfg := testConfig("http://idp")
	cases := []struct {
		name   string
		claims map[string]any
		want   []string
	}{
		{"admin group", map[string]any{"sub": "alice", "groups": []any{"admins"}}, []string{"mcp-shell", "mcp-shell-root"}},
		{"group as string", map[string]any{"sub": "alice", "groups": "admins"}, []string{"mcp-shell", "mcp-shell-root"}},
		{"root user email", map[string]any{"sub": "x", "email": "root@example.test"}, []string{"mcp-shell", "mcp-shell-root"}},
		{"root user preferred_username", map[string]any{"preferred_username": "root@example.test"}, []string{"mcp-shell", "mcp-shell-root"}},
		{"root user case mismatch", map[string]any{"email": "ROOT@example.test"}, []string{"mcp-shell"}},
		{"plain user", map[string]any{"sub": "bob", "groups": []any{"users"}}, []string{"mcp-shell"}},
		{"no claims", map[string]any{}, []string{"mcp-shell"}},
	}
	for _, c := range cases {
		got := PoliciesFor(cfg.Lookup, c.claims)
		if len(got) != len(c.want) || got[0] != c.want[0] || (len(got) > 1 && got[1] != c.want[1]) {
			t.Errorf("%s: PoliciesFor = %v, want %v", c.name, got, c.want)
		}
	}
	custom := testConfig("http://idp")
	custom["groups_claim"] = "roles"
	got := PoliciesFor(custom.Lookup, map[string]any{"groups": []any{"admins"}, "roles": []any{"admins"}})
	if len(got) != 2 {
		t.Errorf("custom groups_claim = %v", got)
	}
	none := testConfig("http://idp")
	none["admin_group"] = ""
	none["root_users"] = []any{}
	if got := PoliciesFor(none.Lookup, map[string]any{"groups": []any{"admins"}}); len(got) != 1 {
		t.Errorf("no admin config = %v", got)
	}
}

func TestJWTSignAndVerify(t *testing.T) {
	cfg := testConfig("http://idp")
	now := time.Unix(1_700_000_000, 0)
	tok, err := Sign(cfg.Lookup, "alice", "alice@example.test", 600, nil, nil, now)
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		t.Fatalf("token parts = %d", len(parts))
	}
	header, _ := base64.RawURLEncoding.DecodeString(parts[0])
	if string(header) != `{"alg":"HS256","typ":"JWT"}` {
		t.Errorf("header = %s", header)
	}
	claims := DecodeJWTPayload(parts[1])
	if claims["iss"] != "https://mcp.example" || claims["aud"] != "https://mcp.example/mcp" ||
		claims["sub"] != "alice" || claims["email"] != "alice@example.test" {
		t.Errorf("claims = %v", claims)
	}
	if claims["exp"].(float64) != float64(now.Unix()+600) || claims["iat"].(float64) != float64(now.Unix()) {
		t.Errorf("iat/exp = %v/%v", claims["iat"], claims["exp"])
	}
	if pol, _ := claims["policies"].([]any); len(pol) != 1 || pol[0] != "mcp-shell" {
		t.Errorf("default policies = %v", claims["policies"])
	}
	if groups, ok := claims["groups"].([]any); !ok || len(groups) != 0 {
		t.Errorf("groups should be [], got %v", claims["groups"])
	}
	// Verify signature manually.
	mac := hmac.New(sha256.New, []byte("test-secret"))
	mac.Write([]byte(parts[0] + "." + parts[1]))
	if want := base64.RawURLEncoding.EncodeToString(mac.Sum(nil)); want != parts[2] {
		t.Errorf("signature = %s, want %s", parts[2], want)
	}

	if got := VerifyLocal(cfg.Lookup, tok, now); got == nil || got["sub"] != "alice" {
		t.Errorf("VerifyLocal valid = %v", got)
	}
	if got := VerifyLocal(cfg.Lookup, tok, now.Add(601*time.Second)); got != nil {
		t.Errorf("expired VerifyLocal = %v", got)
	}
	if got := VerifyLocal(cfg.Lookup, tok+"x", now); got != nil {
		t.Errorf("tampered VerifyLocal = %v", got)
	}
	other := testConfig("http://idp")
	other["local_jwt_secret"] = "other"
	if got := VerifyLocal(other.Lookup, tok, now); got != nil {
		t.Errorf("wrong secret VerifyLocal = %v", got)
	}
	noSecret := config.Config{}
	if got := VerifyLocal(noSecret.Lookup, tok, now); got != nil {
		t.Errorf("missing secret VerifyLocal = %v", got)
	}
	// VerifyLocal does not check aud (server does).
	wrongAud, _ := Sign(func(k string) any {
		if k == "public_base" {
			return "https://other.example"
		}
		return cfg.Lookup(k)
	}, "alice", nil, 600, nil, nil, now)
	if got := VerifyLocal(cfg.Lookup, wrongAud, now); got == nil {
		t.Error("VerifyLocal must not enforce aud")
	}
	if _, err := Sign(noSecret.Lookup, "a", nil, 1, nil, nil, now); err == nil {
		t.Error("Sign without secret should error")
	}
}

func TestPKCEAndHelpers(t *testing.T) {
	// RFC 7636 appendix B vector.
	verifier := "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
	if got := PKCEChallenge(verifier); got != "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM" {
		t.Errorf("PKCEChallenge = %s", got)
	}
	v, c, err := pkce(randReader)
	if err != nil {
		t.Fatal(err)
	}
	if len(v) != 64 || len(c) != 43 || PKCEChallenge(v) != c {
		t.Errorf("pkce() = %q %q", v, c)
	}
	state, err := newTokenURLSafe(randReader, 24)
	if err != nil || len(state) != 32 {
		t.Errorf("token_urlsafe(24) = %q len=%d err=%v", state, len(state), err)
	}
	hexTok, err := newTokenHex(randReader, 12)
	if err != nil || len(hexTok) != 24 {
		t.Errorf("token_hex(12) = %q err=%v", hexTok, err)
	}
}

func TestClaimsFromIDToken(t *testing.T) {
	tok := fakeJWT(map[string]any{"sub": "alice", "groups": []any{"admins"}})
	claims := ClaimsFromIDToken(tok)
	if claims["sub"] != "alice" {
		t.Errorf("claims = %v", claims)
	}
	for _, bad := range []string{"", "a.b", "a.b.c.d", "a.!!!.c", "a." + b64urlTest([]byte(`[1,2]`)) + ".c"} {
		if got := ClaimsFromIDToken(bad); len(got) != 0 {
			t.Errorf("ClaimsFromIDToken(%q) = %v, want empty", bad, got)
		}
	}
	if DecodeJWTPayload("!!!") != nil {
		t.Error("DecodeJWTPayload invalid should be nil")
	}
}
