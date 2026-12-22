// Package dockerx implements engine.Engine over the Docker Engine HTTP API.
//
// It does not shell out: every call carries a context and is bounded by a
// timeout chosen by the caller (MIGRATION.md §"Docker without subprocess").
// Reads (Ping, ImageInspect, ContainerInspect) are retried on transport errors
// and 5xx; mutations never are — API-level idempotency is by execution_id.
package dockerx

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"cloudiff.local/production-canary-executor/internal/engine"
)

const (
	maxErrorBody = 1 << 20
	defaultHost  = "unix:///var/run/docker.sock"
)

// APIError is a non-2xx answer from the daemon.
type APIError struct {
	Op      string
	Status  int
	Message string
}

func (e *APIError) Error() string {
	if e.Message == "" {
		return fmt.Sprintf("docker %s: status %d", e.Op, e.Status)
	}
	return fmt.Sprintf("docker %s: status %d: %s", e.Op, e.Status, e.Message)
}

// Is lets callers test for engine.ErrNotFound and engine.ErrConflict.
func (e *APIError) Is(target error) bool {
	switch target {
	case engine.ErrNotFound:
		return e.Status == http.StatusNotFound
	case engine.ErrConflict:
		return e.Status == http.StatusConflict
	}
	return false
}

// Client is a Docker Engine API client.
type Client struct {
	http *http.Client
	base string
	host string
}

// New builds a client for host:
//
//	unix:///var/run/docker.sock   (default, used by the systemd unit)
//	tcp://127.0.0.1:2375          (TCP, e.g. a local proxy)
//	http://127.0.0.1:2375
//
// npipe (Windows named pipe) is not supported on purpose: production runs on
// Linux; a Windows development box can point at a TCP proxy instead.
func New(host string) (*Client, error) {
	host = strings.TrimSpace(host)
	if host == "" {
		host = defaultHost
	}
	switch {
	case strings.HasPrefix(host, "unix://"):
		path := strings.TrimPrefix(host, "unix://")
		if path == "" {
			return nil, fmt.Errorf("dockerx: unix host without a socket path")
		}
		tr := &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", path)
			},
			MaxIdleConns:          4,
			MaxIdleConnsPerHost:   4,
			IdleConnTimeout:       30 * time.Second,
			ResponseHeaderTimeout: 30 * time.Second,
		}
		return &Client{http: &http.Client{Transport: tr}, base: "http://docker", host: host}, nil

	case strings.HasPrefix(host, "tcp://"):
		rest := strings.TrimPrefix(host, "tcp://")
		if rest == "" {
			return nil, fmt.Errorf("dockerx: tcp host without an address")
		}
		base := "http://" + rest
		u, err := url.Parse(base)
		if err != nil || u.Host == "" {
			return nil, fmt.Errorf("dockerx: invalid tcp host %q", host)
		}
		return &Client{http: newTCPClient(), base: strings.TrimSuffix(base, "/"), host: host}, nil

	case strings.HasPrefix(host, "http://"), strings.HasPrefix(host, "https://"):
		u, err := url.Parse(host)
		if err != nil || u.Host == "" {
			return nil, fmt.Errorf("dockerx: invalid host %q", host)
		}
		return &Client{http: newTCPClient(), base: strings.TrimSuffix(host, "/"), host: host}, nil

	case strings.HasPrefix(host, "npipe://"):
		return nil, fmt.Errorf("dockerx: npipe transport is not supported; point CLOUDIF_DOCKER_HOST at tcp://127.0.0.1:2375")

	default:
		return nil, fmt.Errorf("dockerx: unsupported docker host %q", host)
	}
}

func newTCPClient() *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			MaxIdleConns:          4,
			MaxIdleConnsPerHost:   4,
			IdleConnTimeout:       30 * time.Second,
			ResponseHeaderTimeout: 30 * time.Second,
		},
	}
}

// Host returns the configured host string (never contains credentials here).
func (c *Client) Host() string { return c.host }

// Ping implements engine.Engine.
func (c *Client) Ping(ctx context.Context) error {
	return c.do(ctx, "ping", http.MethodGet, "/_ping", nil, nil)
}

// ImageInspect implements engine.Engine.
func (c *Client) ImageInspect(ctx context.Context, ref string) (engine.ImageInfo, error) {
	var out struct {
		ID     string `json:"Id"`
		Config *struct {
			User string `json:"User"`
		} `json:"Config"`
	}
	path := "/images/" + url.PathEscape(ref) + "/json"
	if err := c.doRetry(ctx, "image_inspect", http.MethodGet, path, &out); err != nil {
		return engine.ImageInfo{}, err
	}
	info := engine.ImageInfo{ID: out.ID}
	if out.Config != nil {
		info.User = out.Config.User
	}
	return info, nil
}

// ContainerInspect implements engine.Engine.
func (c *Client) ContainerInspect(ctx context.Context, name string) (engine.ContainerInfo, error) {
	var out struct {
		ID      string `json:"Id"`
		Name    string `json:"Name"`
		Created string `json:"Created"`
		State   struct {
			Running bool `json:"Running"`
		} `json:"State"`
		Config struct {
			Labels map[string]string `json:"Labels"`
		} `json:"Config"`
		NetworkSettings struct {
			Networks map[string]struct {
				IPAddress string   `json:"IPAddress"`
				Aliases   []string `json:"Aliases"`
			} `json:"Networks"`
		} `json:"NetworkSettings"`
	}
	path := "/containers/" + url.PathEscape(name) + "/json"
	if err := c.doRetry(ctx, "container_inspect", http.MethodGet, path, &out); err != nil {
		return engine.ContainerInfo{}, err
	}
	info := engine.ContainerInfo{
		ID:       out.ID,
		Name:     strings.TrimPrefix(out.Name, "/"),
		Running:  out.State.Running,
		Labels:   out.Config.Labels,
		Networks: make(map[string]engine.NetworkEndpoint, len(out.NetworkSettings.Networks)),
	}
	if t, err := time.Parse(time.RFC3339Nano, out.Created); err == nil {
		info.CreatedAt = t
	}
	for netName, ep := range out.NetworkSettings.Networks {
		info.Networks[netName] = engine.NetworkEndpoint{
			IPAddress: ep.IPAddress,
			Aliases:   append([]string(nil), ep.Aliases...),
		}
	}
	return info, nil
}

// ListContainers implements engine.ContainerLister. labels is an AND filter:
// every key=value pair must match. The result includes stopped containers
// (`all=1`) so a crash before `start` is still visible to the reconciler.
func (c *Client) ListContainers(ctx context.Context, labels map[string]string) ([]engine.ContainerSummary, error) {
	filter := map[string][]string{}
	for k, v := range labels {
		filter["label"] = append(filter["label"], k+"="+v)
	}
	rawFilter, err := json.Marshal(filter)
	if err != nil {
		return nil, fmt.Errorf("docker container_list: encode filter: %w", err)
	}
	path := "/containers/json?all=1&filters=" + url.QueryEscape(string(rawFilter))
	var out []struct {
		ID      string            `json:"Id"`
		Names   []string          `json:"Names"`
		Created int64             `json:"Created"`
		Labels  map[string]string `json:"Labels"`
	}
	if err := c.doRetry(ctx, "container_list", http.MethodGet, path, &out); err != nil {
		return nil, err
	}
	items := make([]engine.ContainerSummary, 0, len(out))
	for _, item := range out {
		name := ""
		if len(item.Names) > 0 {
			name = strings.TrimPrefix(item.Names[0], "/")
		}
		items = append(items, engine.ContainerSummary{
			ID:        item.ID,
			Name:      name,
			CreatedAt: time.Unix(item.Created, 0),
			Labels:    item.Labels,
		})
	}
	return items, nil
}

// ContainerRemove implements engine.Engine. A missing container is not an
// error: Python runs `docker rm -f` and ignores the exit code.
func (c *Client) ContainerRemove(ctx context.Context, name string, force bool) error {
	path := "/containers/" + url.PathEscape(name)
	if force {
		path += "?force=1"
	}
	err := c.do(ctx, "container_remove", http.MethodDelete, path, nil, nil)
	if err != nil && errors.Is(err, engine.ErrNotFound) {
		return nil
	}
	return err
}

// ContainerCreate implements engine.Engine.
func (c *Client) ContainerCreate(ctx context.Context, spec engine.ContainerSpec) (string, error) {
	body := map[string]any{
		"Image": spec.Image,
		"User":  spec.User,
		"HostConfig": map[string]any{
			"ReadonlyRootfs": spec.ReadOnly,
			"Memory":         spec.MemoryBytes,
			"PidsLimit":      spec.PidsLimit,
			"CapDrop":        spec.CapDrop,
			"SecurityOpt":    spec.SecurityOpt,
			"Tmpfs":          spec.Tmpfs,
		},
	}
	if len(spec.Labels) > 0 {
		body["Labels"] = spec.Labels
	}
	path := "/containers/create?name=" + url.QueryEscape(spec.Name)
	var out struct {
		ID string `json:"Id"`
	}
	if err := c.do(ctx, "container_create", http.MethodPost, path, body, &out); err != nil {
		return "", err
	}
	return out.ID, nil
}

// ContainerStart implements engine.Engine.
func (c *Client) ContainerStart(ctx context.Context, name string) error {
	path := "/containers/" + url.PathEscape(name) + "/start"
	return c.do(ctx, "container_start", http.MethodPost, path, nil, nil)
}

// NetworkConnect implements engine.Engine.
func (c *Client) NetworkConnect(ctx context.Context, network, container string, aliases []string) error {
	body := map[string]any{"Container": container}
	if len(aliases) > 0 {
		body["EndpointConfig"] = map[string]any{"Aliases": aliases}
	}
	path := "/networks/" + url.PathEscape(network) + "/connect"
	return c.do(ctx, "network_connect", http.MethodPost, path, body, nil)
}

// NetworkDisconnect implements engine.Engine.
func (c *Client) NetworkDisconnect(ctx context.Context, network, container string) error {
	body := map[string]any{"Container": container, "Force": false}
	path := "/networks/" + url.PathEscape(network) + "/disconnect"
	return c.do(ctx, "network_disconnect", http.MethodPost, path, body, nil)
}

func (c *Client) do(ctx context.Context, op, method, path string, body any, out any) error {
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("docker %s: encode request: %w", op, err)
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, reader)
	if err != nil {
		return fmt.Errorf("docker %s: build request: %w", op, err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("docker %s: %w", op, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
	if err != nil {
		return fmt.Errorf("docker %s: read response: %w", op, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return &APIError{Op: op, Status: resp.StatusCode, Message: errorMessage(raw)}
	}
	if out != nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			return fmt.Errorf("docker %s: decode response: %w", op, err)
		}
	}
	return nil
}

// doRetry is used for read-only calls only.
func (c *Client) doRetry(ctx context.Context, op, method, path string, out any) error {
	backoff := []time.Duration{100 * time.Millisecond, 300 * time.Millisecond}
	var err error
	for attempt := 0; ; attempt++ {
		err = c.do(ctx, op, method, path, nil, out)
		if err == nil {
			return nil
		}
		if attempt >= len(backoff) || !retryable(err) {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(backoff[attempt]):
		}
	}
}

func retryable(err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr.Status >= 500
	}
	// Transport errors (connection reset, EOF, refused) are worth retrying for
	// a read. A malformed request is not: keep the retry surface narrow.
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr)
}

func errorMessage(raw []byte) string {
	var payload struct {
		Message string `json:"message"`
	}
	if err := json.Unmarshal(raw, &payload); err == nil && payload.Message != "" {
		return payload.Message
	}
	msg := strings.TrimSpace(string(raw))
	if len(msg) > 512 {
		msg = msg[:512]
	}
	return msg
}
