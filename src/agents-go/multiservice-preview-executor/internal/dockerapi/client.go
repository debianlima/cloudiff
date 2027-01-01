// Package dockerapi is a minimal Docker Engine HTTP client covering only the
// operations the preview executor performs. It speaks the Engine API over a
// unix socket (or a tcp/http DOCKER_HOST) with context deadlines, replacing
// the legacy subprocess calls to the docker CLI.
package dockerapi

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"cloudiff.local/agents/multiservice-preview-executor/internal/engine"
)

const maxResponseBytes = 4 << 20

// APIError is a non-2xx Docker Engine response.
type APIError struct {
	Status  int
	Message string
}

// Error implements error.
func (e *APIError) Error() string {
	if e.Message == "" {
		return fmt.Sprintf("docker api: status %d", e.Status)
	}
	return fmt.Sprintf("docker api: status %d: %s", e.Status, e.Message)
}

// Client implements engine.Engine over the Docker Engine HTTP API.
type Client struct {
	http *http.Client
	base string
}

// New builds a client for a Docker host. Supported forms:
//
//	unix:///var/run/docker.sock   (default when host is empty)
//	tcp://127.0.0.1:2375
//	http://127.0.0.1:2375
//	https://docker.example:2376
func New(host string) (*Client, error) {
	host = strings.TrimSpace(host)
	if host == "" {
		host = "unix:///var/run/docker.sock"
	}
	transport := &http.Transport{
		Proxy:             nil,
		DisableKeepAlives: false,
	}
	switch {
	case strings.HasPrefix(host, "unix://"):
		socket := strings.TrimPrefix(host, "unix://")
		if socket == "" {
			return nil, errors.New("dockerapi: empty unix socket path")
		}
		dialer := &net.Dialer{Timeout: 5 * time.Second}
		transport.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, "unix", socket)
		}
		return &Client{http: &http.Client{Transport: transport}, base: "http://docker"}, nil
	case strings.HasPrefix(host, "tcp://"):
		host = "http://" + strings.TrimPrefix(host, "tcp://")
	case strings.HasPrefix(host, "http://"), strings.HasPrefix(host, "https://"):
	default:
		return nil, fmt.Errorf("dockerapi: unsupported DOCKER_HOST %q", host)
	}
	if _, err := url.Parse(host); err != nil {
		return nil, fmt.Errorf("dockerapi: invalid DOCKER_HOST: %w", err)
	}
	// Never route daemon traffic through HTTP_PROXY/HTTPS_PROXY: Docker is a
	// local control plane, not a web origin.
	return &Client{http: &http.Client{Transport: transport}, base: strings.TrimRight(host, "/")}, nil
}

// Ping implements engine.Engine.
func (c *Client) Ping(ctx context.Context) error {
	return c.do(ctx, http.MethodGet, "/_ping", nil, nil)
}

// InspectImage implements engine.Engine.
func (c *Client) InspectImage(ctx context.Context, ref string) (engine.ImageInfo, error) {
	var data struct {
		ID          string   `json:"Id"`
		RepoDigests []string `json:"RepoDigests"`
		Config      struct {
			User   string            `json:"User"`
			Labels map[string]string `json:"Labels"`
		} `json:"Config"`
	}
	if err := c.do(ctx, http.MethodGet, "/images/"+url.PathEscape(ref)+"/json", nil, &data); err != nil {
		if isStatus(err, http.StatusNotFound) {
			return engine.ImageInfo{}, engine.ErrNotFound
		}
		return engine.ImageInfo{}, err
	}
	return engine.ImageInfo{
		ID:          data.ID,
		User:        data.Config.User,
		Labels:      data.Config.Labels,
		RepoDigests: data.RepoDigests,
	}, nil
}

// CreateNetwork implements engine.Engine.
func (c *Client) CreateNetwork(ctx context.Context, name string, labels map[string]string) error {
	body := map[string]any{
		"Name":           name,
		"Driver":         "bridge",
		"Internal":       true,
		"CheckDuplicate": true,
		"Labels":         labels,
	}
	err := c.do(ctx, http.MethodPost, "/networks/create", body, nil)
	if err == nil {
		return nil
	}
	// Recovery path: a replay after a crash can find its own network. Reuse it
	// only when the preview label matches, otherwise surface the original error.
	if isStatus(err, http.StatusConflict) || strings.Contains(strings.ToLower(err.Error()), "already exists") {
		ok, inspectErr := c.networkHasLabels(ctx, name, labels)
		if inspectErr == nil && ok {
			return nil
		}
	}
	return err
}

func (c *Client) networkHasLabels(ctx context.Context, name string, expected map[string]string) (bool, error) {
	var data struct {
		Labels map[string]string `json:"Labels"`
	}
	if err := c.do(ctx, http.MethodGet, "/networks/"+url.PathEscape(name), nil, &data); err != nil {
		return false, err
	}
	for key, want := range expected {
		if data.Labels[key] != want {
			return false, nil
		}
	}
	return true, nil
}

// CreateAndStartContainer implements engine.Engine.
func (c *Client) CreateAndStartContainer(ctx context.Context, spec engine.ContainerSpec) (string, error) {
	portKey := strconv.Itoa(spec.ContainerPort) + "/tcp"
	pids := int64(256)
	body := map[string]any{
		"Image":  spec.ImageID,
		"Labels": spec.Labels,
		"ExposedPorts": map[string]any{
			portKey: map[string]any{},
		},
		"HostConfig": map[string]any{
			"NetworkMode":    spec.Network,
			"ReadonlyRootfs": true,
			"Tmpfs": map[string]string{
				"/tmp": "rw,noexec,nosuid,size=64m",
			},
			"CapDrop":      []string{"ALL"},
			"SecurityOpt":  []string{"no-new-privileges"},
			"PidsLimit":    pids,
			"Memory":       int64(512 << 20),
			"NanoCpus":     int64(1_000_000_000),
			"PortBindings": map[string]any{portKey: []map[string]string{{"HostIp": "127.0.0.1", "HostPort": ""}}},
			"RestartPolicy": map[string]string{
				"Name": "no",
			},
		},
		"NetworkingConfig": map[string]any{
			"EndpointsConfig": map[string]any{
				spec.Network: map[string]any{"Aliases": []string{spec.Alias}},
			},
		},
	}
	var created struct {
		ID string `json:"Id"`
	}
	path := "/containers/create?name=" + url.QueryEscape(spec.Name)
	if err := c.do(ctx, http.MethodPost, path, body, &created); err != nil {
		return "", err
	}
	if created.ID == "" {
		return "", errors.New("dockerapi: container create returned no id")
	}
	if err := c.do(ctx, http.MethodPost, "/containers/"+url.PathEscape(created.ID)+"/start", nil, nil); err != nil {
		// Best effort: never leave a created-but-not-started container behind.
		cleanupCtx, cancelCleanup := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancelCleanup()
		_ = c.do(cleanupCtx, http.MethodDelete, "/containers/"+url.PathEscape(created.ID)+"?force=1", nil, nil)
		return "", err
	}
	return created.ID, nil
}

// containerInspect is the subset of GET /containers/{id}/json the executor
// reads, shared by both inspect surfaces.
type containerInspect struct {
	ID    string `json:"Id"`
	Name  string `json:"Name"`
	Image string `json:"Image"`
	State struct {
		Running bool `json:"Running"`
	} `json:"State"`
	Config struct {
		Labels map[string]string `json:"Labels"`
	} `json:"Config"`
	NetworkSettings struct {
		Ports map[string][]struct {
			HostIP   string `json:"HostIp"`
			HostPort string `json:"HostPort"`
		} `json:"Ports"`
		Networks map[string]struct{} `json:"Networks"`
	} `json:"NetworkSettings"`
}

func (c *Client) inspectContainer(ctx context.Context, name string) (containerInspect, error) {
	var data containerInspect
	err := c.do(ctx, http.MethodGet, "/containers/"+url.PathEscape(name)+"/json", nil, &data)
	if err != nil && isStatus(err, http.StatusNotFound) {
		return containerInspect{}, engine.ErrNotFound
	}
	return data, err
}

func containerInfoFrom(data containerInspect) engine.ContainerInfo {
	info := engine.ContainerInfo{
		ID:      data.ID,
		Name:    strings.TrimPrefix(data.Name, "/"),
		Running: data.State.Running,
		Image:   data.Image,
		Labels:  data.Config.Labels,
	}
	if len(data.NetworkSettings.Networks) > 0 {
		networks := make([]string, 0, len(data.NetworkSettings.Networks))
		for network := range data.NetworkSettings.Networks {
			networks = append(networks, network)
		}
		sort.Strings(networks)
		info.Networks = networks
	}
	return info
}

// InspectContainer implements engine.Engine.
func (c *Client) InspectContainer(ctx context.Context, name string) (engine.ContainerInfo, error) {
	data, err := c.inspectContainer(ctx, name)
	if err != nil {
		return engine.ContainerInfo{}, err
	}
	info := containerInfoFrom(data)
	for key, bindings := range data.NetworkSettings.Ports {
		if !strings.HasSuffix(key, "/tcp") {
			continue
		}
		for _, binding := range bindings {
			if binding.HostIP != "127.0.0.1" {
				continue
			}
			port, err := strconv.Atoi(binding.HostPort)
			if err != nil || port <= 0 {
				continue
			}
			info.HostPort = port
			return info, nil
		}
	}
	return info, engine.ErrPortNotAssigned
}

// InspectContainerState implements engine.Engine. Unlike InspectContainer it
// does not require a loopback port binding: a workspace bridge publishes none.
func (c *Client) InspectContainerState(ctx context.Context, name string) (engine.ContainerInfo, error) {
	data, err := c.inspectContainer(ctx, name)
	if err != nil {
		return engine.ContainerInfo{}, err
	}
	return containerInfoFrom(data), nil
}

// RunBridgeContainer implements engine.Engine. The body is the literal port of
// the u47 `docker run` flags of ensure_workspace_bridge: no published port, the
// publications network with a self alias, an unprivileged user, a read-only
// root with a tmpfs /tmp owned by that user, every capability dropped except
// NET_BIND_SERVICE (needed to listen on :80) and the rendered nginx.conf
// mounted read-only at /etc/nginx/nginx.conf.
func (c *Client) RunBridgeContainer(ctx context.Context, spec engine.BridgeContainerSpec) (string, error) {
	pids := spec.PidsLimit
	if pids <= 0 {
		pids = 128
	}
	body := map[string]any{
		"Image":  spec.ImageRef,
		"User":   spec.User,
		"Labels": spec.Labels,
		"HostConfig": map[string]any{
			"NetworkMode":    spec.Network,
			"ReadonlyRootfs": true,
			"Tmpfs":          spec.Tmpfs,
			"CapDrop":        spec.CapDrop,
			"CapAdd":         spec.CapAdd,
			"SecurityOpt":    []string{"no-new-privileges"},
			"PidsLimit":      pids,
			"Memory":         spec.MemoryBytes,
			"NanoCpus":       spec.NanoCPUs,
			"RestartPolicy":  map[string]string{"Name": spec.RestartPolicy},
		},
		"NetworkingConfig": map[string]any{
			"EndpointsConfig": map[string]any{
				spec.Network: map[string]any{"Aliases": []string{spec.NetworkAlias}},
			},
		},
	}
	if len(spec.Mounts) > 0 {
		mounts := make([]map[string]any, 0, len(spec.Mounts))
		for _, mount := range spec.Mounts {
			mounts = append(mounts, map[string]any{
				"Type":     "bind",
				"Source":   mount.Source,
				"Target":   mount.Target,
				"ReadOnly": mount.ReadOnly,
			})
		}
		body["HostConfig"].(map[string]any)["Mounts"] = mounts
	}
	var created struct {
		ID string `json:"Id"`
	}
	path := "/containers/create?name=" + url.QueryEscape(spec.Name)
	if err := c.do(ctx, http.MethodPost, path, body, &created); err != nil {
		return "", err
	}
	if created.ID == "" {
		return "", errors.New("dockerapi: container create returned no id")
	}
	if err := c.do(ctx, http.MethodPost, "/containers/"+url.PathEscape(created.ID)+"/start", nil, nil); err != nil {
		// Never leave a created-but-not-started bridge behind.
		cleanupCtx, cancelCleanup := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancelCleanup()
		_ = c.do(cleanupCtx, http.MethodDelete, "/containers/"+url.PathEscape(created.ID)+"?force=1", nil, nil)
		return "", err
	}
	return created.ID, nil
}

// ConnectNetwork implements engine.Engine (docker network connect).
func (c *Client) ConnectNetwork(ctx context.Context, network, container string) error {
	body := map[string]any{"Container": container}
	return c.do(ctx, http.MethodPost, "/networks/"+url.PathEscape(network)+"/connect", body, nil)
}

// DisconnectNetwork implements engine.Engine (docker network disconnect -f).
func (c *Client) DisconnectNetwork(ctx context.Context, network, container string) error {
	body := map[string]any{"Container": container, "Force": true}
	return c.do(ctx, http.MethodPost, "/networks/"+url.PathEscape(network)+"/disconnect", body, nil)
}

// ExecContainer implements engine.Engine. It creates a non-detached exec,
// starts it, demultiplexes the Docker stream and reports the exit code.
func (c *Client) ExecContainer(ctx context.Context, name string, argv []string) (engine.ExecResult, error) {
	var created struct {
		ID string `json:"Id"`
	}
	createBody := map[string]any{
		"AttachStdout": true,
		"AttachStderr": true,
		"Tty":          false,
		"Cmd":          argv,
	}
	if err := c.do(ctx, http.MethodPost, "/containers/"+url.PathEscape(name)+"/exec", createBody, &created); err != nil {
		if isStatus(err, http.StatusNotFound) {
			return engine.ExecResult{}, engine.ErrNotFound
		}
		return engine.ExecResult{}, err
	}
	if created.ID == "" {
		return engine.ExecResult{}, errors.New("dockerapi: exec create returned no id")
	}
	raw, err := c.doRaw(ctx, http.MethodPost, "/exec/"+url.PathEscape(created.ID)+"/start", map[string]any{"Detach": false, "Tty": false})
	if err != nil {
		return engine.ExecResult{}, err
	}
	var state struct {
		ExitCode int `json:"ExitCode"`
	}
	if err := c.do(ctx, http.MethodGet, "/exec/"+url.PathEscape(created.ID)+"/json", nil, &state); err != nil {
		return engine.ExecResult{}, err
	}
	stdout, stderr := demuxStream(raw)
	return engine.ExecResult{ExitCode: state.ExitCode, Stdout: stdout, Stderr: stderr}, nil
}

// demuxStream splits Docker's stdcopy framing. A payload that is not framed
// (a TTY exec, or an older daemon) is returned whole as stdout.
func demuxStream(raw []byte) (string, string) {
	if len(raw) < 8 || raw[1] != 0 || raw[2] != 0 || raw[3] != 0 || raw[0] > 2 {
		return string(raw), ""
	}
	var stdout, stderr []byte
	for len(raw) >= 8 {
		stream := raw[0]
		size := int(binary.BigEndian.Uint32(raw[4:8]))
		if raw[1] != 0 || raw[2] != 0 || raw[3] != 0 || stream > 2 || size < 0 || 8+size > len(raw) {
			stdout = append(stdout, raw...)
			return string(stdout), string(stderr)
		}
		payload := raw[8 : 8+size]
		switch stream {
		case 1:
			stdout = append(stdout, payload...)
		case 2:
			stderr = append(stderr, payload...)
		}
		raw = raw[8+size:]
	}
	stdout = append(stdout, raw...)
	return string(stdout), string(stderr)
}

// ListContainerNames implements engine.Engine. all mirrors docker ps -a.
func (c *Client) ListContainerNames(ctx context.Context, all bool) ([]string, error) {
	var data []struct {
		Names []string `json:"Names"`
	}
	path := "/containers/json"
	if all {
		path += "?all=1"
	}
	if err := c.do(ctx, http.MethodGet, path, nil, &data); err != nil {
		return nil, err
	}
	names := make([]string, 0, len(data))
	for _, item := range data {
		for _, name := range item.Names {
			names = append(names, strings.TrimPrefix(name, "/"))
		}
	}
	return names, nil
}

// ListBridgeContainers implements engine.Engine (docker ps -a --filter
// label=org.cloudiff.preview-workspace-bridge=true).
func (c *Client) ListBridgeContainers(ctx context.Context) ([]string, error) {
	var data []struct {
		Names []string `json:"Names"`
	}
	filters := url.QueryEscape(`{"label":["org.cloudiff.preview-workspace-bridge=true"]}`)
	if err := c.do(ctx, http.MethodGet, "/containers/json?all=1&filters="+filters, nil, &data); err != nil {
		return nil, err
	}
	names := make([]string, 0, len(data))
	for _, item := range data {
		for _, name := range item.Names {
			names = append(names, strings.TrimPrefix(name, "/"))
		}
	}
	return names, nil
}

// RemoveContainer implements engine.Engine.
func (c *Client) RemoveContainer(ctx context.Context, name string) error {
	err := c.do(ctx, http.MethodDelete, "/containers/"+url.PathEscape(name)+"?force=1", nil, nil)
	if err != nil && isStatus(err, http.StatusNotFound) {
		return nil
	}
	return err
}

// RemoveNetwork implements engine.Engine.
func (c *Client) RemoveNetwork(ctx context.Context, name string) error {
	err := c.do(ctx, http.MethodDelete, "/networks/"+url.PathEscape(name), nil, nil)
	if err != nil && isStatus(err, http.StatusNotFound) {
		return nil
	}
	return err
}

// Close implements engine.Engine.
func (c *Client) Close() error {
	if transport, ok := c.http.Transport.(*http.Transport); ok {
		transport.CloseIdleConnections()
	}
	return nil
}

func (c *Client) do(ctx context.Context, method, path string, body any, out any) error {
	raw, err := c.doRaw(ctx, method, path, body)
	if err != nil {
		return err
	}
	if out != nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			return fmt.Errorf("dockerapi: decode response: %w", err)
		}
	}
	return nil
}

// doRaw performs one Engine API call and returns the raw body. It is used by
// exec start, whose response is the multiplexed stdcopy stream rather than JSON.
func (c *Client) doRaw(ctx context.Context, method, path string, body any) ([]byte, error) {
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("dockerapi: encode request: %w", err)
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, reader)
	if err != nil {
		return nil, fmt.Errorf("dockerapi: build request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("dockerapi: %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return nil, fmt.Errorf("dockerapi: read response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &APIError{Status: resp.StatusCode, Message: extractMessage(raw)}
	}
	return raw, nil
}

func extractMessage(raw []byte) string {
	var payload struct {
		Message string `json:"message"`
	}
	if err := json.Unmarshal(raw, &payload); err == nil && payload.Message != "" {
		return trimMessage(payload.Message)
	}
	return trimMessage(strings.TrimSpace(string(raw)))
}

func trimMessage(value string) string {
	value = strings.TrimSpace(value)
	if len(value) > 500 {
		value = value[:500]
	}
	return value
}

func isStatus(err error, status int) bool {
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr.Status == status
	}
	return false
}
