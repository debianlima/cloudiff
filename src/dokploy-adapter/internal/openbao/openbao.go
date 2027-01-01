// Package openbao reads credentials by reference from OpenBao (Vault KV v2).
// Values are never logged; only the API key string is returned to the caller.
package openbao

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

type Client struct {
	Addr   string
	Token  string
	Mount  string
	HTTP   *http.Client
}

func FromEnv() *Client {
	mount := strings.TrimSpace(os.Getenv("CLOUDIF_OPENBAO_MOUNT"))
	if mount == "" {
		mount = "homolog"
	}
	return &Client{
		Addr:  strings.TrimRight(strings.TrimSpace(os.Getenv("CLOUDIF_OPENBAO_URL")), "/"),
		Token: strings.TrimSpace(os.Getenv("CLOUDIF_OPENBAO_TOKEN")),
		Mount: mount,
		HTTP:  &http.Client{Timeout: 15 * time.Second},
	}
}

func (c *Client) Configured() bool { return c != nil && c.Addr != "" && c.Token != "" }

// ReadKV returns the KV v2 secret data map at mount/path.
// Errors never include the token or the URL (which may carry hints).
func (c *Client) ReadKV(ctx context.Context, path string) (map[string]any, error) {
	if !c.Configured() {
		return nil, errors.New("openbao_not_configured")
	}
	clean := strings.Trim(strings.TrimSpace(path), "/")
	if clean == "" || strings.Contains(clean, "..") {
		return nil, errors.New("invalid_openbao_path")
	}
	if c.HTTP == nil {
		c.HTTP = &http.Client{Timeout: 15 * time.Second}
	}
	mount := c.Mount
	if mount == "" {
		mount = "homolog"
	}
	endpoint := fmt.Sprintf("%s/v1/%s/data/%s", c.Addr, url.PathEscape(mount), clean)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, errors.New("openbao_request_error")
	}
	req.Header.Set("X-Vault-Token", c.Token)
	req.Header.Set("Accept", "application/json")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("openbao_unreachable: %T", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("openbao_http_%d", resp.StatusCode)
	}
	var envelope struct {
		Data struct {
			Data map[string]any `json:"data"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return nil, errors.New("openbao_invalid_json")
	}
	if envelope.Data.Data == nil {
		return map[string]any{}, nil
	}
	return envelope.Data.Data, nil
}

// APIKey reads a named field (default api_key) from the KV document.
func (c *Client) APIKey(ctx context.Context, path, field string) (string, error) {
	if field == "" {
		field = "api_key"
	}
	doc, err := c.ReadKV(ctx, path)
	if err != nil {
		return "", err
	}
	value, _ := doc[field].(string)
	if strings.TrimSpace(value) == "" {
		return "", errors.New("openbao_api_key_missing")
	}
	return value, nil
}
