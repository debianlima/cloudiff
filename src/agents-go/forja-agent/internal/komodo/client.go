// Package komodo speaks to the two Komodo-facing surfaces the forja-agent
// uses: the Komodo API itself (liveness probe and webhook registration) and
// the komodo-agent HTTP API that performs project/stack operations.
//
// Both are behind interfaces so the HTTP handlers never depend on a live
// Komodo instance, and so the cutover can point at a different upstream
// without touching the contract.
package komodo

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// Result mirrors the http_json() return value used as "detail" by the Python
// agent: ok, upstream status and decoded data.
type Result struct {
	OK     bool   `json:"ok"`
	Status int    `json:"status"`
	Data   any    `json:"data,omitempty"`
	Error  string `json:"error,omitempty"`
	// Path records which probe answered. It is not part of the legacy JSON.
	Path string `json:"-"`
}

// API is the direct Komodo API surface.
type API interface {
	// Health probes /api/health, /health and / until one answers.
	Health(ctx context.Context) (Result, error)
	// CreateWebhook tries the legacy webhook endpoints in order and returns the
	// first successful result.
	CreateWebhook(ctx context.Context, payload map[string]any) (Result, error)
	Configured() bool
}

// Agent is the komodo-agent surface.
type Agent interface {
	// Call posts to a /komodo/... path on the komodo-agent.
	Call(ctx context.Context, path string, payload map[string]any) (Result, error)
	// Trigger posts a payload to an arbitrary webhook URL (KOMODO_WEBHOOK_URL).
	Trigger(ctx context.Context, url string, payload map[string]any) (Result, error)
	Configured() bool
}

// Client implements API and Agent.
type Client struct {
	base      string
	agentBase string
	token     string
	agentTok  string
	userAgent string
	http      *http.Client
}

// Config configures the client.
type Config struct {
	BaseURL    string // KOMODO_URL
	Token      string // KOMODO_TOKEN
	AgentURL   string // KOMODO_AGENT_URL (KOMODO_WEBHOOK_URL is the fallback)
	AgentToken string // KOMODO_AGENT_TOKEN (KOMODO_TOKEN is the fallback)
	UserAgent  string
	Timeout    time.Duration
	HTTP       *http.Client
}

// New returns a client. AgentURL is trimmed at "/komodo/" exactly like
// _cloudif_komodo_agent_call, so passing the webhook URL keeps working.
func New(cfg Config) *Client {
	agentBase := strings.TrimRight(cfg.AgentURL, "/")
	if idx := strings.Index(agentBase, "/komodo/"); idx >= 0 {
		agentBase = agentBase[:idx]
	}
	agentToken := cfg.AgentToken
	if agentToken == "" {
		agentToken = cfg.Token
	}
	httpClient := cfg.HTTP
	if httpClient == nil {
		httpClient = &http.Client{Timeout: cfg.Timeout}
	}
	ua := cfg.UserAgent
	if ua == "" {
		ua = "CloudIF-Forja-Agent/4.0"
	}
	return &Client{
		base:      strings.TrimRight(cfg.BaseURL, "/"),
		agentBase: agentBase,
		token:     cfg.Token,
		agentTok:  agentToken,
		userAgent: ua,
		http:      httpClient,
	}
}

// Configured reports whether the direct Komodo API can be called.
func (c *Client) Configured() bool { return c != nil && c.base != "" && c.token != "" }

// AgentConfigured reports whether the komodo-agent can be called.
func (c *Client) AgentConfigured() bool { return c != nil && c.agentBase != "" }

// Health probes the Komodo API the way komodo_status() does.
func (c *Client) Health(ctx context.Context) (Result, error) {
	if !c.Configured() {
		return Result{OK: false, Status: 0, Error: "komodo_api_not_configured"}, fmt.Errorf("komodo: KOMODO_URL/KOMODO_TOKEN not configured")
	}
	last := Result{OK: false}
	for _, path := range []string{"/api/health", "/health", "/"} {
		res, err := c.get(ctx, c.base+path)
		if err != nil {
			return res, err
		}
		res.Path = path
		last = res
		if res.OK {
			return res, nil
		}
	}
	return last, nil
}

// CreateWebhook walks the legacy endpoint list.
func (c *Client) CreateWebhook(ctx context.Context, payload map[string]any) (Result, error) {
	if !c.Configured() {
		return Result{OK: false, Error: "komodo_api_not_configured"}, fmt.Errorf("komodo: KOMODO_URL/KOMODO_TOKEN not configured")
	}
	paths := []string{"/webhooks", "/project/webhooks", "/procedure/webhooks", "/resources/webhooks", "/v1/webhooks"}
	last := Result{OK: false}
	for _, path := range paths {
		res, err := c.post(ctx, c.base+path, c.token, payload)
		if err != nil {
			return last, err
		}
		last = res
		if res.OK {
			last.Path = path
			return last, nil
		}
	}
	return last, nil
}

// Call posts to the komodo-agent.
func (c *Client) Call(ctx context.Context, path string, payload map[string]any) (Result, error) {
	if !c.AgentConfigured() {
		return Result{OK: false, Error: "komodo_agent_not_configured"}, fmt.Errorf("komodo: KOMODO_AGENT_URL not configured")
	}
	return c.post(ctx, c.agentBase+path, c.agentTok, payload)
}

// Trigger posts to an arbitrary webhook URL.
func (c *Client) Trigger(ctx context.Context, url string, payload map[string]any) (Result, error) {
	if strings.TrimSpace(url) == "" {
		return Result{OK: false, Error: "webhook_not_configured"}, fmt.Errorf("komodo: empty webhook url")
	}
	return c.post(ctx, url, c.token, payload)
}

func (c *Client) get(ctx context.Context, url string) (Result, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return Result{OK: false, Status: 0, Error: err.Error()}, err
	}
	c.headers(req)
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	return c.do(req)
}

func (c *Client) post(ctx context.Context, url, token string, payload any) (Result, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return Result{OK: false, Status: 0, Error: err.Error()}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(raw))
	if err != nil {
		return Result{OK: false, Status: 0, Error: err.Error()}, err
	}
	c.headers(req)
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	return c.do(req)
}

func (c *Client) headers(req *http.Request) {
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", c.userAgent)
}

func (c *Client) do(req *http.Request) (Result, error) {
	resp, err := c.http.Do(req)
	if err != nil {
		return Result{OK: false, Status: 0, Error: err.Error()}, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return Result{OK: false, Status: resp.StatusCode, Error: err.Error()}, err
	}
	var data any
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &data); err != nil {
			data = map[string]any{"raw": string(raw)}
		}
	} else {
		data = map[string]any{}
	}
	return Result{OK: resp.StatusCode >= 200 && resp.StatusCode < 300, Status: resp.StatusCode, Data: data}, nil
}

var (
	_ API   = (*Client)(nil)
	_ Agent = (*Client)(nil)
)
