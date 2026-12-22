// Package forgejo is a read-only Forgejo REST client for the routes that need
// Git metadata (commit list). It never writes to Git.
package forgejo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"cloudiff.local/agents/komodo-agent/internal/config"
	"cloudiff.local/agents/komodo-agent/internal/obs"
)

// MaxResponseBytes bounds the Forgejo payload.
const MaxResponseBytes = 8 * 1024 * 1024

// ErrTokenNotConfigured is returned when FORGEJO_TOKEN is empty.
var ErrTokenNotConfigured = errors.New("forgejo: token not configured")

// HTTPError carries a non-2xx Forgejo response without leaking headers.
type HTTPError struct {
	Status int
	Body   string
}

func (e *HTTPError) Error() string {
	return fmt.Sprintf("forgejo: status %d", e.Status)
}

// Commit is the legacy item shape returned by /komodo/project/commits.
type Commit struct {
	SHA     string `json:"sha"`
	Short   string `json:"short"`
	Message string `json:"message"`
	Author  string `json:"author"`
	Date    string `json:"date"`
	HTMLURL string `json:"html_url"`
}

// Client calls the Forgejo REST API.
type Client struct {
	base  string
	token string
	http  *http.Client
	m     *obs.Metrics
}

// New builds the client.
func New(cfg config.Forgejo, metrics *obs.Metrics) *Client {
	return &Client{
		base:  strings.TrimRight(cfg.URL, "/"),
		token: cfg.Token.Reveal(),
		http: &http.Client{
			Transport: &http.Transport{
				Proxy:               http.ProxyFromEnvironment,
				MaxIdleConns:        10,
				IdleConnTimeout:     90 * time.Second,
				TLSHandshakeTimeout: 10 * time.Second,
			},
		},
		m: metrics,
	}
}

// Commits lists commits on main, newest first.
func (c *Client) Commits(ctx context.Context, owner, repo string, limit int) ([]Commit, error) {
	if strings.TrimSpace(c.token) == "" {
		return nil, ErrTokenNotConfigured
	}
	if limit <= 0 {
		limit = 20
	}
	if limit > 100 {
		limit = 100
	}
	u := c.base + "/api/v1/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(repo) +
		"/commits?sha=main&limit=" + strconv.Itoa(limit)

	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		items, err := c.once(ctx, u)
		if err == nil {
			if c.m != nil {
				c.m.Inc("cloudif_komodo_agent_forgejo_requests_total", map[string]string{"op": "commits", "result": "ok"})
			}
			return items, nil
		}
		lastErr = err
		if !retryable(err) || ctx.Err() != nil {
			break
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Duration(200*(attempt+1)) * time.Millisecond):
		}
	}
	if c.m != nil {
		c.m.Inc("cloudiff_komodo_agent_forgejo_requests_total", map[string]string{"op": "commits", "result": "error"})
	}
	return nil, lastErr
}

func retryable(err error) bool {
	var he *HTTPError
	if errors.As(err, &he) {
		return he.Status == 502 || he.Status == 503 || he.Status == 504
	}
	return true
}

func (c *Client) once(ctx context.Context, u string) ([]Commit, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "CloudIF-Komodo-Agent-Go/1.0")
	req.Header.Set("Authorization", "token "+c.token)

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, MaxResponseBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > MaxResponseBytes {
		return nil, errors.New("forgejo response too large")
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		body := strings.TrimSpace(string(raw))
		if len(body) > 300 {
			body = body[:300]
		}
		return nil, &HTTPError{Status: resp.StatusCode, Body: obs.Redact(body)}
	}

	var payload []struct {
		SHA     string `json:"sha"`
		HTMLURL string `json:"html_url"`
		Commit  struct {
			Message string `json:"message"`
			Author  struct {
				Name string `json:"name"`
				Date string `json:"date"`
			} `json:"author"`
		} `json:"commit"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, fmt.Errorf("forgejo: decode commits: %w", err)
	}
	out := make([]Commit, 0, len(payload))
	for _, c := range payload {
		short := c.SHA
		if len(short) > 7 {
			short = short[:7]
		}
		out = append(out, Commit{
			SHA:     c.SHA,
			Short:   short,
			Message: strings.TrimSpace(c.Commit.Message),
			Author:  c.Commit.Author.Name,
			Date:    c.Commit.Author.Date,
			HTMLURL: c.HTMLURL,
		})
	}
	return out, nil
}
