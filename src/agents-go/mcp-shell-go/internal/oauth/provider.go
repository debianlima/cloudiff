// Package oauth is a Go port of oauth_provider.py: an embedded OAuth 2.1
// authorization server for ChatGPT web clients (RFC 9728 metadata, RFC 8414
// discovery, RFC 7591 dynamic client registration, authorization code + PKCE
// proxied to the Authentik IdP, refresh tokens and opaque access tokens).
package oauth

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"cloudiff.local/agents/mcp-shell-go/internal/httpx"
	"cloudiff.local/agents/mcp-shell-go/internal/logging"
	"cloudiff.local/agents/mcp-shell-go/internal/pyutil"
)

const (
	// TTL mirrors oauth_provider.TTL (seconds) stored on pending/code records.
	TTL = 600
	// TokenTTL is the lifetime of opaque access tokens (seconds).
	TokenTTL = 3600
)

type clientRec struct {
	RedirectURIs []any
	Created      float64
}

type pendingRec struct {
	ClientID        string
	RedirectURI     string
	ClientState     string
	ClientChallenge string
	Verifier        string
	Scope           string
	Exp             float64
}

type codeRec struct {
	ClientID     string
	RedirectURI  string
	Challenge    string
	Scope        string
	AccessToken  string
	IDToken      string
	RefreshToken string
	ExpiresIn    any
	Exp          float64
}

type tokenRec struct {
	Sub      string
	Email    any
	Policies []string
	Groups   []any
	Exp      float64
}

func (t *tokenRec) toMap() map[string]any {
	groups := t.Groups
	if groups == nil {
		groups = []any{}
	}
	return map[string]any{
		"sub":      t.Sub,
		"email":    t.Email,
		"policies": t.Policies,
		"groups":   groups,
		"exp":      t.Exp,
	}
}

type refreshRec struct {
	Sub      string
	Email    any
	Policies []string
	Groups   []any
}

// Provider holds the in-memory OAuth state. It is safe for concurrent use.
type Provider struct {
	mu      sync.Mutex
	clients map[string]*clientRec
	pending map[string]*pendingRec
	codes   map[string]*codeRec
	tokens  map[string]*tokenRec
	refresh map[string]*refreshRec
	log     *logging.Logger
	http    *http.Client
	now     func() time.Time
	rand    io.Reader
}

// New builds an empty provider.
func New(log *logging.Logger) *Provider {
	return &Provider{
		clients: map[string]*clientRec{},
		pending: map[string]*pendingRec{},
		codes:   map[string]*codeRec{},
		tokens:  map[string]*tokenRec{},
		refresh: map[string]*refreshRec{},
		log:     log,
		http:    &http.Client{},
		now:     time.Now,
		rand:    rand.Reader,
	}
}

// SetNow overrides the clock (tests).
func (p *Provider) SetNow(fn func() time.Time) { p.now = fn }

// SetRand overrides the random source (tests).
func (p *Provider) SetRand(r io.Reader) { p.rand = r }

func (p *Provider) nowFloat() float64 {
	return float64(p.now().UnixNano()) / 1e9
}

// ---------------------------------------------------------------------------
// Wire types (field order matches the Python dicts)

type protectedResourceResp struct {
	Resource               string   `json:"resource"`
	AuthorizationServers   []string `json:"authorization_servers"`
	ScopesSupported        []string `json:"scopes_supported"`
	BearerMethodsSupported []string `json:"bearer_methods_supported"`
}

type authorizationServerResp struct {
	Issuer                            string   `json:"issuer"`
	AuthorizationEndpoint             string   `json:"authorization_endpoint"`
	TokenEndpoint                     string   `json:"token_endpoint"`
	RegistrationEndpoint              string   `json:"registration_endpoint"`
	ResponseTypesSupported            []string `json:"response_types_supported"`
	GrantTypesSupported               []string `json:"grant_types_supported"`
	CodeChallengeMethodsSupported     []string `json:"code_challenge_methods_supported"`
	TokenEndpointAuthMethodsSupported []string `json:"token_endpoint_auth_methods_supported"`
	UserinfoEndpoint                  string   `json:"userinfo_endpoint"`
	JWKSURI                           string   `json:"jwks_uri"`
	ScopesSupported                   []string `json:"scopes_supported"`
}

type registerResp struct {
	ClientID                string   `json:"client_id"`
	ClientIDIssuedAt        int64    `json:"client_id_issued_at"`
	ClientName              string   `json:"client_name"`
	RedirectURIs            []any    `json:"redirect_uris"`
	GrantTypes              []string `json:"grant_types"`
	ResponseTypes           []string `json:"response_types"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
	Scope                   string   `json:"scope"`
}

type tokenResp struct {
	AccessToken  string `json:"access_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int    `json:"expires_in"`
	Scope        string `json:"scope,omitempty"`
	RefreshToken string `json:"refresh_token,omitempty"`
}

type userinfoResp struct {
	Sub               any `json:"sub"`
	Email             any `json:"email"`
	PreferredUsername any `json:"preferred_username"`
}

// ---------------------------------------------------------------------------
// Routing

// Handle serves the OAuth routes. It returns true when the request was handled
// here (mirrors oauth_provider.handle).
func (p *Provider) Handle(w http.ResponseWriter, r *http.Request, cfg ConfigFunc) bool {
	base := baseOf(cfg)
	if base == "" {
		return false
	}
	path := strings.TrimRight(r.URL.Path, "/")
	if path == "" {
		path = "/"
	}

	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		switch path {
		case "/.well-known/oauth-protected-resource",
			"/.well-known/oauth-protected-resource/mcp":
			httpx.WriteJSON(w, 200, protectedResourceResp{
				Resource:               base + "/mcp",
				AuthorizationServers:   []string{base},
				ScopesSupported:        scopes(cfg),
				BearerMethodsSupported: []string{"header"},
			}, nil)
			return true
		case "/.well-known/oauth-authorization-server",
			"/.well-known/openid-configuration",
			"/.well-known/oauth-authorization-server/mcp":
			var jwks string
			if doc, err := p.discovery(cfg); err == nil {
				jwks = pyutil.String(orEmpty(doc["jwks_uri"]))
			}
			httpx.WriteJSON(w, 200, authorizationServerResp{
				Issuer:                            base,
				AuthorizationEndpoint:             base + "/authorize",
				TokenEndpoint:                     base + "/token",
				RegistrationEndpoint:              base + "/register",
				ResponseTypesSupported:            []string{"code"},
				GrantTypesSupported:               []string{"authorization_code", "refresh_token"},
				CodeChallengeMethodsSupported:     []string{"S256"},
				TokenEndpointAuthMethodsSupported: []string{"none"},
				UserinfoEndpoint:                  base + "/userinfo",
				JWKSURI:                           jwks,
				ScopesSupported:                   scopes(cfg),
			}, nil)
			return true
		case "/userinfo":
			p.handleUserinfo(w, r, cfg)
			return true
		case "/authorize":
			p.handleAuthorize(w, r, cfg)
			return true
		case "/auth/callback":
			p.handleCallback(w, r, cfg)
			return true
		}
		return false
	}

	if r.Method == http.MethodPost {
		switch path {
		case "/register":
			p.handleRegister(w, r, cfg)
			return true
		case "/token":
			p.handleToken(w, r, cfg)
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// Upstream helpers

// encodePairs reproduces urllib.parse.urlencode over an ordered list.
func encodePairs(pairs [][2]string) string {
	parts := make([]string, len(pairs))
	for i, kv := range pairs {
		parts[i] = url.QueryEscape(kv[0]) + "=" + url.QueryEscape(kv[1])
	}
	return strings.Join(parts, "&")
}

func redirectTo(w http.ResponseWriter, location string) {
	w.Header().Set("Location", location)
	w.Header().Set("Content-Length", "0")
	w.WriteHeader(http.StatusFound)
}

// httpJSON mirrors oauth_provider._http: it returns (status, decoded object).
// Network/decoding failures return (0, {"error": ...}).
func (p *Provider) httpJSON(method, target string, body []byte, contentType string, timeout time.Duration) (int, map[string]any) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	var reader io.Reader
	if body != nil {
		reader = strings.NewReader(string(body))
	}
	req, err := http.NewRequestWithContext(ctx, method, target, reader)
	if err != nil {
		return 0, map[string]any{"error": pyutil.Trunc(err.Error(), 200)}
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := p.http.Do(req)
	if err != nil {
		return 0, map[string]any{"error": pyutil.Trunc(err.Error(), 200)}
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0, map[string]any{"error": pyutil.Trunc(err.Error(), 200)}
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		if len(strings.TrimSpace(string(raw))) == 0 {
			return resp.StatusCode, map[string]any{}
		}
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			return 0, map[string]any{"error": pyutil.Trunc(err.Error(), 200)}
		}
		if doc == nil {
			doc = map[string]any{}
		}
		return resp.StatusCode, doc
	}
	var parsed map[string]any
	if err := json.Unmarshal(raw, &parsed); err == nil && parsed != nil {
		return resp.StatusCode, parsed
	}
	return resp.StatusCode, map[string]any{"raw": pyutil.Trunc(string(raw), 300)}
}

// discovery mirrors _discovery: GET {issuer}/.well-known/openid-configuration
// and require status 200 with an authorization_endpoint.
func (p *Provider) discovery(cfg ConfigFunc) (map[string]any, error) {
	issuer := strings.TrimRight(cfgStr(cfg, "idp_issuer"), "/")
	status, doc := p.httpJSON(http.MethodGet, issuer+"/.well-known/openid-configuration", nil, "", 15*time.Second)
	if status != 200 || !pyutil.Truthy(doc["authorization_endpoint"]) {
		return nil, fmt.Errorf("idp_discovery_failed http=%d", status)
	}
	return doc, nil
}

func (p *Provider) jwksURI(cfg ConfigFunc) string {
	doc, err := p.discovery(cfg)
	if err != nil {
		return ""
	}
	return pyutil.String(orEmpty(doc["jwks_uri"]))
}

func groupsClaimName(cfg ConfigFunc) string {
	if v := cfg("groups_claim"); pyutil.Truthy(v) {
		return pyutil.String(v)
	}
	return "groups"
}

// ---------------------------------------------------------------------------
// /authorize

func containsAny(list []any, s string) bool {
	for _, e := range list {
		if es, ok := e.(string); ok && es == s {
			return true
		}
		if pyutil.String(e) == s {
			return true
		}
	}
	return false
}

func (p *Provider) handleAuthorize(w http.ResponseWriter, r *http.Request, cfg ConfigFunc) {
	q := r.URL.Query()
	clientID := q.Get("client_id")
	redirectURI := q.Get("redirect_uri")
	state := q.Get("state")
	challenge := q.Get("code_challenge")
	scope := q.Get("scope")

	p.mu.Lock()
	client := p.clients[clientID]
	p.mu.Unlock()
	if client != nil {
		if !containsAny(client.RedirectURIs, redirectURI) {
			httpx.WriteJSON(w, 400, map[string]any{"error": "invalid_request", "detail": "redirect_uri"}, nil)
			return
		}
	} else if !strings.HasPrefix(redirectURI, "https://chatgpt.com/") {
		httpx.WriteJSON(w, 400, map[string]any{"error": "invalid_client"}, nil)
		return
	}

	verifier, ourChallenge, err := pkce(p.rand)
	if err != nil {
		httpx.WriteJSON(w, 500, map[string]any{"error": "server_error"}, nil)
		return
	}
	ourState, err := newTokenURLSafe(p.rand, 24)
	if err != nil {
		httpx.WriteJSON(w, 500, map[string]any{"error": "server_error"}, nil)
		return
	}
	p.mu.Lock()
	p.pending[ourState] = &pendingRec{
		ClientID:        clientID,
		RedirectURI:     redirectURI,
		ClientState:     state,
		ClientChallenge: challenge,
		Verifier:        verifier,
		Scope:           scope,
		Exp:             p.nowFloat() + TTL,
	}
	p.mu.Unlock()

	doc, err := p.discovery(cfg)
	if err != nil {
		httpx.WriteJSON(w, 502, map[string]any{"error": "idp_discovery_failed", "detail": err.Error()}, nil)
		return
	}
	params := encodePairs([][2]string{
		{"response_type", "code"},
		{"client_id", cfgStr(cfg, "idp_client_id")},
		{"redirect_uri", baseOf(cfg) + "/auth/callback"},
		{"scope", scopesJoined(cfg)},
		{"state", ourState},
		{"code_challenge", ourChallenge},
		{"code_challenge_method", "S256"},
	})
	p.log.OAuth("oauth_authorize", map[string]any{"client_id": clientID})
	redirectTo(w, pyutil.String(doc["authorization_endpoint"])+"?"+params)
}

// ---------------------------------------------------------------------------
// /auth/callback

func (p *Provider) handleCallback(w http.ResponseWriter, r *http.Request, cfg ConfigFunc) {
	q := r.URL.Query()
	code := q.Get("code")
	ourState := q.Get("state")
	if errParam := q.Get("error"); errParam != "" {
		errShort := pyutil.Trunc(errParam, 80)
		p.log.OAuth("oauth_idp_error", map[string]any{"error": errShort})
		httpx.WriteJSON(w, 400, map[string]any{
			"error":  errShort,
			"detail": pyutil.Trunc(q.Get("error_description"), 180),
		}, nil)
		return
	}
	p.mu.Lock()
	pend := p.pending[ourState]
	delete(p.pending, ourState)
	p.mu.Unlock()
	if pend == nil {
		httpx.WriteJSON(w, 400, map[string]any{"error": "invalid_state"}, nil)
		return
	}

	doc, err := p.discovery(cfg)
	if err != nil {
		httpx.WriteJSON(w, 502, map[string]any{"error": "idp_discovery_failed", "detail": err.Error()}, nil)
		return
	}
	form := encodePairs([][2]string{
		{"grant_type", "authorization_code"},
		{"code", code},
		{"redirect_uri", baseOf(cfg) + "/auth/callback"},
		{"client_id", cfgStr(cfg, "idp_client_id")},
		{"code_verifier", pend.Verifier},
	})
	status, tok := p.httpJSON(http.MethodPost, pyutil.String(doc["token_endpoint"]),
		[]byte(form), "application/x-www-form-urlencoded", 15*time.Second)
	if status != 200 || !pyutil.Truthy(tok["access_token"]) {
		detail := pyutil.Trunc(pyutil.String(tok), 180)
		p.log.OAuth("oauth_idp_token_fail", map[string]any{"http": status, "detail": detail})
		httpx.WriteJSON(w, 400, map[string]any{"error": "upstream_token_failed", "detail": detail}, nil)
		return
	}

	ourCode, err := newTokenURLSafe(p.rand, 32)
	if err != nil {
		httpx.WriteJSON(w, 500, map[string]any{"error": "server_error"}, nil)
		return
	}
	rec := &codeRec{
		ClientID:     pend.ClientID,
		RedirectURI:  pend.RedirectURI,
		Challenge:    pend.ClientChallenge,
		Scope:        pend.Scope,
		AccessToken:  pyutil.String(tok["access_token"]),
		RefreshToken: stringOrEmpty(tok["refresh_token"]),
		ExpiresIn:    tok["expires_in"],
		Exp:          p.nowFloat() + TTL,
	}
	if v, ok := tok["id_token"]; ok && v != nil {
		rec.IDToken = pyutil.String(v)
	}
	p.mu.Lock()
	p.codes[ourCode] = rec
	p.mu.Unlock()
	p.log.OAuth("oauth_callback_ok", map[string]any{"client_id": pend.ClientID})

	sep := "?"
	if strings.Contains(pend.RedirectURI, "?") {
		sep = "&"
	}
	location := pend.RedirectURI + sep + encodePairs([][2]string{
		{"code", ourCode},
		{"state", pend.ClientState},
		{"iss", baseOf(cfg)},
	})
	redirectTo(w, location)
}

func stringOrEmpty(v any) string {
	if !pyutil.Truthy(v) {
		return ""
	}
	return pyutil.String(v)
}

// ---------------------------------------------------------------------------
// /register (DCR, RFC 7591)

func (p *Provider) handleRegister(w http.ResponseWriter, r *http.Request, cfg ConfigFunc) {
	raw := httpx.ReadBody(r)
	meta := map[string]any{}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &meta); err != nil || meta == nil {
			httpx.WriteJSON(w, 400, map[string]any{"error": "invalid_client_metadata"}, nil)
			return
		}
	}
	var redirects []any
	switch x := meta["redirect_uris"].(type) {
	case []any:
		redirects = x
	case []string:
		redirects = make([]any, len(x))
		for i, s := range x {
			redirects[i] = s
		}
	}
	if len(redirects) == 0 {
		httpx.WriteJSON(w, 400, map[string]any{"error": "invalid_redirect_uri"}, nil)
		return
	}
	tok, err := newTokenHex(p.rand, 12)
	if err != nil {
		httpx.WriteJSON(w, 500, map[string]any{"error": "server_error"}, nil)
		return
	}
	cid := "dcr-" + tok
	p.mu.Lock()
	p.clients[cid] = &clientRec{RedirectURIs: redirects, Created: p.nowFloat()}
	p.mu.Unlock()
	p.log.OAuth("oauth_dcr", map[string]any{"client_id": cid, "redirects": redirects})

	clientName := "ChatGPT MCP"
	if v := meta["client_name"]; pyutil.Truthy(v) {
		clientName = pyutil.String(v)
	}
	httpx.WriteJSON(w, 201, registerResp{
		ClientID:                cid,
		ClientIDIssuedAt:        p.now().Unix(),
		ClientName:              clientName,
		RedirectURIs:            redirects,
		GrantTypes:              []string{"authorization_code", "refresh_token"},
		ResponseTypes:           []string{"code"},
		TokenEndpointAuthMethod: "none",
		Scope:                   scopesJoined(cfg),
	}, nil)
}

// ---------------------------------------------------------------------------
// /token

func (p *Provider) handleToken(w http.ResponseWriter, r *http.Request, cfg ConfigFunc) {
	raw := httpx.ReadBody(r)
	form, _ := url.ParseQuery(string(raw))
	grant := form.Get("grant_type")

	// Python calls _discovery(cfg) unconditionally before branching on grant.
	doc, err := p.discovery(cfg)
	if err != nil {
		httpx.WriteJSON(w, 502, map[string]any{"error": "idp_discovery_failed", "detail": err.Error()}, nil)
		return
	}
	if grant == "refresh_token" {
		p.handleRefresh(w, cfg, form, doc)
		return
	}
	p.handleAuthorizationCode(w, cfg, form, doc)
}

func (p *Provider) handleRefresh(w http.ResponseWriter, cfg ConfigFunc, form url.Values, doc map[string]any) {
	rt := form.Get("refresh_token")
	p.mu.Lock()
	known := p.refresh[rt]
	if known != nil {
		cp := *known
		known = &cp
	}
	p.mu.Unlock()

	body := encodePairs([][2]string{
		{"grant_type", "refresh_token"},
		{"refresh_token", rt},
		{"client_id", cfgStr(cfg, "idp_client_id")},
	})
	status, tok := p.httpJSON(http.MethodPost, pyutil.String(doc["token_endpoint"]),
		[]byte(body), "application/x-www-form-urlencoded", 15*time.Second)
	if status != 200 || !pyutil.Truthy(tok["access_token"]) {
		httpx.WriteJSON(w, 400, map[string]any{
			"error":  "invalid_grant",
			"detail": pyutil.Trunc(pyutil.String(tok), 180),
		}, nil)
		return
	}

	opaque, err := newTokenURLSafe(p.rand, 32)
	if err != nil {
		httpx.WriteJSON(w, 500, map[string]any{"error": "server_error"}, nil)
		return
	}
	opaque = "mcp_" + opaque

	rclaims := ClaimsFromIDToken(stringOrEmpty(tok["id_token"]))
	var (
		rpol    []string
		rgroups []any
		rsub    string
		remail  any
	)
	if len(rclaims) > 0 {
		rpol = PoliciesFor(cfg, rclaims)
		rgroups = claimGroups(rclaims, groupsClaimName(cfg))
		rsub = "mcp-user"
		if v := rclaims["sub"]; pyutil.Truthy(v) {
			rsub = pyutil.String(v)
		} else if known != nil && known.Sub != "" {
			rsub = known.Sub
		}
		remail = rclaims["email"]
		if !pyutil.Truthy(remail) && known != nil {
			remail = known.Email
		}
	} else {
		if known != nil && len(known.Policies) > 0 {
			rpol = known.Policies
		} else {
			rpol = []string{"mcp-shell"}
		}
		rgroups = []any{}
		if known != nil {
			if known.Groups != nil {
				rgroups = known.Groups
			}
			rsub = known.Sub
			remail = known.Email
		}
		if rsub == "" {
			rsub = "mcp-user"
		}
	}

	p.mu.Lock()
	p.tokens[opaque] = &tokenRec{
		Sub:      pyutil.String(rsub),
		Email:    remail,
		Policies: rpol,
		Groups:   rgroups,
		Exp:      p.nowFloat() + TokenTTL,
	}
	p.mu.Unlock()

	resp := tokenResp{AccessToken: opaque, TokenType: "Bearer", ExpiresIn: TokenTTL}
	if v := tok["refresh_token"]; pyutil.Truthy(v) {
		resp.RefreshToken = pyutil.String(v)
	}
	httpx.WriteJSON(w, 200, resp, nil)
}

func (p *Provider) handleAuthorizationCode(w http.ResponseWriter, cfg ConfigFunc, form url.Values, doc map[string]any) {
	code := form.Get("code")
	verifier := form.Get("code_verifier")
	redirectURI := form.Get("redirect_uri")

	p.mu.Lock()
	rec := p.codes[code]
	delete(p.codes, code)
	p.mu.Unlock()
	if rec == nil {
		httpx.WriteJSON(w, 400, map[string]any{"error": "invalid_grant"}, nil)
		return
	}
	if redirectURI != "" && redirectURI != rec.RedirectURI {
		httpx.WriteJSON(w, 400, map[string]any{"error": "invalid_grant", "detail": "redirect_uri"}, nil)
		return
	}
	if rec.Challenge != "" && PKCEChallenge(verifier) != rec.Challenge {
		httpx.WriteJSON(w, 400, map[string]any{"error": "invalid_grant", "detail": "pkce"}, nil)
		return
	}
	p.log.OAuth("oauth_token_ok", map[string]any{"client_id": rec.ClientID})

	claims := ClaimsFromIDToken(rec.IDToken)
	sub := "mcp-user"
	if v := claims["sub"]; pyutil.Truthy(v) {
		sub = pyutil.String(v)
	}
	email := claims["email"]
	policies := PoliciesFor(cfg, claims)
	groups := claimGroups(claims, groupsClaimName(cfg))

	opaque, err := newTokenURLSafe(p.rand, 32)
	if err != nil {
		httpx.WriteJSON(w, 500, map[string]any{"error": "server_error"}, nil)
		return
	}
	opaque = "mcp_" + opaque
	p.mu.Lock()
	p.tokens[opaque] = &tokenRec{
		Sub:      sub,
		Email:    email,
		Policies: policies,
		Groups:   groups,
		Exp:      p.nowFloat() + TokenTTL,
	}
	p.mu.Unlock()

	resp := tokenResp{AccessToken: opaque, TokenType: "Bearer", ExpiresIn: TokenTTL}
	if rec.Scope != "" {
		resp.Scope = rec.Scope
	}
	if rec.RefreshToken != "" {
		resp.RefreshToken = rec.RefreshToken
		p.mu.Lock()
		p.refresh[rec.RefreshToken] = &refreshRec{
			Sub:      sub,
			Email:    email,
			Policies: policies,
			Groups:   groups,
		}
		p.mu.Unlock()
	}
	httpx.WriteJSON(w, 200, resp, nil)
}

// ---------------------------------------------------------------------------
// /userinfo

func (p *Provider) handleUserinfo(w http.ResponseWriter, r *http.Request, cfg ConfigFunc) {
	auth := r.Header.Get("Authorization")
	tok := ""
	if strings.HasPrefix(auth, "Bearer ") {
		tok = strings.TrimSpace(auth[7:])
	}
	var claims map[string]any
	if tok != "" {
		claims = VerifyLocal(cfg, tok, p.now())
		if claims == nil {
			claims = p.LookupToken(tok)
		}
	}
	if len(claims) > 0 {
		httpx.WriteJSON(w, 200, userinfoResp{
			Sub:               claims["sub"],
			Email:             claims["email"],
			PreferredUsername: claims["sub"],
		}, nil)
		return
	}

	userinfoURL := ""
	if doc, err := p.discovery(cfg); err == nil {
		userinfoURL = pyutil.String(orEmpty(doc["userinfo_endpoint"]))
	}
	if userinfoURL == "" || !strings.HasPrefix(auth, "Bearer ") {
		httpx.WriteJSON(w, 401, map[string]any{"error": "invalid_token"}, nil)
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, userinfoURL, nil)
	if err != nil {
		httpx.WriteJSON(w, 502, map[string]any{"error": "userinfo_unreachable"}, nil)
		return
	}
	req.Header.Set("Authorization", auth)
	req.Header.Set("Accept", "application/json")
	resp, err := p.http.Do(req)
	if err != nil {
		httpx.WriteJSON(w, 502, map[string]any{"error": "userinfo_unreachable"}, nil)
		return
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		httpx.WriteJSON(w, 502, map[string]any{"error": "userinfo_unreachable"}, nil)
		return
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		httpx.WriteJSON(w, resp.StatusCode, map[string]any{"error": "userinfo_failed"}, nil)
		return
	}
	var payload any
	if len(strings.TrimSpace(string(raw))) == 0 {
		payload = map[string]any{}
	} else if err := json.Unmarshal(raw, &payload); err != nil {
		httpx.WriteJSON(w, 502, map[string]any{"error": "userinfo_unreachable"}, nil)
		return
	}
	httpx.WriteJSON(w, 200, payload, nil)
}

// ---------------------------------------------------------------------------
// Token lookup (used by server.authorize for opaque access tokens)

// LookupToken mirrors lookup_token: resolve an opaque mcp_ token, enforcing
// exp and dropping expired entries.
func (p *Provider) LookupToken(token string) map[string]any {
	p.mu.Lock()
	defer p.mu.Unlock()
	rec, ok := p.tokens[token]
	if !ok {
		return nil
	}
	if rec.Exp < p.nowFloat() {
		delete(p.tokens, token)
		return nil
	}
	return rec.toMap()
}
