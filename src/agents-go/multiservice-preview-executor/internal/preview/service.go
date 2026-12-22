// Package preview implements the multiservice preview contract: payload
// validation, hardened container creation, health probing, TTL expiry, status
// and the reverse proxy.
package preview

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"cloudiff.local/agents/multiservice-preview-executor/internal/contract"
	"cloudiff.local/agents/multiservice-preview-executor/internal/engine"
	"cloudiff.local/agents/multiservice-preview-executor/internal/state"
)

const (
	statusRunning = "running"
	statusFailed  = "failed"

	imageInspectTimeout     = 30 * time.Second
	networkCreateTimeout    = 30 * time.Second
	containerRunTimeout     = 90 * time.Second
	containerInspectTimeout = 30 * time.Second
	listContainersTimeout   = 60 * time.Second
	removeTimeout           = 30 * time.Second
	proxyTimeout            = 30 * time.Second
)

var (
	requestHeaderAllowlist = map[string]struct{}{
		"accept": {}, "accept-encoding": {}, "accept-language": {}, "content-type": {},
		"if-match": {}, "if-none-match": {}, "if-modified-since": {}, "if-unmodified-since": {},
		"range": {}, "user-agent": {},
	}
	responseHeaderAllowlist = map[string]struct{}{
		"content-type": {}, "content-encoding": {}, "cache-control": {}, "etag": {},
		"last-modified": {}, "accept-ranges": {}, "content-range": {}, "location": {}, "vary": {},
	}
	hopHeaders = map[string]struct{}{
		"connection": {}, "keep-alive": {}, "proxy-authenticate": {}, "proxy-authorization": {},
		"te": {}, "trailers": {}, "transfer-encoding": {}, "upgrade": {}, "set-cookie": {},
	}
)

// Health is the observable result of one service health probe.
type Health struct {
	OK     bool
	Status any
	Path   string
}

// Dict renders the health object used in create responses.
func (h Health) Dict() map[string]any {
	return map[string]any{"ok": h.OK, "status": h.Status, "path": h.Path}
}

// Options configures a Service.
type Options struct {
	// ProbeTimeout bounds the whole health-check phase (legacy: 75s).
	ProbeTimeout time.Duration
	// Probe overrides the HTTP prober (tests).
	Probe func(ctx context.Context, port int, path string) Health
	// Clock overrides time (tests).
	Clock func() time.Time
	// Logger defaults to slog.Default.
	Logger *slog.Logger
	// ProxyClient overrides the upstream HTTP client.
	ProxyClient *http.Client
	// StrictPayload rejects payloads that carry contract extensions this build
	// does not implement (see extensions.go). Off by default: the legacy
	// executor ignored unknown keys.
	StrictPayload bool
	// OnUnsupportedExtensions is called with the detected extension fields when
	// StrictPayload is off, so the operator can see a broker already sending
	// them before the cutover.
	OnUnsupportedExtensions func(fields []string)
	// BridgeRoot is the host directory holding one subdirectory per workspace
	// bridge (rendered nginx.conf + preview.json mapping). It defaults to the
	// legacy path (CLOUDIF_PREVIEW_WORKSPACE_BRIDGE_DIR).
	BridgeRoot string
	// BridgeHealthTimeout bounds the wait for a new bridge to answer its health
	// endpoint (legacy: 30s).
	BridgeHealthTimeout time.Duration
	// BridgeHealthInterval is the bridge health poll interval (legacy: 500ms).
	BridgeHealthInterval time.Duration
}

// Service orchestrates previews over an engine and a state store.
type Service struct {
	engine               engine.Engine
	store                state.Store
	probeTimeout         time.Duration
	probe                func(ctx context.Context, port int, path string) Health
	now                  func() time.Time
	logger               *slog.Logger
	proxy                *http.Client
	locks                *keyedLocks
	strict               bool
	onExtensions         func(fields []string)
	bridgeRoot           string
	bridgeHealthTimeout  time.Duration
	bridgeHealthInterval time.Duration
}

// New builds a Service.
func New(eng engine.Engine, store state.Store, opts Options) *Service {
	probeTimeout := opts.ProbeTimeout
	if probeTimeout <= 0 {
		probeTimeout = 75 * time.Second
	}
	probe := opts.Probe
	if probe == nil {
		probe = HTTPProbe(probeTimeout)
	}
	clock := opts.Clock
	if clock == nil {
		clock = time.Now
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	proxy := opts.ProxyClient
	if proxy == nil {
		proxy = &http.Client{
			Timeout:       proxyTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}
	}
	bridgeRoot := strings.TrimSpace(opts.BridgeRoot)
	if bridgeRoot == "" {
		bridgeRoot = DefaultWorkspaceBridgeRoot
	}
	bridgeHealthTimeout := opts.BridgeHealthTimeout
	if bridgeHealthTimeout <= 0 {
		bridgeHealthTimeout = defaultBridgeHealth
	}
	bridgeHealthInterval := opts.BridgeHealthInterval
	if bridgeHealthInterval <= 0 {
		bridgeHealthInterval = defaultBridgePoll
	}
	return &Service{
		engine:               eng,
		store:                store,
		probeTimeout:         probeTimeout,
		probe:                probe,
		now:                  clock,
		logger:               logger,
		proxy:                proxy,
		locks:                newKeyedLocks(),
		strict:               opts.StrictPayload,
		onExtensions:         opts.OnUnsupportedExtensions,
		bridgeRoot:           bridgeRoot,
		bridgeHealthTimeout:  bridgeHealthTimeout,
		bridgeHealthInterval: bridgeHealthInterval,
	}
}

// Create validates the payload, creates the internal network and the hardened
// containers, probes them and persists the preview. Replaying the same
// preview_id and plan returns the stored status with idempotent=true.
func (s *Service) Create(ctx context.Context, payload any) (map[string]any, error) {
	// Contract drift is checked before payload validation. A broker that already
	// sends a host-release extension must be refused (strict) or counted
	// (default) even when another field would fail legacy validation; otherwise
	// a changed required field could mask the extension and the cutover gate
	// would read a false "no drift". Legacy payloads are unaffected: without
	// extensions Normalize runs exactly as before.
	if fields := UnsupportedExtensions(payload); len(fields) > 0 {
		if s.strict {
			s.logger.Warn("preview payload uses unsupported contract extensions",
				"preview_id", rawPreviewID(payload), "fields", fields)
			return nil, strictExtensionError(fields)
		}
		if s.onExtensions != nil {
			s.onExtensions(fields)
		}
	}
	request, contractErr := Normalize(payload)
	if contractErr != nil {
		return nil, contractErr
	}
	unlock := s.locks.Lock(request.PreviewID)
	defer unlock()

	existing, found, err := s.store.Get(ctx, request.PreviewID)
	if err != nil {
		return nil, fmt.Errorf("preview: read state: %w", err)
	}
	if found {
		if existing.PlanDigest == request.PlanDigest && existing.Status == statusRunning {
			result, err := s.Status(ctx, request.PreviewID)
			if err != nil {
				return nil, err
			}
			// Reconciliation can flip a running preview to failed inside this
			// call. The replay is only idempotent while the stored preview is
			// still running; anything else is the conflict case of CONTRACT §4.5.
			if state, _ := result["status"].(string); state != statusRunning {
				s.logger.Warn("idempotent replay found a preview that is no longer running",
					"preview_id", request.PreviewID, "status", state)
				return nil, contract.Conflict("preview_id_conflict", "preview_id já foi usado por outro plano.", nil)
			}
			result["idempotent"] = true
			return result, nil
		}
		return nil, contract.Conflict("preview_id_conflict", "preview_id já foi usado por outro plano.", nil)
	}

	validations := make(map[string]map[string]any, len(request.Applications))
	for _, app := range request.Applications {
		validation, err := s.validateImage(ctx, request, app)
		if err != nil {
			return nil, err
		}
		validations[app.Service] = validation
	}

	now := s.now().Unix()
	network := NetworkName(request.PreviewID)
	networkCtx, cancelNetwork := context.WithTimeout(ctx, networkCreateTimeout)
	err = s.engine.CreateNetwork(networkCtx, network, map[string]string{"org.cloudiff.preview": request.PreviewID})
	cancelNetwork()
	if err != nil {
		return nil, s.dockerFailure([]string{"network", "create", "--internal"}, err)
	}
	// A crashed attempt can leave containers behind. They are uniquely named
	// per preview, so removing them before recreating is safe and prevents
	// name conflicts on retry.
	s.removePreviewContainers(ctx, request.PreviewID)

	services := make([]state.Service, 0, len(request.Applications))
	for _, app := range request.Applications {
		service, err := s.createContainer(ctx, request, app, network, validations[app.Service])
		if err != nil {
			s.cleanupResources(ctx, request.PreviewID)
			s.persistFailed(ctx, request, err, now)
			return nil, err
		}
		services = append(services, service)
	}

	health := s.probeAll(ctx, services)
	failed := map[string]any{}
	for name, item := range health {
		dict, _ := item.(map[string]any)
		if ok, _ := dict["ok"].(bool); !ok {
			failed[name] = dict
		}
	}
	if len(failed) > 0 {
		contractErr := contract.NewError("preview_healthcheck_failed", "Um ou mais serviços não ficaram prontos.", 409, failed)
		s.cleanupResources(ctx, request.PreviewID)
		s.persistFailed(ctx, request, contractErr, now)
		return nil, contractErr
	}

	expires := now + int64(request.TTLSeconds)
	row := state.Preview{
		PreviewID:      request.PreviewID,
		ProjectSlug:    request.ProjectSlug,
		BuildJobID:     request.BuildJobID,
		PlanDigest:     request.PlanDigest,
		ConfigRevision: request.ConfigRevision,
		ArchiveSHA256:  request.ArchiveSHA256,
		Status:         statusRunning,
		Services:       services,
		Routes:         request.Routes,
		Error:          map[string]any{},
		CreatedAt:      now,
		ExpiresAt:      expires,
		UpdatedAt:      now,
	}
	if err := s.store.Put(ctx, row); err != nil {
		s.cleanupResources(ctx, request.PreviewID)
		return nil, fmt.Errorf("preview: persist state: %w", err)
	}
	return createResponse(request, services, health, now, expires), nil
}

func (s *Service) createContainer(ctx context.Context, request *Request, app Application, network string, validation map[string]any) (state.Service, error) {
	name := ContainerName(request.PreviewID, app.Service)
	spec := engine.ContainerSpec{
		Name:          name,
		ImageID:       app.ImageID,
		Network:       network,
		Alias:         app.Service,
		ContainerPort: app.Port,
		Labels: map[string]string{
			"org.cloudiff.preview": request.PreviewID,
			"org.cloudiff.service": app.Service,
		},
	}
	runCtx, cancelRun := context.WithTimeout(ctx, containerRunTimeout)
	containerID, err := s.engine.CreateAndStartContainer(runCtx, spec)
	cancelRun()
	if err != nil {
		return state.Service{}, s.dockerFailure([]string{"run", "-d", "--name"}, err)
	}
	inspectCtx, cancelInspect := context.WithTimeout(ctx, containerInspectTimeout)
	info, err := s.engine.InspectContainer(inspectCtx, name)
	cancelInspect()
	if err != nil {
		if errors.Is(err, engine.ErrPortNotAssigned) {
			return state.Service{}, contract.NewError("preview_port_unavailable", "A porta local do preview não foi atribuída.", 502, map[string]any{"container": name})
		}
		return state.Service{}, s.dockerFailure([]string{"inspect", name}, err)
	}
	return state.Service{
		Service:           app.Service,
		ImageID:           app.ImageID,
		ApplicationDigest: app.ApplicationDigest,
		Port:              app.Port,
		Healthcheck:       app.Healthcheck,
		ContainerName:     name,
		ContainerID:       containerID,
		HostPort:          info.HostPort,
		ImageValidation:   validation,
	}, nil
}

func (s *Service) validateImage(ctx context.Context, request *Request, app Application) (map[string]any, error) {
	inspectCtx, cancelInspect := context.WithTimeout(ctx, imageInspectTimeout)
	info, err := s.engine.InspectImage(inspectCtx, app.ImageID)
	cancelInspect()
	if err != nil {
		if errors.Is(err, engine.ErrNotFound) {
			return nil, contract.NotFound("image_not_found", "A imagem do build não existe no executor.")
		}
		return nil, s.dockerFailure([]string{"image", "inspect", app.ImageID}, err)
	}
	expected := map[string]string{
		"org.cloudiff.kind":               "application",
		"org.cloudiff.project":            request.ProjectSlug,
		"org.cloudiff.service":            app.Service,
		"org.cloudiff.config-revision":    fmt.Sprintf("%d", request.ConfigRevision),
		"org.cloudiff.archive-sha256":     request.ArchiveSHA256,
		"org.cloudiff.application-digest": app.ApplicationDigest,
	}
	mismatch := map[string]any{}
	keys := make([]string, 0, len(expected))
	for key := range expected {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		want := expected[key]
		actual, found := info.Labels[key]
		if !found || actual != want {
			var actualValue any
			if found {
				actualValue = actual
			}
			mismatch[key] = map[string]any{"expected": want, "actual": actualValue}
		}
	}
	if len(mismatch) > 0 {
		return nil, contract.NewError("image_label_mismatch", "A imagem não corresponde ao projeto, revisão ou archive aprovados.", 409, map[string]any{"service": app.Service, "mismatch": mismatch})
	}
	user := info.User
	if user == "" || user == "0" || user == "root" || user == "0:0" {
		return nil, contract.NewError("image_user_policy_failed", "A imagem do preview não pode executar como root.", 409, map[string]any{"service": app.Service, "user": user})
	}
	return map[string]any{"image_id": info.ID, "user": user, "labels": expected}, nil
}

// Status returns the stored preview, reconciling running previews against
// Docker: a missing container marks the preview failed with
// preview_container_missing.
func (s *Service) Status(ctx context.Context, previewID string) (map[string]any, error) {
	row, err := s.statusRow(ctx, previewID)
	if err != nil {
		return nil, err
	}
	return statusResponse(row), nil
}

// statusRow is the reconciled stored row behind Status, also used by the
// workspace bridge so the bridge can render the routes it just validated.
func (s *Service) statusRow(ctx context.Context, previewID string) (state.Preview, error) {
	if !contract.PreviewID.MatchString(previewID) {
		return state.Preview{}, contract.BadRequest("invalid_preview_id", "preview_id é inválido.")
	}
	row, found, err := s.store.Get(ctx, previewID)
	if err != nil {
		return state.Preview{}, fmt.Errorf("preview: read state: %w", err)
	}
	if !found {
		return state.Preview{}, contract.NotFound("preview_not_found", "Preview não encontrado.")
	}
	if row.Status == statusRunning {
		listCtx, cancelList := context.WithTimeout(ctx, listContainersTimeout)
		names, err := s.engine.ListContainerNames(listCtx, false)
		cancelList()
		if err != nil {
			return state.Preview{}, s.dockerFailure([]string{"ps", "--format", "{{.Names}}"}, err)
		}
		active := make(map[string]struct{}, len(names))
		for _, name := range names {
			active[name] = struct{}{}
		}
		missing := false
		for _, service := range row.Services {
			if _, ok := active[service.ContainerName]; !ok {
				missing = true
				break
			}
		}
		if missing {
			row.Status = statusFailed
			row.Error = map[string]any{"code": "preview_container_missing", "message": "Um container do preview não está em execução."}
			row.UpdatedAt = s.now().Unix()
			if err := s.store.Put(ctx, row); err != nil {
				return state.Preview{}, fmt.Errorf("preview: persist state: %w", err)
			}
		}
	}
	return row, nil
}

// Delete removes all containers and the network of a preview and records the
// terminal status (deleted or expired). Reconciliation against Docker is
// best effort: a transient Engine failure must not make a broken preview
// undeletable (the legacy executor also cleaned up with the daemon down).
func (s *Service) Delete(ctx context.Context, previewID, reason string) (map[string]any, error) {
	if reason == "" {
		reason = "deleted"
	}
	if _, err := s.Status(ctx, previewID); err != nil {
		var contractErr *contract.Error
		if errors.As(err, &contractErr) && contractErr.Status < 500 {
			// invalid_preview_id / preview_not_found are client errors.
			return nil, err
		}
		s.logger.Warn("preview delete: reconciliation failed, cleaning up anyway",
			"preview_id", previewID, "error", err)
	}
	cleanup := s.cleanupResources(ctx, previewID)
	row, found, err := s.store.Get(ctx, previewID)
	if err != nil {
		return nil, fmt.Errorf("preview: read state: %w", err)
	}
	if !found {
		return nil, contract.NotFound("preview_not_found", "Preview não encontrado.")
	}
	now := s.now().Unix()
	row.Status = reason
	row.UpdatedAt = now
	if err := s.store.Put(ctx, row); err != nil {
		return nil, fmt.Errorf("preview: persist state: %w", err)
	}
	containersRemoved, _ := cleanup["containersRemoved"].(int)
	return map[string]any{
		"ok":                true,
		"preview_id":        previewID,
		"status":            reason,
		"containersRemoved": containersRemoved,
		"networkRemoved":    true,
		"deleted_at":        now,
	}, nil
}

// ProxyResult is one upstream response to relay.
type ProxyResult struct {
	Status int
	Header http.Header
	Body   []byte
}

// Proxy forwards a request to the preview service selected by longest route
// prefix. Preview cookies and the executor token are never forwarded.
func (s *Service) Proxy(ctx context.Context, previewID, rawPath, method string, headers http.Header, body []byte) (*ProxyResult, error) {
	if !contract.PreviewID.MatchString(previewID) {
		return nil, contract.BadRequest("invalid_preview_id", "preview_id é inválido.")
	}
	row, found, err := s.store.Get(ctx, previewID)
	if err != nil {
		return nil, fmt.Errorf("preview: read state: %w", err)
	}
	if !found || row.Status != statusRunning {
		return nil, contract.NotFound("preview_not_running", "O preview não está em execução.")
	}
	if row.ExpiresAt <= s.now().Unix() {
		if _, err := s.Delete(ctx, previewID, "expired"); err != nil {
			s.logger.Error("preview expiry cleanup failed", "preview_id", previewID, "error", err)
		}
		return nil, contract.NewError("preview_expired", "O preview expirou.", 410, nil)
	}
	path := rawPath
	query := ""
	if index := strings.Index(rawPath, "?"); index >= 0 {
		path = rawPath[:index]
		query = rawPath[index+1:]
	}
	if path == "" {
		path = "/"
	}
	service, target, contractErr := MatchRoute(row.Routes, row.Services, path)
	if contractErr != nil {
		return nil, contractErr
	}
	if service.HostPort <= 0 {
		// A container that lost its loopback binding cannot be proxied. Report
		// it as the contract error instead of building http://127.0.0.1:0.
		return nil, contract.NewError("preview_port_unavailable", "A porta local do preview não foi atribuída.", 502,
			map[string]any{"container": service.ContainerName})
	}
	if query != "" {
		target += "?" + query
	}
	var reader io.Reader
	if method != http.MethodGet && method != http.MethodHead {
		reader = bytes.NewReader(body)
	}
	proxyCtx, cancelProxy := context.WithTimeout(ctx, proxyTimeout)
	defer cancelProxy()
	request, err := http.NewRequestWithContext(proxyCtx, method, fmt.Sprintf("http://127.0.0.1:%d%s", service.HostPort, target), reader)
	if err != nil {
		return nil, fmt.Errorf("preview: build proxy request: %w", err)
	}
	for key, values := range headers {
		lower := strings.ToLower(key)
		if _, ok := requestHeaderAllowlist[lower]; !ok {
			continue
		}
		if _, ok := hopHeaders[lower]; ok {
			continue
		}
		for _, value := range values {
			request.Header.Add(key, value)
		}
	}
	request.Header.Set("X-Forwarded-Prefix", "/cloudiff/portal/preview/"+previewID)
	response, err := s.proxy.Do(request)
	if err != nil {
		return nil, fmt.Errorf("preview: upstream request failed: %w", err)
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(response.Body, contract.MaxBody+1))
	if err != nil {
		return nil, fmt.Errorf("preview: read upstream response: %w", err)
	}
	if len(raw) > contract.MaxBody {
		return nil, contract.NewError("preview_response_too_large", "A resposta do preview excede 2 MiB.", 502, nil)
	}
	result := &ProxyResult{Status: response.StatusCode, Header: http.Header{}, Body: raw}
	for key, values := range response.Header {
		lower := strings.ToLower(key)
		if _, ok := responseHeaderAllowlist[lower]; !ok {
			continue
		}
		if _, ok := hopHeaders[lower]; ok {
			continue
		}
		for _, value := range values {
			result.Header.Add(key, value)
		}
	}
	return result, nil
}

// ExpireOnce deletes every running preview whose TTL elapsed.
func (s *Service) ExpireOnce(ctx context.Context) {
	now := s.now().Unix()
	rows, err := s.store.ListExpired(ctx, now)
	if err != nil {
		s.logger.Error("preview expiry scan failed", "error", err)
		return
	}
	for _, row := range rows {
		if _, err := s.Delete(ctx, row.PreviewID, "expired"); err != nil {
			s.logger.Error("preview expiry delete failed", "preview_id", row.PreviewID, "error", err)
		}
	}
}

// RunExpiry runs the TTL loop until ctx is canceled and prunes terminal rows
// older than retention.
func (s *Service) RunExpiry(ctx context.Context, interval, retention time.Duration) {
	if interval <= 0 {
		interval = 10 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.ExpireOnce(ctx)
			if retention > 0 {
				if removed, err := s.store.PruneTerminal(ctx, s.now().Add(-retention).Unix()); err != nil {
					s.logger.Error("preview retention prune failed", "error", err)
				} else if removed > 0 {
					s.logger.Info("preview retention pruned", "removed", removed)
				}
			}
		}
	}
}

func (s *Service) probeAll(ctx context.Context, services []state.Service) map[string]any {
	results := make(map[string]any, len(services))
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, service := range services {
		service := service
		wg.Add(1)
		go func() {
			defer wg.Done()
			probeCtx, cancel := context.WithTimeout(ctx, s.probeTimeout)
			defer cancel()
			health := s.probe(probeCtx, service.HostPort, service.Healthcheck)
			mu.Lock()
			results[service.Service] = health.Dict()
			mu.Unlock()
		}()
	}
	wg.Wait()
	return results
}

func (s *Service) cleanupResources(ctx context.Context, previewID string) map[string]any {
	removed := s.removePreviewContainers(ctx, previewID)
	// u47 cleanup_resources detaches every public bridge from the preview
	// network before removing it; Docker refuses to remove a network that still
	// has an endpoint. The bridges themselves are left running (dual-homed on
	// cloudif-publications) so a later POST /v1/workspace-bridges can re-point
	// the same W.
	s.detachWorkspaceBridges(ctx, previewID)
	networkCtx, cancelNetwork := context.WithTimeout(ctx, removeTimeout)
	err := s.engine.RemoveNetwork(networkCtx, NetworkName(previewID))
	cancelNetwork()
	if err != nil {
		s.logger.Warn("preview cleanup network failed", "preview_id", previewID, "error", err)
	}
	return map[string]any{"containersRemoved": removed, "networkRemoved": true}
}

// detachWorkspaceBridges is the best-effort `docker network disconnect -f` of
// cleanup_resources: a listing or disconnect failure is logged, never fatal.
func (s *Service) detachWorkspaceBridges(ctx context.Context, previewID string) {
	listCtx, cancelList := context.WithTimeout(ctx, listContainersTimeout)
	bridges, err := s.engine.ListBridgeContainers(listCtx)
	cancelList()
	if err != nil {
		s.logger.Warn("preview cleanup bridge list failed", "preview_id", previewID, "error", err)
		return
	}
	network := NetworkName(previewID)
	for _, bridge := range bridges {
		disconnectCtx, cancelDisconnect := context.WithTimeout(ctx, removeTimeout)
		err := s.engine.DisconnectNetwork(disconnectCtx, network, bridge)
		cancelDisconnect()
		if err != nil && !errors.Is(err, engine.ErrNotFound) {
			s.logger.Warn("preview cleanup bridge disconnect failed", "preview_id", previewID, "bridge", bridge, "error", err)
		}
	}
}

func (s *Service) removePreviewContainers(ctx context.Context, previewID string) int {
	prefix := NetworkName(previewID) + "-"
	listCtx, cancelList := context.WithTimeout(ctx, listContainersTimeout)
	names, err := s.engine.ListContainerNames(listCtx, true)
	cancelList()
	if err != nil {
		s.logger.Warn("preview cleanup list failed", "preview_id", previewID, "error", err)
	}
	removed := 0
	for _, name := range names {
		if !strings.HasPrefix(name, prefix) {
			continue
		}
		removeCtx, cancelRemove := context.WithTimeout(ctx, removeTimeout)
		err := s.engine.RemoveContainer(removeCtx, name)
		cancelRemove()
		if err != nil {
			s.logger.Warn("preview cleanup remove failed", "container", name, "error", err)
			continue
		}
		removed++
	}
	return removed
}

func (s *Service) persistFailed(ctx context.Context, request *Request, cause error, now int64) {
	errorObject := map[string]any{"code": "preview_create_failed", "message": truncate(cause.Error(), 200)}
	if contractErr, ok := cause.(*contract.Error); ok {
		errorObject = contractErr.Dict()
	}
	row := state.Preview{
		PreviewID:      request.PreviewID,
		ProjectSlug:    request.ProjectSlug,
		BuildJobID:     request.BuildJobID,
		PlanDigest:     request.PlanDigest,
		ConfigRevision: request.ConfigRevision,
		ArchiveSHA256:  request.ArchiveSHA256,
		Status:         statusFailed,
		Services:       []state.Service{},
		Routes:         request.Routes,
		Error:          errorObject,
		CreatedAt:      now,
		ExpiresAt:      now,
		UpdatedAt:      now,
	}
	if err := s.store.Put(ctx, row); err != nil {
		s.logger.Error("preview failed-state persist failed", "preview_id", request.PreviewID, "error", err)
	}
}

func (s *Service) dockerFailure(operation []string, err error) *contract.Error {
	return contract.NewError("docker_operation_failed", "A operação Docker do preview falhou.", 502, map[string]any{"operation": operation, "error": truncate(err.Error(), 500)})
}

// rawPreviewID returns the payload preview_id only when it matches the frozen
// grammar, so a refused payload can be logged without echoing arbitrary input.
func rawPreviewID(payload any) string {
	object, ok := payload.(map[string]any)
	if !ok {
		return ""
	}
	candidate, ok := object["preview_id"].(string)
	if !ok || !contract.PreviewID.MatchString(candidate) {
		return ""
	}
	return candidate
}

func createResponse(request *Request, services []state.Service, health map[string]any, now, expires int64) map[string]any {
	return map[string]any{
		"ok":                   true,
		"preview_id":           request.PreviewID,
		"project_slug":         request.ProjectSlug,
		"build_job_id":         request.BuildJobID,
		"status":               statusRunning,
		"services":             sanitizeServices(services),
		"routes":               nonNilRoutes(request.Routes),
		"health":               health,
		"created_at":           now,
		"expires_at":           expires,
		"ttl_seconds":          request.TTLSeconds,
		"network_internal":     true,
		"ports_loopback_only":  true,
		"read_only":            true,
		"capabilities_dropped": true,
		"secrets_included":     false,
		"idempotent":           false,
	}
}

func statusResponse(row state.Preview) map[string]any {
	errorObject := row.Error
	if errorObject == nil {
		errorObject = map[string]any{}
	}
	return map[string]any{
		"ok":                  true,
		"preview_id":          row.PreviewID,
		"project_slug":        row.ProjectSlug,
		"build_job_id":        row.BuildJobID,
		"plan_digest":         row.PlanDigest,
		"config_revision":     row.ConfigRevision,
		"archive_sha256":      row.ArchiveSHA256,
		"status":              row.Status,
		"services":            sanitizeServices(row.Services),
		"routes":              nonNilRoutes(row.Routes),
		"error":               errorObject,
		"created_at":          row.CreatedAt,
		"expires_at":          row.ExpiresAt,
		"updated_at":          row.UpdatedAt,
		"network_internal":    true,
		"ports_loopback_only": true,
		"secrets_included":    false,
	}
}

func sanitizeServices(services []state.Service) []map[string]any {
	out := make([]map[string]any, 0, len(services))
	for _, service := range services {
		out = append(out, map[string]any{
			"service":            service.Service,
			"image_id":           service.ImageID,
			"application_digest": service.ApplicationDigest,
			"port":               service.Port,
			"healthcheck":        service.Healthcheck,
			"container_name":     service.ContainerName,
			"container_id":       service.ContainerID,
		})
	}
	return out
}

func nonNilRoutes(routes []state.Route) []state.Route {
	if routes == nil {
		return []state.Route{}
	}
	return routes
}

func truncate(value string, limit int) string {
	if len(value) > limit {
		return value[:limit]
	}
	return value
}

type keyedLocks struct {
	mu      sync.Mutex
	entries map[string]*keyLock
}

type keyLock struct {
	mu   sync.Mutex
	refs int
}

func newKeyedLocks() *keyedLocks { return &keyedLocks{entries: map[string]*keyLock{}} }

func (k *keyedLocks) Lock(key string) func() {
	k.mu.Lock()
	entry := k.entries[key]
	if entry == nil {
		entry = &keyLock{}
		k.entries[key] = entry
	}
	entry.refs++
	k.mu.Unlock()
	entry.mu.Lock()
	return func() {
		entry.mu.Unlock()
		k.mu.Lock()
		entry.refs--
		if entry.refs == 0 {
			delete(k.entries, key)
		}
		k.mu.Unlock()
	}
}
