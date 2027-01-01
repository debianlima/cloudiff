package preview_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"sync"
	"testing"
	"time"

	"cloudiff.local/agents/multiservice-preview-executor/internal/contract"
	"cloudiff.local/agents/multiservice-preview-executor/internal/engine"
	"cloudiff.local/agents/multiservice-preview-executor/internal/engine/enginetest"
	"cloudiff.local/agents/multiservice-preview-executor/internal/preview"
	"cloudiff.local/agents/multiservice-preview-executor/internal/state"
)

func okProbe(context.Context, int, string) preview.Health {
	return preview.Health{OK: true, Status: 200, Path: "/"}
}

func newHarness(t *testing.T, probe func(context.Context, int, string) preview.Health, clock func() time.Time) (*preview.Service, *enginetest.Fake, *state.Memory) {
	t.Helper()
	fake := enginetest.New()
	fake.HostPorts["web"] = 18101
	fake.HostPorts["api"] = 18102
	store := state.NewMemory()
	if probe == nil {
		probe = okProbe
	}
	service := preview.New(fake, store, preview.Options{
		ProbeTimeout: 50 * time.Millisecond,
		Probe:        probe,
		Clock:        clock,
		Logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	return service, fake, store
}

func registerValidImages(fake *enginetest.Fake, payload map[string]any) {
	slug, _ := payload["project_slug"].(string)
	revision := fmt.Sprintf("%d", payload["config_revision"])
	archive, _ := payload["archive_sha256"].(string)
	for _, raw := range payload["applications"].([]any) {
		app := raw.(map[string]any)
		service, _ := app["service"].(string)
		image, _ := app["image_id"].(string)
		digest, _ := app["application_digest"].(string)
		fake.RegisterImage(image, "65532:65532", map[string]string{
			"org.cloudiff.kind":               "application",
			"org.cloudiff.project":            slug,
			"org.cloudiff.service":            service,
			"org.cloudiff.config-revision":    revision,
			"org.cloudiff.archive-sha256":     archive,
			"org.cloudiff.application-digest": digest,
		})
	}
}

func payloadPreviewID(payload map[string]any) string { return payload["preview_id"].(string) }

func TestCreateSuccess(t *testing.T) {
	service, fake, store := newHarness(t, nil, nil)
	payload := validPayload()
	registerValidImages(fake, payload)
	previewID := payloadPreviewID(payload)

	result, err := service.Create(context.Background(), payload)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if result["status"] != "running" || result["idempotent"] != false {
		t.Fatalf("unexpected status response: %#v", result)
	}
	services, ok := result["services"].([]map[string]any)
	if !ok || len(services) != 2 {
		t.Fatalf("unexpected services: %#v", result["services"])
	}
	for _, item := range services {
		if _, leaked := item["host_port"]; leaked {
			t.Fatalf("host_port leaked in response: %#v", item)
		}
		if _, leaked := item["image_validation"]; leaked {
			t.Fatalf("image_validation leaked in response: %#v", item)
		}
	}
	health, ok := result["health"].(map[string]any)
	if !ok || len(health) != 2 {
		t.Fatalf("unexpected health: %#v", result["health"])
	}
	if result["network_internal"] != true || result["ports_loopback_only"] != true || result["read_only"] != true {
		t.Fatalf("security flags missing: %#v", result)
	}

	networks := fake.NetworksCreated()
	if len(networks) != 1 || networks[0] != preview.NetworkName(previewID) {
		t.Fatalf("unexpected networks: %v", networks)
	}
	specs := fake.Specs()
	if len(specs) != 2 {
		t.Fatalf("expected 2 containers, got %d", len(specs))
	}
	if specs[0].Alias != "web" || specs[0].Network != preview.NetworkName(previewID) || specs[0].ContainerPort != 8080 {
		t.Fatalf("unexpected spec: %+v", specs[0])
	}
	if specs[0].Labels["org.cloudiff.preview"] != previewID {
		t.Fatalf("preview label missing: %+v", specs[0].Labels)
	}

	row, found, err := store.Get(context.Background(), previewID)
	if err != nil || !found {
		t.Fatalf("stored row: found=%v err=%v", found, err)
	}
	if row.Status != "running" || len(row.Services) != 2 || row.Services[0].HostPort != 18101 {
		t.Fatalf("unexpected stored row: %+v", row)
	}
}

func TestCreateIsIdempotentForSamePlan(t *testing.T) {
	service, fake, store := newHarness(t, nil, nil)
	payload := validPayload()
	registerValidImages(fake, payload)
	previewID := payloadPreviewID(payload)
	ctx := context.Background()

	if _, err := service.Create(ctx, payload); err != nil {
		t.Fatalf("first create: %v", err)
	}
	result, err := service.Create(ctx, payload)
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	if result["idempotent"] != true {
		t.Fatalf("replay must be idempotent: %#v", result)
	}
	if len(fake.NetworksCreated()) != 1 || len(fake.Specs()) != 2 {
		t.Fatalf("replay created additional resources: networks=%d specs=%d", len(fake.NetworksCreated()), len(fake.Specs()))
	}
	row, _, _ := store.Get(ctx, previewID)
	if row.Status != "running" {
		t.Fatalf("unexpected status after replay: %s", row.Status)
	}
}

func TestCreateConflictsOnDifferentPlan(t *testing.T) {
	service, fake, store := newHarness(t, nil, nil)
	payload := validPayload()
	registerValidImages(fake, payload)
	ctx := context.Background()
	if _, err := service.Create(ctx, payload); err != nil {
		t.Fatalf("first create: %v", err)
	}
	other := validPayload()
	other["plan_digest"] = repeat("9", 64)
	_, err := service.Create(ctx, other)
	requireContractError(t, err, "preview_id_conflict", 409)
	if len(fake.NetworksCreated()) != 1 {
		t.Fatalf("conflict created another network")
	}
	row, _, _ := store.Get(ctx, payloadPreviewID(payload))
	if row.PlanDigest != repeat("3", 64) {
		t.Fatalf("conflicting plan overwrote stored row: %s", row.PlanDigest)
	}
}

func TestCreateRejectsImageLabelMismatchBeforeSideEffects(t *testing.T) {
	service, fake, _ := newHarness(t, nil, nil)
	payload := validPayload()
	registerValidImages(fake, payload)
	webImage := payload["applications"].([]any)[0].(map[string]any)["image_id"].(string)
	fake.RegisterImage(webImage, "65532:65532", map[string]string{
		"org.cloudiff.kind":               "application",
		"org.cloudiff.project":            "project-a",
		"org.cloudiff.service":            "web",
		"org.cloudiff.config-revision":    "1",
		"org.cloudiff.archive-sha256":     repeat("0", 64),
		"org.cloudiff.application-digest": repeat("6", 64),
	})
	_, err := service.Create(context.Background(), payload)
	requireContractError(t, err, "image_label_mismatch", 409)
	if len(fake.NetworksCreated()) != 0 || len(fake.Specs()) != 0 {
		t.Fatalf("validation failure produced side effects")
	}
}

func TestCreateRejectsRootImage(t *testing.T) {
	service, fake, _ := newHarness(t, nil, nil)
	payload := validPayload()
	registerValidImages(fake, payload)
	webImage := payload["applications"].([]any)[0].(map[string]any)["image_id"].(string)
	fake.RegisterImage(webImage, "root", map[string]string{
		"org.cloudiff.kind":               "application",
		"org.cloudiff.project":            "project-a",
		"org.cloudiff.service":            "web",
		"org.cloudiff.config-revision":    "1",
		"org.cloudiff.archive-sha256":     repeat("4", 64),
		"org.cloudiff.application-digest": repeat("6", 64),
	})
	_, err := service.Create(context.Background(), payload)
	requireContractError(t, err, "image_user_policy_failed", 409)
}

func TestCreateHealthFailureCleansUpAndPersists(t *testing.T) {
	probe := func(context.Context, int, string) preview.Health {
		return preview.Health{OK: false, Status: "connection_error", Path: "/"}
	}
	service, fake, store := newHarness(t, probe, nil)
	payload := validPayload()
	registerValidImages(fake, payload)
	previewID := payloadPreviewID(payload)
	ctx := context.Background()

	_, err := service.Create(ctx, payload)
	contractErr := requireContractError(t, err, "preview_healthcheck_failed", 409)
	detail, _ := contractErr.Detail.(map[string]any)
	if _, ok := detail["web"]; !ok {
		t.Fatalf("health detail missing service: %#v", contractErr.Detail)
	}
	if len(fake.Removed()) != 2 {
		t.Fatalf("expected 2 containers removed, got %v", fake.Removed())
	}
	if len(fake.NetworksRemoved()) != 1 {
		t.Fatalf("expected network removal, got %v", fake.NetworksRemoved())
	}
	row, found, _ := store.Get(ctx, previewID)
	if !found || row.Status != "failed" {
		t.Fatalf("failed preview not persisted: %+v", row)
	}
	if row.Error["code"] != "preview_healthcheck_failed" {
		t.Fatalf("unexpected stored error: %#v", row.Error)
	}

	// A used preview_id is never silently recreated.
	_, err = service.Create(ctx, payload)
	requireContractError(t, err, "preview_id_conflict", 409)
}

func TestCreateContainerFailureCleansUpAndPersists(t *testing.T) {
	service, fake, store := newHarness(t, nil, nil)
	payload := validPayload()
	registerValidImages(fake, payload)
	fake.FailCreate["api"] = errors.New("dial unix: connection refused")
	ctx := context.Background()

	_, err := service.Create(ctx, payload)
	contractErr := requireContractError(t, err, "docker_operation_failed", 502)
	if contractErr.Detail == nil {
		t.Fatalf("docker failure must carry detail")
	}
	removed := fake.Removed()
	if len(removed) != 1 || removed[0] != preview.ContainerName(payloadPreviewID(payload), "web") {
		t.Fatalf("unexpected removals: %v", removed)
	}
	if len(fake.NetworksRemoved()) != 1 {
		t.Fatalf("network was not removed")
	}
	row, found, _ := store.Get(ctx, payloadPreviewID(payload))
	if !found || row.Status != "failed" || row.Error["code"] != "docker_operation_failed" {
		t.Fatalf("unexpected failed row: %+v", row)
	}
}

func TestCreateNetworkFailureDoesNotPersist(t *testing.T) {
	service, fake, store := newHarness(t, nil, nil)
	payload := validPayload()
	registerValidImages(fake, payload)
	fake.NetworkErr = errors.New("could not find plugin bridge")
	_, err := service.Create(context.Background(), payload)
	requireContractError(t, err, "docker_operation_failed", 502)
	if _, found, _ := store.Get(context.Background(), payloadPreviewID(payload)); found {
		t.Fatalf("network failure must not persist a preview row")
	}
}

func TestStatusMarksMissingContainerFailed(t *testing.T) {
	service, fake, store := newHarness(t, nil, nil)
	payload := validPayload()
	registerValidImages(fake, payload)
	ctx := context.Background()
	previewID := payloadPreviewID(payload)
	if _, err := service.Create(ctx, payload); err != nil {
		t.Fatalf("create: %v", err)
	}
	fake.DeleteContainer(preview.ContainerName(previewID, "web"))
	result, err := service.Status(ctx, previewID)
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	if result["status"] != "failed" {
		t.Fatalf("expected failed status, got %#v", result["status"])
	}
	errorObject, _ := result["error"].(map[string]any)
	if errorObject["code"] != "preview_container_missing" {
		t.Fatalf("unexpected error object: %#v", errorObject)
	}
	row, _, _ := store.Get(ctx, previewID)
	if row.Status != "failed" {
		t.Fatalf("state was not reconciled")
	}
}

func TestStatusMarksStoppedContainerFailed(t *testing.T) {
	service, fake, store := newHarness(t, nil, nil)
	payload := validPayload()
	registerValidImages(fake, payload)
	ctx := context.Background()
	previewID := payloadPreviewID(payload)
	if _, err := service.Create(ctx, payload); err != nil {
		t.Fatalf("create: %v", err)
	}
	fake.StopContainer(preview.ContainerName(previewID, "api"))
	result, err := service.Status(ctx, previewID)
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	if result["status"] != "failed" {
		t.Fatalf("stopped container must fail the preview: %#v", result["status"])
	}
	row, _, _ := store.Get(ctx, previewID)
	if row.Status != "failed" {
		t.Fatalf("state was not reconciled")
	}
}

func TestCreateReplacesStaleContainersFromCrashedAttempt(t *testing.T) {
	service, fake, store := newHarness(t, nil, nil)
	payload := validPayload()
	registerValidImages(fake, payload)
	previewID := payloadPreviewID(payload)
	stale := preview.ContainerName(previewID, "web")
	fake.SeedContainer(stale)
	ctx := context.Background()

	result, err := service.Create(ctx, payload)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if result["status"] != "running" {
		t.Fatalf("unexpected status: %#v", result)
	}
	found := false
	for _, name := range fake.Removed() {
		if name == stale {
			found = true
		}
	}
	if !found {
		t.Fatalf("stale container was not reconciled: %v", fake.Removed())
	}
	row, ok, _ := store.Get(ctx, previewID)
	if !ok || row.Status != "running" || len(row.Services) != 2 {
		t.Fatalf("preview was not recreated: %+v", row)
	}
}

func TestDeleteRemovesResourcesAndRecordsStatus(t *testing.T) {
	service, fake, store := newHarness(t, nil, nil)
	payload := validPayload()
	registerValidImages(fake, payload)
	ctx := context.Background()
	previewID := payloadPreviewID(payload)
	if _, err := service.Create(ctx, payload); err != nil {
		t.Fatalf("create: %v", err)
	}
	result, err := service.Delete(ctx, previewID, "")
	if err != nil {
		t.Fatalf("delete: %v", err)
	}
	if result["status"] != "deleted" || result["networkRemoved"] != true {
		t.Fatalf("unexpected delete response: %#v", result)
	}
	if removed, _ := result["containersRemoved"].(int); removed != 2 {
		t.Fatalf("containersRemoved = %v", result["containersRemoved"])
	}
	if len(fake.Removed()) != 2 || len(fake.NetworksRemoved()) != 1 {
		t.Fatalf("resources were not removed: %v %v", fake.Removed(), fake.NetworksRemoved())
	}
	row, _, _ := store.Get(ctx, previewID)
	if row.Status != "deleted" {
		t.Fatalf("status not recorded: %s", row.Status)
	}
	status, err := service.Status(ctx, previewID)
	if err != nil || status["status"] != "deleted" {
		t.Fatalf("status after delete: %v %v", status, err)
	}
}

func TestDeleteUnknownPreview(t *testing.T) {
	service, _, _ := newHarness(t, nil, nil)
	_, err := service.Delete(context.Background(), "pv_"+repeat("a", 24), "deleted")
	requireContractError(t, err, "preview_not_found", 404)
}

func TestStatusRejectsInvalidID(t *testing.T) {
	service, _, _ := newHarness(t, nil, nil)
	_, err := service.Status(context.Background(), "pv_bad")
	requireContractError(t, err, "invalid_preview_id", 400)
}

func TestExpireOnceDeletesExpiredPreview(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	clock := func() time.Time { return now }
	service, fake, store := newHarness(t, nil, clock)
	payload := validPayload()
	registerValidImages(fake, payload)
	ctx := context.Background()
	previewID := payloadPreviewID(payload)
	if _, err := service.Create(ctx, payload); err != nil {
		t.Fatalf("create: %v", err)
	}
	now = now.Add(901 * time.Second)
	service.ExpireOnce(ctx)
	row, _, _ := store.Get(ctx, previewID)
	if row.Status != "expired" {
		t.Fatalf("expected expired status, got %s", row.Status)
	}
	if len(fake.Removed()) != 2 {
		t.Fatalf("expired preview containers were not removed: %v", fake.Removed())
	}
}

func backendPort(t *testing.T, rawURL string) int {
	t.Helper()
	parsed, err := url.Parse(rawURL)
	if err != nil {
		t.Fatalf("parse backend url: %v", err)
	}
	port, err := strconv.Atoi(parsed.Port())
	if err != nil {
		t.Fatalf("parse backend port: %v", err)
	}
	return port
}

func TestProxyForwardsFilteredHeadersAndStripsPrefix(t *testing.T) {
	var mu sync.Mutex
	captured := map[string]http.Header{}
	uris := map[string]string{}
	makeBackend := func(name string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			captured[name] = r.Header.Clone()
			uris[name] = r.URL.RequestURI()
			mu.Unlock()
			w.Header().Set("Content-Type", "text/plain")
			w.Header().Set("Cache-Control", "no-cache")
			w.Header().Set("Set-Cookie", "leak=1")
			w.Header().Set("X-Internal", "secret")
			_, _ = fmt.Fprintf(w, "%s:%s", name, r.URL.Path)
		}))
	}
	apiBackend := makeBackend("api")
	defer apiBackend.Close()
	webBackend := makeBackend("web")
	defer webBackend.Close()

	service, fake, _ := newHarness(t, nil, nil)
	fake.HostPorts["api"] = backendPort(t, apiBackend.URL)
	fake.HostPorts["web"] = backendPort(t, webBackend.URL)
	payload := validPayload()
	registerValidImages(fake, payload)
	previewID := payloadPreviewID(payload)
	ctx := context.Background()
	if _, err := service.Create(ctx, payload); err != nil {
		t.Fatalf("create: %v", err)
	}

	headers := http.Header{}
	headers.Set("Cookie", "cloudif-app-session=abc")
	headers.Set("Authorization", "Bearer executor-token")
	headers.Set("Accept", "text/plain")
	headers.Set("User-Agent", "contract-test")
	headers.Set("X-Forwarded-Prefix", "/evil")
	result, err := service.Proxy(ctx, previewID, "/api/health?x=1", http.MethodGet, headers, nil)
	if err != nil {
		t.Fatalf("proxy: %v", err)
	}
	if result.Status != http.StatusOK || string(result.Body) != "api:/health" {
		t.Fatalf("unexpected upstream response: %d %q", result.Status, result.Body)
	}
	mu.Lock()
	apiHeaders := captured["api"]
	apiURI := uris["api"]
	mu.Unlock()
	if apiURI != "/health?x=1" {
		t.Fatalf("stripPrefix/query not applied: %q", apiURI)
	}
	if got := apiHeaders.Get("X-Forwarded-Prefix"); got != "/cloudiff/portal/preview/"+previewID {
		t.Fatalf("unexpected X-Forwarded-Prefix: %q", got)
	}
	if apiHeaders.Get("Cookie") != "" || apiHeaders.Get("Authorization") != "" {
		t.Fatalf("session headers leaked upstream: %#v", apiHeaders)
	}
	if apiHeaders.Get("Accept") != "text/plain" || apiHeaders.Get("User-Agent") != "contract-test" {
		t.Fatalf("allowlisted headers were dropped: %#v", apiHeaders)
	}
	if result.Header.Get("Set-Cookie") != "" || result.Header.Get("X-Internal") != "" {
		t.Fatalf("unsafe response headers leaked: %#v", result.Header)
	}
	if result.Header.Get("Cache-Control") != "no-cache" || result.Header.Get("Content-Type") != "text/plain" {
		t.Fatalf("allowlisted response headers were dropped: %#v", result.Header)
	}
}

func TestProxyRouteNotFound(t *testing.T) {
	service, fake, store := newHarness(t, nil, func() time.Time { return time.Unix(1_700_000_000, 0) })
	_ = fake
	previewID := "pv_" + repeat("b", 24)
	row := state.Preview{
		PreviewID: previewID,
		Status:    "running",
		ExpiresAt: time.Unix(1_700_000_500, 0).Unix(),
		Services:  []state.Service{{Service: "web", HostPort: 18101}},
		Routes:    []state.Route{{PathPrefix: "/api", Service: "web"}},
		CreatedAt: 1,
		UpdatedAt: 1,
	}
	if err := store.Put(context.Background(), row); err != nil {
		t.Fatalf("seed: %v", err)
	}
	_, err := service.Proxy(context.Background(), previewID, "/other", http.MethodGet, http.Header{}, nil)
	requireContractError(t, err, "preview_route_not_found", 404)
}

func TestProxyExpiredReturns410AndDeletes(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	clock := func() time.Time { return now }
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	defer backend.Close()

	service, fake, store := newHarness(t, nil, clock)
	fake.HostPorts["web"] = backendPort(t, backend.URL)
	fake.HostPorts["api"] = backendPort(t, backend.URL)
	payload := validPayload()
	registerValidImages(fake, payload)
	previewID := payloadPreviewID(payload)
	ctx := context.Background()
	if _, err := service.Create(ctx, payload); err != nil {
		t.Fatalf("create: %v", err)
	}
	now = now.Add(901 * time.Second)
	_, err := service.Proxy(ctx, previewID, "/", http.MethodGet, http.Header{}, nil)
	requireContractError(t, err, "preview_expired", 410)
	row, _, _ := store.Get(ctx, previewID)
	if row.Status != "expired" {
		t.Fatalf("expiry was not recorded: %s", row.Status)
	}
}

func TestProxyRejectsOversizedUpstreamResponse(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(make([]byte, contract.MaxBody+1))
	}))
	defer backend.Close()
	service, fake, _ := newHarness(t, nil, nil)
	fake.HostPorts["web"] = backendPort(t, backend.URL)
	fake.HostPorts["api"] = backendPort(t, backend.URL)
	payload := validPayload()
	registerValidImages(fake, payload)
	ctx := context.Background()
	previewID := payloadPreviewID(payload)
	if _, err := service.Create(ctx, payload); err != nil {
		t.Fatalf("create: %v", err)
	}
	_, err := service.Proxy(ctx, previewID, "/", http.MethodGet, http.Header{}, nil)
	requireContractError(t, err, "preview_response_too_large", 502)
}

func TestCreateRejectsUnknownImageBeforeSideEffects(t *testing.T) {
	service, fake, store := newHarness(t, nil, nil)
	payload := validPayload()
	// No image is registered: the fake answers engine.ErrNotFound, as Docker does
	// for an image the build never produced.
	_, err := service.Create(context.Background(), payload)
	requireContractError(t, err, "image_not_found", 404)
	if len(fake.NetworksCreated()) != 0 || len(fake.Specs()) != 0 {
		t.Fatalf("image rejection produced side effects: networks=%v specs=%v", fake.NetworksCreated(), fake.Specs())
	}
	if _, found, _ := store.Get(context.Background(), payloadPreviewID(payload)); found {
		t.Fatalf("image rejection must not persist a preview row")
	}
}

func TestCreateRejectsContainerWithoutLoopbackPort(t *testing.T) {
	service, fake, _ := newHarness(t, nil, nil)
	payload := validPayload()
	registerValidImages(fake, payload)
	previewID := payloadPreviewID(payload)
	fake.InspectErrs[preview.ContainerName(previewID, "web")] = engine.ErrPortNotAssigned

	_, err := service.Create(context.Background(), payload)
	requireContractError(t, err, "preview_port_unavailable", 502)
	if removed := fake.Removed(); len(removed) != 1 || removed[0] != preview.ContainerName(previewID, "web") {
		t.Fatalf("started container was not cleaned up: %v", removed)
	}
	if len(fake.NetworksRemoved()) != 1 {
		t.Fatalf("network was not removed: %v", fake.NetworksRemoved())
	}
}

func TestStatusListFailureDoesNotMarkPreviewFailed(t *testing.T) {
	service, fake, store := newHarness(t, nil, nil)
	payload := validPayload()
	registerValidImages(fake, payload)
	ctx := context.Background()
	previewID := payloadPreviewID(payload)
	if _, err := service.Create(ctx, payload); err != nil {
		t.Fatalf("create: %v", err)
	}
	fake.ListErr = errors.New("Cannot connect to the Docker daemon")

	_, err := service.Status(ctx, previewID)
	requireContractError(t, err, "docker_operation_failed", 502)
	row, _, _ := store.Get(ctx, previewID)
	if row.Status != "running" {
		t.Fatalf("transient Docker failure must not mark the preview failed: %s", row.Status)
	}
}

func TestProxyRejectsPreviewThatIsNotRunning(t *testing.T) {
	service, fake, _ := newHarness(t, nil, nil)
	payload := validPayload()
	registerValidImages(fake, payload)
	ctx := context.Background()
	previewID := payloadPreviewID(payload)
	if _, err := service.Create(ctx, payload); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := service.Delete(ctx, previewID, ""); err != nil {
		t.Fatalf("delete: %v", err)
	}

	_, err := service.Proxy(ctx, previewID, "/", http.MethodGet, http.Header{}, nil)
	requireContractError(t, err, "preview_not_running", 404)
}

func TestProxyPassesRedirectsToTheClient(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", "/login")
		w.WriteHeader(http.StatusFound)
	}))
	defer backend.Close()

	service, fake, _ := newHarness(t, nil, nil)
	fake.HostPorts["web"] = backendPort(t, backend.URL)
	fake.HostPorts["api"] = backendPort(t, backend.URL)
	payload := validPayload()
	registerValidImages(fake, payload)
	ctx := context.Background()
	previewID := payloadPreviewID(payload)
	if _, err := service.Create(ctx, payload); err != nil {
		t.Fatalf("create: %v", err)
	}

	result, err := service.Proxy(ctx, previewID, "/", http.MethodGet, http.Header{}, nil)
	if err != nil {
		t.Fatalf("proxy: %v", err)
	}
	if result.Status != http.StatusFound || len(result.Body) != 0 {
		t.Fatalf("redirect must be relayed to the client: %d %q", result.Status, result.Body)
	}
	if result.Header.Get("Location") != "/login" {
		t.Fatalf("Location header was dropped: %#v", result.Header)
	}
}
