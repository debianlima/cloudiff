package preview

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
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// dockerAPIVersionFloor is the minimum Engine API the executor requires:
// Tmpfs, PidsLimit and SecurityOpt in the create body need >= 1.41, and the
// cutover gate pins >= 1.43. The actual request prefix is negotiated with the
// daemon (Docker 29 rejects clients that hardcode an older version).
const dockerAPIVersionFloor = "1.43"

const maxDockerResponseBytes = 1 << 20

// ErrImageNotFound maps Docker's 404 on image inspect to the legacy
// artifact_image_not_found error.
var ErrImageNotFound = errors.New("preview: docker image not found")

// ErrContainerNotFound maps Docker's 404 on container inspect.
var ErrContainerNotFound = errors.New("preview: docker container not found")

// ImageInfo is the subset of image inspect the executor needs.
type ImageInfo struct {
	ID   string
	User string
}

// ContainerSpec is the literal translation of the legacy docker run argv.
type ContainerSpec struct {
	Name        string
	Image       string
	User        string
	Network     string
	Readonly    bool
	Tmpfs       map[string]string
	Memory      int64
	PidsLimit   int64
	CapDrop     []string
	SecurityOpt []string
	Labels      map[string]string
}

// Docker is the effect boundary. Tests use a fake; production uses DockerAPI.
type Docker interface {
	Ping(ctx context.Context) error
	ImageInspect(ctx context.Context, imageID string) (ImageInfo, error)
	NetworkExists(ctx context.Context, name string) (bool, error)
	ContainerRemove(ctx context.Context, name string) error
	ContainerCreateStart(ctx context.Context, spec ContainerSpec) error
	ContainerRunning(ctx context.Context, name string) (bool, error)
}

// DockerHTTPError is a non-2xx response from the Engine API. Detail is
// truncated before it can reach a log line or a response.
type DockerHTTPError struct {
	Op     string
	Status int
	Detail string
}

func (e *DockerHTTPError) Error() string {
	if e.Detail == "" {
		return fmt.Sprintf("preview: docker %s: HTTP %d", e.Op, e.Status)
	}
	return fmt.Sprintf("preview: docker %s: HTTP %d: %s", e.Op, e.Status, e.Detail)
}

// DockerAPI is a dependency-free Engine API client over the Unix socket (or
// TCP for tests and remote shadows).
type DockerAPI struct {
	base   *url.URL
	client *http.Client
	query  time.Duration
	create time.Duration

	mu      sync.Mutex
	version string
}

// NewDockerAPI parses endpoint as unix:///path, tcp://host:port, http:// or
// https://. Contexts carry the per-operation deadlines.
func NewDockerAPI(endpoint string, queryTimeout, createTimeout time.Duration) (*DockerAPI, error) {
	ep := strings.TrimSpace(endpoint)
	if ep == "" {
		ep = DefaultDockerEndpoint
	}
	if queryTimeout <= 0 || createTimeout <= 0 {
		return nil, errors.New("preview: docker timeouts must be positive")
	}

	var (
		base      *url.URL
		transport *http.Transport
	)
	switch {
	case strings.HasPrefix(ep, "unix://"):
		path := strings.TrimPrefix(ep, "unix://")
		if path == "" {
			return nil, fmt.Errorf("preview: invalid Docker endpoint %q", ep)
		}
		transport = &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				dialer := &net.Dialer{Timeout: 10 * time.Second}
				return dialer.DialContext(ctx, "unix", path)
			},
			MaxIdleConns:      8,
			IdleConnTimeout:   90 * time.Second,
			DisableKeepAlives: false,
		}
		base = &url.URL{Scheme: "http", Host: "docker"}
	case strings.HasPrefix(ep, "tcp://"):
		transport = &http.Transport{
			DialContext:     (&net.Dialer{Timeout: 10 * time.Second}).DialContext,
			MaxIdleConns:    8,
			IdleConnTimeout: 90 * time.Second,
		}
		base = &url.URL{Scheme: "http", Host: strings.TrimPrefix(ep, "tcp://")}
	case strings.HasPrefix(ep, "http://"), strings.HasPrefix(ep, "https://"):
		u, err := url.Parse(ep)
		if err != nil || u.Host == "" {
			return nil, fmt.Errorf("preview: invalid Docker endpoint %q", ep)
		}
		u.Path = strings.TrimRight(u.Path, "/")
		transport = http.DefaultTransport.(*http.Transport).Clone()
		base = u
	default:
		return nil, fmt.Errorf("preview: unsupported Docker endpoint %q", ep)
	}

	return &DockerAPI{
		base:   base,
		client: &http.Client{Transport: transport},
		query:  queryTimeout,
		create: createTimeout,
	}, nil
}

// Ping checks the daemon for /readyz without touching any container state.
func (d *DockerAPI) Ping(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, d.query)
	defer cancel()
	status, _, err := d.do(ctx, "ping", http.MethodGet, "/_ping", nil)
	if err != nil {
		return err
	}
	if status/100 != 2 {
		return &DockerHTTPError{Op: "ping", Status: status}
	}
	// Readiness includes the API floor: a daemon too old to serve the
	// negotiated version must not receive creates.
	_, err = d.apiVersion(ctx)
	return err
}

// ImageInspect returns Config.User so the service can prove the image is
// rootless before creating a container.
func (d *DockerAPI) ImageInspect(ctx context.Context, imageID string) (ImageInfo, error) {
	ctx, cancel := context.WithTimeout(ctx, d.query)
	defer cancel()
	status, body, err := d.do(ctx, "image_inspect", http.MethodGet, "/images/"+url.PathEscape(imageID)+"/json", nil)
	if err != nil {
		return ImageInfo{}, err
	}
	if status == http.StatusNotFound {
		return ImageInfo{}, ErrImageNotFound
	}
	if status/100 != 2 {
		return ImageInfo{}, &DockerHTTPError{Op: "image_inspect", Status: status, Detail: truncateDetail(body)}
	}
	var payload struct {
		ID     string `json:"Id"`
		Config *struct {
			User string `json:"User"`
		} `json:"Config"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return ImageInfo{}, fmt.Errorf("preview: docker image_inspect: decode: %w", err)
	}
	info := ImageInfo{ID: payload.ID}
	if payload.Config != nil {
		info.User = payload.Config.User
	}
	return info, nil
}

// NetworkExists verifies the publication network before any create. This is
// the network_not_found case the migration docs require to be explicit.
func (d *DockerAPI) NetworkExists(ctx context.Context, name string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, d.query)
	defer cancel()
	status, body, err := d.do(ctx, "network_inspect", http.MethodGet, "/networks/"+url.PathEscape(name), nil)
	if err != nil {
		return false, err
	}
	switch {
	case status == http.StatusNotFound:
		return false, nil
	case status/100 == 2:
		return true, nil
	default:
		return false, &DockerHTTPError{Op: "network_inspect", Status: status, Detail: truncateDetail(body)}
	}
}

// ContainerRemove force-removes by name. A missing container is success, as
// in the legacy docker rm -f whose stderr was discarded.
func (d *DockerAPI) ContainerRemove(ctx context.Context, name string) error {
	ctx, cancel := context.WithTimeout(ctx, d.query)
	defer cancel()
	status, body, err := d.do(ctx, "container_remove", http.MethodDelete, "/containers/"+url.PathEscape(name)+"?force=1", nil)
	if err != nil {
		return err
	}
	if status == http.StatusNotFound || status/100 == 2 {
		return nil
	}
	return &DockerHTTPError{Op: "container_remove", Status: status, Detail: truncateDetail(body)}
}

// ContainerCreateStart is the API equivalent of:
//
//	docker run -d --name NAME --network NET --read-only --user 65532:65532 \
//	  --tmpfs /tmp:rw,noexec,nosuid,size=16m,mode=1777 --memory 128m \
//	  --pids-limit 128 --cap-drop ALL --security-opt no-new-privileges IMAGE
func (d *DockerAPI) ContainerCreateStart(ctx context.Context, spec ContainerSpec) error {
	payload := containerCreateConfig{
		Image:  spec.Image,
		User:   spec.User,
		Labels: spec.Labels,
		HostConfig: hostConfig{
			NetworkMode:    spec.Network,
			ReadonlyRootfs: spec.Readonly,
			Tmpfs:          spec.Tmpfs,
			Memory:         spec.Memory,
			PidsLimit:      spec.PidsLimit,
			CapDrop:        spec.CapDrop,
			SecurityOpt:    spec.SecurityOpt,
			RestartPolicy:  restartPolicy{Name: "no"},
		},
	}
	status, body, err := d.do(ctx, "container_create", http.MethodPost,
		"/containers/create?name="+url.QueryEscape(spec.Name), payload)
	if err != nil {
		return err
	}
	if status/100 != 2 {
		return &DockerHTTPError{Op: "container_create", Status: status, Detail: truncateDetail(body)}
	}
	var created struct {
		ID string `json:"Id"`
	}
	if err := json.Unmarshal(body, &created); err != nil || created.ID == "" {
		return fmt.Errorf("preview: docker container_create: missing container id")
	}

	status, body, err = d.do(ctx, "container_start", http.MethodPost, "/containers/"+url.PathEscape(created.ID)+"/start", nil)
	if err != nil {
		return err
	}
	if status/100 != 2 {
		return &DockerHTTPError{Op: "container_start", Status: status, Detail: truncateDetail(body)}
	}
	return nil
}

// Version returns the negotiated Engine API version (the maximum advertised
// by the daemon, never below dockerAPIVersionFloor).
func (d *DockerAPI) Version(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, d.query)
	defer cancel()
	return d.apiVersion(ctx)
}

// apiVersion negotiates once and caches the daemon's advertised version.
func (d *DockerAPI) apiVersion(ctx context.Context) (string, error) {
	d.mu.Lock()
	if d.version != "" {
		version := d.version
		d.mu.Unlock()
		return version, nil
	}
	d.mu.Unlock()

	version, err := d.negotiate(ctx)
	if err != nil {
		return "", err
	}
	d.mu.Lock()
	if d.version == "" {
		d.version = version
	}
	version = d.version
	d.mu.Unlock()
	return version, nil
}

func (d *DockerAPI) negotiate(ctx context.Context) (string, error) {
	status, body, err := d.send(ctx, "version", http.MethodGet, "/version", "", nil)
	if err != nil {
		return "", err
	}
	if status/100 != 2 {
		return "", &DockerHTTPError{Op: "version", Status: status, Detail: truncateDetail(body)}
	}
	var payload struct {
		APIVersion    string `json:"ApiVersion"`
		MinAPIVersion string `json:"MinAPIVersion"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return "", fmt.Errorf("preview: docker version: decode: %w", err)
	}
	if payload.APIVersion == "" {
		return "", errors.New("preview: docker version: empty ApiVersion")
	}
	if !apiVersionAtLeast(payload.APIVersion, dockerAPIVersionFloor) {
		return "", fmt.Errorf("preview: docker API %s is older than the required %s", payload.APIVersion, dockerAPIVersionFloor)
	}
	if payload.MinAPIVersion != "" && !apiVersionAtLeast(payload.APIVersion, payload.MinAPIVersion) {
		return "", fmt.Errorf("preview: docker API %s is below its own MinAPIVersion %s", payload.APIVersion, payload.MinAPIVersion)
	}
	return payload.APIVersion, nil
}

func apiVersionAtLeast(have, want string) bool {
	parse := func(value string) ([]int, bool) {
		parts := strings.Split(strings.TrimSpace(value), ".")
		out := make([]int, len(parts))
		for i, part := range parts {
			n, err := strconv.Atoi(part)
			if err != nil {
				return nil, false
			}
			out[i] = n
		}
		return out, true
	}
	a, okA := parse(have)
	b, okB := parse(want)
	if !okA || !okB || len(a) == 0 || len(b) == 0 {
		return false
	}
	for len(a) < len(b) {
		a = append(a, 0)
	}
	for len(b) < len(a) {
		b = append(b, 0)
	}
	for i := range a {
		if a[i] > b[i] {
			return true
		}
		if a[i] < b[i] {
			return false
		}
	}
	return true
}

// ContainerFacts is the subset of container inspect the shadow gate compares:
// the security envelope of the legacy docker run and the additive labels.
type ContainerFacts struct {
	Name           string
	Image          string
	User           string
	Running        bool
	ReadonlyRootfs bool
	Tmpfs          map[string]string
	Memory         int64
	PidsLimit      int64
	CapDrop        []string
	SecurityOpt    []string
	RestartPolicy  string
	NetworkMode    string
	Networks       []string
	PublishedPorts int
	Labels         map[string]string
}

// ContainerInspect returns the fields a cutover/shadow check needs. It is not
// part of the Docker interface used by the service.
func (d *DockerAPI) ContainerInspect(ctx context.Context, name string) (ContainerFacts, error) {
	ctx, cancel := context.WithTimeout(ctx, d.query)
	defer cancel()
	status, body, err := d.do(ctx, "container_inspect", http.MethodGet, "/containers/"+url.PathEscape(name)+"/json", nil)
	if err != nil {
		return ContainerFacts{}, err
	}
	if status == http.StatusNotFound {
		return ContainerFacts{}, ErrContainerNotFound
	}
	if status/100 != 2 {
		return ContainerFacts{}, &DockerHTTPError{Op: "container_inspect", Status: status, Detail: truncateDetail(body)}
	}
	var payload struct {
		Name   string `json:"Name"`
		Config *struct {
			Image  string            `json:"Image"`
			User   string            `json:"User"`
			Labels map[string]string `json:"Labels"`
		} `json:"Config"`
		HostConfig *struct {
			ReadonlyRootfs bool              `json:"ReadonlyRootfs"`
			Tmpfs          map[string]string `json:"Tmpfs"`
			Memory         int64             `json:"Memory"`
			PidsLimit      int64             `json:"PidsLimit"`
			CapDrop        []string          `json:"CapDrop"`
			SecurityOpt    []string          `json:"SecurityOpt"`
			NetworkMode    string            `json:"NetworkMode"`
			RestartPolicy  struct {
				Name string `json:"Name"`
			} `json:"RestartPolicy"`
			PortBindings map[string][]struct {
				HostIP   string `json:"HostIp"`
				HostPort string `json:"HostPort"`
			} `json:"PortBindings"`
		} `json:"HostConfig"`
		State struct {
			Running bool `json:"Running"`
		} `json:"State"`
		NetworkSettings struct {
			Networks map[string]json.RawMessage `json:"Networks"`
		} `json:"NetworkSettings"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return ContainerFacts{}, fmt.Errorf("preview: docker container_inspect: decode: %w", err)
	}
	facts := ContainerFacts{Name: strings.TrimPrefix(payload.Name, "/"), Running: payload.State.Running}
	if payload.Config != nil {
		facts.Image = payload.Config.Image
		facts.User = strings.TrimSpace(payload.Config.User)
		facts.Labels = payload.Config.Labels
	}
	if payload.HostConfig != nil {
		facts.ReadonlyRootfs = payload.HostConfig.ReadonlyRootfs
		facts.Tmpfs = payload.HostConfig.Tmpfs
		facts.Memory = payload.HostConfig.Memory
		facts.PidsLimit = payload.HostConfig.PidsLimit
		facts.CapDrop = append([]string(nil), payload.HostConfig.CapDrop...)
		facts.SecurityOpt = append([]string(nil), payload.HostConfig.SecurityOpt...)
		facts.NetworkMode = payload.HostConfig.NetworkMode
		facts.RestartPolicy = payload.HostConfig.RestartPolicy.Name
		for _, bindings := range payload.HostConfig.PortBindings {
			facts.PublishedPorts += len(bindings)
		}
	}
	for network := range payload.NetworkSettings.Networks {
		facts.Networks = append(facts.Networks, network)
	}
	sort.Strings(facts.Networks)
	return facts, nil
}

// ContainerRunning reports State.Running for GET /v1/previews/{id}. A missing
// container reads as not running; the legacy code would have raised.
func (d *DockerAPI) ContainerRunning(ctx context.Context, name string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, d.query)
	defer cancel()
	status, body, err := d.do(ctx, "container_inspect", http.MethodGet, "/containers/"+url.PathEscape(name)+"/json", nil)
	if err != nil {
		return false, err
	}
	if status == http.StatusNotFound {
		return false, nil
	}
	if status/100 != 2 {
		return false, &DockerHTTPError{Op: "container_inspect", Status: status, Detail: truncateDetail(body)}
	}
	var payload struct {
		State struct {
			Running bool `json:"Running"`
		} `json:"State"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return false, fmt.Errorf("preview: docker container_inspect: decode: %w", err)
	}
	return payload.State.Running, nil
}

type containerCreateConfig struct {
	Image      string            `json:"Image"`
	User       string            `json:"User,omitempty"`
	Labels     map[string]string `json:"Labels,omitempty"`
	HostConfig hostConfig        `json:"HostConfig"`
}

type hostConfig struct {
	NetworkMode    string            `json:"NetworkMode"`
	ReadonlyRootfs bool              `json:"ReadonlyRootfs"`
	Tmpfs          map[string]string `json:"Tmpfs,omitempty"`
	Memory         int64             `json:"Memory,omitempty"`
	PidsLimit      int64             `json:"PidsLimit,omitempty"`
	CapDrop        []string          `json:"CapDrop,omitempty"`
	SecurityOpt    []string          `json:"SecurityOpt,omitempty"`
	RestartPolicy  restartPolicy     `json:"RestartPolicy"`
}

type restartPolicy struct {
	Name string `json:"Name"`
}

func (d *DockerAPI) do(ctx context.Context, op, method, path string, payload any) (int, []byte, error) {
	apiPath, rawQuery := path, ""
	if i := strings.IndexByte(path, '?'); i >= 0 {
		apiPath, rawQuery = path[:i], path[i+1:]
	}
	prefix := ""
	// /_ping and /version are served unversioned by the Engine API.
	if apiPath != "/_ping" && apiPath != "/version" {
		version, err := d.apiVersion(ctx)
		if err != nil {
			return 0, nil, err
		}
		prefix = "/v" + version
	}
	return d.send(ctx, op, method, prefix+apiPath, rawQuery, payload)
}

func (d *DockerAPI) send(ctx context.Context, op, method, apiPath, rawQuery string, payload any) (int, []byte, error) {
	var reader io.Reader
	if payload != nil {
		encoded, err := json.Marshal(payload)
		if err != nil {
			return 0, nil, fmt.Errorf("preview: docker %s: encode: %w", op, err)
		}
		reader = bytes.NewReader(encoded)
	}

	u := *d.base
	u.Path = strings.TrimRight(u.Path, "/") + apiPath
	u.RawQuery = rawQuery

	req, err := http.NewRequestWithContext(ctx, method, u.String(), reader)
	if err != nil {
		return 0, nil, fmt.Errorf("preview: docker %s: request: %w", op, err)
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")

	resp, err := d.client.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("preview: docker %s: %w", op, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxDockerResponseBytes))
	if err != nil {
		return resp.StatusCode, nil, fmt.Errorf("preview: docker %s: read: %w", op, err)
	}
	return resp.StatusCode, body, nil
}

func truncateDetail(body []byte) string {
	s := strings.TrimSpace(string(body))
	if len(s) > 200 {
		s = s[:200]
	}
	return s
}
