// Package openbao implements the two OpenBao calls used by mcp-shell:
// token lookup-self (with a 30 s cache) and JWT exchange via auth/<mount>/login
// (with a lease-bounded cache).
package openbao

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"cloudiff.local/agents/mcp-shell-go/internal/logging"
	"cloudiff.local/agents/mcp-shell-go/internal/pyutil"
)

const (
	lookupTTL   = 30 * time.Second
	lookupTO    = 5 * time.Second
	exchangeTO  = 6 * time.Second
	maxLeaseTTL = 300
)

type lookupEntry struct {
	at   time.Time
	data map[string]any
}

type jwtEntry struct {
	exp  time.Time
	info map[string]any
}

// Client holds the caches and HTTP timeouts. It is safe for concurrent use.
type Client struct {
	Addr   string
	Mount  string
	Role   string
	Log    *logging.Logger
	Now    func() time.Time
	HTTP   *http.Client
	mu     sync.Mutex
	lookup map[string]lookupEntry
	jwt    map[string]jwtEntry
}

// New builds a client. mount/role mirror CONFIG jwt_mount/jwt_role defaults.
func New(addr, mount, role string, log *logging.Logger) *Client {
	if mount == "" {
		mount = "jwt"
	}
	if role == "" {
		role = "mcp-user"
	}
	return &Client{
		Addr:   addr,
		Mount:  mount,
		Role:   role,
		Log:    log,
		Now:    time.Now,
		HTTP:   &http.Client{},
		lookup: map[string]lookupEntry{},
		jwt:    map[string]jwtEntry{},
	}
}

func (c *Client) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

// Lookup calls GET /v1/auth/token/lookup-self with the token and returns the
// "data" object, or nil when OpenBao is unreachable or rejects the token.
func (c *Client) Lookup(token string) map[string]any {
	now := c.now()
	c.mu.Lock()
	if hit, ok := c.lookup[token]; ok && now.Sub(hit.at) < lookupTTL {
		c.mu.Unlock()
		return hit.data
	}
	c.mu.Unlock()

	url := strings.TrimRight(c.Addr, "/") + "/v1/auth/token/lookup-self"
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return nil
	}
	req.Header.Set("X-Vault-Token", token)
	resp, err := c.do(req, lookupTO)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil
	}
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil
	}
	data, _ := payload["data"].(map[string]any)
	if data == nil {
		data = map[string]any{}
	}
	c.mu.Lock()
	c.lookup[token] = lookupEntry{at: now, data: data}
	c.mu.Unlock()
	return data
}

// Exchange trades an Authentik JWT for an OpenBao token via
// POST /v1/auth/<mount>/login and returns {"policies", "identity"}.
func (c *Client) Exchange(jwt string) map[string]any {
	sum := sha256.Sum256([]byte(jwt))
	key := hex.EncodeToString(sum[:])
	now := c.now()
	c.mu.Lock()
	if hit, ok := c.jwt[key]; ok && hit.exp.After(now) {
		c.mu.Unlock()
		return hit.info
	}
	c.mu.Unlock()

	url := strings.TrimRight(c.Addr, "/") + "/v1/auth/" + c.Mount + "/login"
	body, _ := json.Marshal(struct {
		Role string `json:"role"`
		JWT  string `json:"jwt"`
	}{Role: c.Role, JWT: jwt})
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.do(req, exchangeTO)
	if err != nil {
		c.Log.Server(map[string]any{
			"event":  "jwt_exchange_fail",
			"http":   0,
			"error":  pyutil.Trunc(err.Error(), 100),
			"detail": "",
		})
		return nil
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		c.Log.Server(map[string]any{
			"event":  "jwt_exchange_fail",
			"http":   resp.StatusCode,
			"error":  pyutil.Trunc(fmt.Sprintf("HTTP Error %d: %s", resp.StatusCode, http.StatusText(resp.StatusCode)), 100),
			"detail": pyutil.Trunc(string(raw), 200),
		})
		return nil
	}
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		c.Log.Server(map[string]any{
			"event":  "jwt_exchange_fail",
			"http":   0,
			"error":  pyutil.Trunc(err.Error(), 100),
			"detail": "",
		})
		return nil
	}
	auth, _ := payload["auth"].(map[string]any)
	token, _ := auth["client_token"].(string)
	if token == "" {
		return nil
	}
	policies, ok := auth["policies"].([]any)
	if !ok || policies == nil {
		policies = []any{}
	}
	var identity any
	if meta, ok := auth["metadata"].(map[string]any); ok {
		if u := meta["username"]; pyutil.Truthy(u) {
			identity = u
		}
	}
	if !pyutil.Truthy(identity) {
		identity = auth["display_name"]
	}
	info := map[string]any{"policies": policies, "identity": identity}
	c.Log.Server(map[string]any{"event": "jwt_ok", "identity": identity, "policies": policies})

	lease := pyutil.IntDefault(auth["lease_duration"], 0)
	if lease == 0 {
		lease = 300
	}
	if lease > maxLeaseTTL {
		lease = maxLeaseTTL
	}
	ttl := time.Duration(lease) * time.Second
	c.mu.Lock()
	c.jwt[key] = jwtEntry{exp: now.Add(ttl), info: info}
	c.mu.Unlock()
	return info
}

func (c *Client) do(req *http.Request, timeout time.Duration) (*http.Response, error) {
	client := c.HTTP
	if client == nil {
		client = http.DefaultClient
	}
	ctx, cancel := context.WithTimeout(req.Context(), timeout)
	defer cancel()
	return client.Do(req.WithContext(ctx))
}
