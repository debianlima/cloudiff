// Package komodo is a typed client for the Komodo core read/write/execute API.
//
// Wire shape (frozen from the legacy agent):
//
//	POST {core}/read|write|execute
//	{"type":"ListStacks","params":{}}
//
// Credentials are either X-Api-Key/X-Api-Secret or Authorization: Bearer.
package komodo

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"cloudiff.local/agents/komodo-agent/internal/config"
	"cloudiff.local/agents/komodo-agent/internal/obs"
)

// Kind is a Komodo API surface.
type Kind string

const (
	Read    Kind = "read"
	Write   Kind = "write"
	Execute Kind = "execute"
)

// MaxResponseBytes bounds how much of a Komodo response the agent buffers.
const MaxResponseBytes = 8 * 1024 * 1024

// Result is the legacy-compatible call envelope.
type Result struct {
	OK     bool            `json:"ok"`
	Status int             `json:"status"`
	URL    string          `json:"url,omitempty"`
	Data   json.RawMessage `json:"data,omitempty"`
	Error  string          `json:"error,omitempty"`

	Kind   Kind   `json:"-"`
	Type   string `json:"-"`
	Method string `json:"-"`
	Err    error  `json:"-"`
}

// Decode unmarshals Data into v.
func (r Result) Decode(v any) error {
	if len(r.Data) == 0 {
		return errors.New("komodo: empty data")
	}
	return json.Unmarshal(r.Data, v)
}

// Client calls Komodo core.
type Client struct {
	baseURL     string
	readPath    string
	writePath   string
	executePath string
	apiKey      string
	apiSecret   string
	token       string
	method      string
	http        *http.Client
	readRetries int
	callTimeout time.Duration
	metrics     *obs.Metrics
}

// New builds a client from configuration.
func New(cfg config.Komodo, metrics *obs.Metrics) *Client {
	transport := &http.Transport{
		Proxy:                 nil, // Komodo is an internal service; never via HTTP_PROXY
		MaxIdleConns:          20,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 2 * time.Second,
	}
	if cfg.InsecureTLS {
		// #nosec G402 -- explicit operator opt-in for a self-signed internal endpoint.
		transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS12}
	}
	return &Client{
		baseURL:     strings.TrimRight(cfg.CoreURL, "/"),
		readPath:    cfg.ReadPath,
		writePath:   cfg.WritePath,
		executePath: cfg.ExecutePath,
		apiKey:      cfg.APIKey.Reveal(),
		apiSecret:   cfg.APISecret.Reveal(),
		token:       cfg.Token.Reveal(),
		method:      cfg.AuthMethod(),
		http:        &http.Client{Transport: transport},
		readRetries: cfg.ReadRetries,
		callTimeout: cfg.Timeout,
		metrics:     metrics,
	}
}

// AuthMethod reports the active credential style.
func (c *Client) AuthMethod() string { return c.method }

// CoreURL is the configured base URL (not a secret).
func (c *Client) CoreURL() string { return c.baseURL }

func (c *Client) path(kind Kind) (string, error) {
	switch kind {
	case Read:
		return c.readPath, nil
	case Write:
		return c.writePath, nil
	case Execute:
		return c.executePath, nil
	default:
		return "", fmt.Errorf("komodo: unknown kind %q", kind)
	}
}

func (c *Client) headers() http.Header {
	h := http.Header{}
	h.Set("Accept", "application/json")
	h.Set("Content-Type", "application/json")
	h.Set("User-Agent", "CloudIF-Komodo-Agent-Go/1.0")
	if c.apiKey != "" && c.apiSecret != "" {
		h.Set("X-Api-Key", c.apiKey)
		h.Set("X-Api-Secret", c.apiSecret)
	} else if c.token != "" {
		h.Set("Authorization", "Bearer "+c.token)
	}
	return h
}

// Call performs one logical call, retrying only read operations on transport
// errors and 502/503/504. Writes and executes are never retried: a lost
// response must not become a duplicated side effect.
func (c *Client) Call(ctx context.Context, kind Kind, op string, params any) Result {
	if params == nil {
		params = map[string]any{}
	}
	if c.callTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.callTimeout)
		defer cancel()
	}
	res := c.callOnce(ctx, kind, op, params)
	if kind != Read || res.OK {
		return res
	}
	for attempt := 0; attempt < c.readRetries; attempt++ {
		if ctx.Err() != nil {
			break
		}
		if !retryable(res) {
			break
		}
		select {
		case <-ctx.Done():
			return res
		case <-time.After(time.Duration(150*(attempt+1)) * time.Millisecond):
		}
		res = c.callOnce(ctx, kind, op, params)
		if res.OK {
			break
		}
	}
	return res
}

func retryable(r Result) bool {
	if r.Status == 0 {
		return true
	}
	switch r.Status {
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	return false
}

func (c *Client) callOnce(ctx context.Context, kind Kind, op string, params any) Result {
	started := time.Now()
	res := Result{Kind: kind, Type: op, Method: c.method}
	defer func() {
		if c.metrics != nil {
			result := "ok"
			if !res.OK {
				result = "error"
			}
			c.metrics.Inc("cloudif_komodo_agent_komodo_calls_total", map[string]string{
				"kind": string(kind), "op": op, "result": result,
			})
			c.metrics.Observe("cloudif_komodo_agent_komodo_call_duration_seconds",
				map[string]string{"kind": string(kind), "op": op}, time.Since(started).Seconds())
		}
	}()

	p, err := c.path(kind)
	if err != nil {
		res.Err = err
		res.Error = err.Error()
		return res
	}
	body, err := json.Marshal(map[string]any{"type": op, "params": params})
	if err != nil {
		res.Err = err
		res.Error = "encode_request_failed"
		return res
	}
	url := c.baseURL + p
	res.URL = url
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		res.Err = err
		res.Error = "build_request_failed"
		return res
	}
	req.Header = c.headers()

	resp, err := c.http.Do(req)
	if err != nil {
		res.Status = 0
		res.Err = err
		res.Error = classifyTransport(err)
		return res
	}
	defer resp.Body.Close()
	res.Status = resp.StatusCode

	raw, err := io.ReadAll(io.LimitReader(resp.Body, MaxResponseBytes+1))
	if err != nil {
		res.Err = err
		res.Error = "read_response_failed"
		return res
	}
	if int64(len(raw)) > MaxResponseBytes {
		res.Err = errors.New("komodo response too large")
		res.Error = "response_too_large"
		return res
	}
	if len(raw) == 0 {
		res.Data = json.RawMessage(`{}`)
	} else if json.Valid(raw) {
		res.Data = json.RawMessage(raw)
	} else {
		truncated := raw
		if len(truncated) > 3000 {
			truncated = truncated[:3000]
		}
		fallback, _ := json.Marshal(map[string]string{"raw": string(truncated)})
		res.Data = fallback
	}
	res.OK = resp.StatusCode >= 200 && resp.StatusCode <= 202
	if !res.OK {
		res.Error = extractError(res.Data)
		if res.Error == "" {
			res.Error = fmt.Sprintf("komodo_status_%d", resp.StatusCode)
		}
	}
	return res
}

func extractError(data json.RawMessage) string {
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		return ""
	}
	for _, k := range []string{"error", "message", "detail"} {
		if v, ok := m[k].(string); ok && strings.TrimSpace(v) != "" {
			return obs.Redact(strings.TrimSpace(v))
		}
	}
	return ""
}

func classifyTransport(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}
	if errors.Is(err, context.Canceled) {
		return "canceled"
	}
	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "connection refused"):
		return "connection_refused"
	case strings.Contains(msg, "no such host"):
		return "dns_failure"
	case strings.Contains(msg, "tls"), strings.Contains(msg, "certificate"):
		return "tls_failure"
	case strings.Contains(msg, "timeout"), strings.Contains(msg, "deadline"):
		return "timeout"
	default:
		return "transport_error"
	}
}

// AuthResult matches the legacy check_master_auth() shape.
type AuthResult struct {
	OK      bool   `json:"ok"`
	Method  string `json:"method"`
	Status  int    `json:"status,omitempty"`
	Message string `json:"message"`
}

// CheckAuth verifies credentials with ListStacks, exactly like the legacy
// readiness-disguised-as-health probe.
func (c *Client) CheckAuth(ctx context.Context) AuthResult {
	if c.method == "none" {
		return AuthResult{
			OK:      false,
			Method:  "none",
			Message: "KOMODO_API_KEY/KOMODO_API_SECRET ou token não configurados.",
		}
	}
	res := c.Call(ctx, Read, "ListStacks", map[string]any{})
	out := AuthResult{OK: res.OK, Method: c.method, Status: res.Status}
	if !res.OK {
		out.Message = res.Error
		if out.Message == "" {
			out.Message = "falha"
		}
	}
	return out
}
