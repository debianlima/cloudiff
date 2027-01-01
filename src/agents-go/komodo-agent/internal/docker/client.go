// Package docker is a read-only Docker Engine API client. The agent never
// creates, starts or stops containers; the legacy shell-out to `docker` is not
// ported. Only container listing is exposed, for status reconciliation.
package docker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"time"
)

// ErrUnavailable means no usable Docker endpoint was configured.
var ErrUnavailable = errors.New("docker: endpoint unavailable")

// Container is the subset of /containers/json used by the agent.
type Container struct {
	ID     string            `json:"Id"`
	Names  []string          `json:"Names"`
	Image  string            `json:"Image"`
	State  string            `json:"State"`
	Status string            `json:"Status"`
	Labels map[string]string `json:"Labels"`
}

// Name returns the first container name without the leading slash.
func (c Container) Name() string {
	if len(c.Names) == 0 {
		return ""
	}
	return strings.TrimPrefix(c.Names[0], "/")
}

// Health extracts the health marker Docker renders into the Status string.
func (c Container) Health() string {
	for _, marker := range []string{"(healthy)", "(unhealthy)", "(health: starting)"} {
		if strings.Contains(c.Status, marker) {
			return strings.Trim(marker, "()")
		}
	}
	return ""
}

// Client talks to the Docker Engine API.
type Client struct {
	http *http.Client
	base string
}

// NewFromEnv builds a client from DOCKER_HOST. On Windows named pipes are not
// supported by net.Dial without extra dependencies, so the client reports
// ErrUnavailable and the caller must degrade explicitly.
func NewFromEnv() (*Client, error) {
	host := strings.TrimSpace(os.Getenv("DOCKER_HOST"))
	if host == "" {
		host = "unix:///var/run/docker.sock"
	}
	return New(host)
}

// New builds a client for a DOCKER_HOST-style URL. tcp:// and http(s):// are
// accepted, as is unix://.
func New(host string) (*Client, error) {
	switch {
	case strings.HasPrefix(host, "unix://"):
		path := strings.TrimPrefix(host, "unix://")
		if path == "" {
			return nil, fmt.Errorf("%w: empty unix socket path", ErrUnavailable)
		}
		tr := &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", path)
			},
			MaxIdleConns:    4,
			IdleConnTimeout: 30 * time.Second,
		}
		return &Client{http: &http.Client{Transport: tr}, base: "http://docker"}, nil
	case strings.HasPrefix(host, "tcp://"):
		return &Client{http: &http.Client{Transport: &http.Transport{MaxIdleConns: 4}}, base: "http://" + strings.TrimPrefix(host, "tcp://")}, nil
	case strings.HasPrefix(host, "http://"), strings.HasPrefix(host, "https://"):
		return &Client{http: &http.Client{Transport: &http.Transport{MaxIdleConns: 4}}, base: strings.TrimRight(host, "/")}, nil
	case strings.HasPrefix(host, "npipe://"):
		return nil, fmt.Errorf("%w: npipe is not supported by this build", ErrUnavailable)
	default:
		return nil, fmt.Errorf("%w: unsupported DOCKER_HOST %q", ErrUnavailable, host)
	}
}

// ListContainers returns containers visible to the engine.
func (c *Client) ListContainers(ctx context.Context, all bool) ([]Container, error) {
	if c == nil {
		return nil, ErrUnavailable
	}
	u := c.base + "/containers/json"
	if all {
		u += "?all=1"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8*1024*1024+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > 8*1024*1024 {
		return nil, errors.New("docker: response too large")
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("docker: status %d", resp.StatusCode)
	}
	var out []Container
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("docker: decode containers: %w", err)
	}
	return out, nil
}

// Ping verifies the engine answers.
func (c *Client) Ping(ctx context.Context) error {
	if c == nil {
		return ErrUnavailable
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+"/_ping", nil)
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("docker: ping status %d", resp.StatusCode)
	}
	return nil
}
