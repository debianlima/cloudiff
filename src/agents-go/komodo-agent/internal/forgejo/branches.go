package forgejo

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"cloudiff.local/agents/komodo-agent/internal/obs"
)

// OpResult is the legacy `v52_forgejo_call` envelope: ok/status/data and, only
// for transport failures, error. It is used by the rollback-branch route so the
// caller can show exactly which step failed instead of a single opaque error.
type OpResult struct {
	OK     bool            `json:"ok"`
	Status int             `json:"status"`
	Data   json.RawMessage `json:"data"`
	Error  string          `json:"error,omitempty"`
}

// Branch returns GET /repos/{owner}/{repo}/branches/{branch}. A 404 is a
// normal answer (branch absent), not an error.
func (c *Client) Branch(ctx context.Context, owner, repo, branch string) OpResult {
	p := "/api/v1/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(repo) +
		"/branches/" + url.PathEscape(branch)
	return c.call(ctx, http.MethodGet, p, nil)
}

// CreateBranch returns POST /repos/{owner}/{repo}/branches with the legacy
// new_branch_name/old_ref_name body.
func (c *Client) CreateBranch(ctx context.Context, owner, repo, newBranch, oldRef string) OpResult {
	p := "/api/v1/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(repo) + "/branches"
	return c.call(ctx, http.MethodPost, p, map[string]any{
		"new_branch_name": newBranch,
		"old_ref_name":    oldRef,
	})
}

// PatchRef moves heads/<branch> to sha with force=true, exactly like the
// legacy rollback branch update.
func (c *Client) PatchRef(ctx context.Context, owner, repo, branch, sha string) OpResult {
	ref := url.PathEscape("heads/" + branch)
	p := "/api/v1/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(repo) + "/git/refs/" + ref
	return c.call(ctx, http.MethodPatch, p, map[string]any{"sha": sha, "force": true})
}

// DeleteBranch returns DELETE /repos/{owner}/{repo}/branches/{branch}.
func (c *Client) DeleteBranch(ctx context.Context, owner, repo, branch string) OpResult {
	p := "/api/v1/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(repo) +
		"/branches/" + url.PathEscape(branch)
	return c.call(ctx, http.MethodDelete, p, nil)
}

func (c *Client) call(ctx context.Context, method, path string, payload any) OpResult {
	// The legacy v52 helper used a 30s per-call timeout; keep the same bound so
	// a stuck branch operation cannot consume the whole route budget.
	return c.callFor(ctx, method, path, payload, 30*time.Second, "branch_write")
}

func (c *Client) callFor(ctx context.Context, method, path string, payload any, timeout time.Duration, metricOp string) OpResult {
	if strings.TrimSpace(c.token) == "" {
		return OpResult{OK: false, Status: 0, Data: json.RawMessage(`{}`), Error: "token_not_configured"}
	}
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var body io.Reader
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			return OpResult{OK: false, Status: 0, Data: json.RawMessage(`{}`), Error: "encode_request_failed"}
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return OpResult{OK: false, Status: 0, Data: json.RawMessage(`{}`), Error: "build_request_failed"}
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "CloudIF-Komodo-Agent-Go/1.0")
	req.Header.Set("Authorization", "token "+c.token)
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return OpResult{OK: false, Status: 0, Data: json.RawMessage(`{}`), Error: classify(err)}
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, MaxResponseBytes+1))
	if err != nil {
		return OpResult{OK: false, Status: resp.StatusCode, Data: json.RawMessage(`{}`), Error: "read_response_failed"}
	}
	if int64(len(raw)) > MaxResponseBytes {
		return OpResult{OK: false, Status: resp.StatusCode, Data: json.RawMessage(`{}`), Error: "response_too_large"}
	}
	out := OpResult{OK: resp.StatusCode >= 200 && resp.StatusCode <= 299, Status: resp.StatusCode}
	if len(raw) == 0 {
		out.Data = json.RawMessage(`{}`)
	} else if json.Valid(raw) {
		out.Data = json.RawMessage(raw)
	} else {
		trimmed := raw
		if len(trimmed) > 3000 {
			trimmed = trimmed[:3000]
		}
		fallback, _ := json.Marshal(map[string]string{"raw": obs.Redact(string(trimmed))})
		out.Data = fallback
	}
	if !out.OK {
		out.Error = "forgejo_status_" + itoa(resp.StatusCode)
	}
	if c.m != nil {
		result := "ok"
		if !out.OK {
			result = "error"
		}
		c.m.Inc("cloudif_komodo_agent_forgejo_requests_total", map[string]string{"op": metricOp, "result": result})
	}
	return out
}

func classify(err error) string {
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
	default:
		return "transport_error"
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [8]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}
