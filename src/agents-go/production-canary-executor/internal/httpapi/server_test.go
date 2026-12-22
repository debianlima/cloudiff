package httpapi_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"cloudiff.local/production-canary-executor/internal/engine"
	"cloudiff.local/production-canary-executor/internal/engine/enginetest"
	"cloudiff.local/production-canary-executor/internal/executor"
	"cloudiff.local/production-canary-executor/internal/httpapi"
	"cloudiff.local/production-canary-executor/internal/logging"
	"cloudiff.local/production-canary-executor/internal/metrics"
	"cloudiff.local/production-canary-executor/internal/probe"
	"cloudiff.local/production-canary-executor/internal/probe/probetest"
	"cloudiff.local/production-canary-executor/internal/state"
	"cloudiff.local/production-canary-executor/internal/version"
)

const (
	apiToken = "test-token-canary"
	slug     = "atalhos-cloudif-iff1860746"
	imageID  = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	eid1     = "can_0123456789abcdef01234567"
	eid2     = "can_fedcba987654321001234567"
	crb1     = "crb_0123456789abcdef01234567"
)

type harness struct {
	t       *testing.T
	server  *httptest.Server
	engine  *enginetest.Fake
	prober  *probetest.Fake
	store   *state.FileStore
	metrics *metrics.Registry
	svc     *executor.Service
}

func newHarness(t *testing.T, tweak func(*executor.Config)) *harness {
	t.Helper()
	eng := enginetest.New()
	pr := probetest.New()
	st, err := state.Open(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}
	cfg := executor.DefaultConfig()
	cfg.SettleDelay = time.Nanosecond
	cfg.LockWait = time.Second
	cfg.MutationTimeout = 5 * time.Second
	if tweak != nil {
		tweak(&cfg)
	}
	reg := metrics.New("test")
	svc, err := executor.New(cfg, executor.Deps{
		Engine: eng, Prober: pr, Store: st, Metrics: reg, Logger: logging.Discard(),
		Now: func() time.Time { return time.Unix(1700000000, 0) },
	})
	if err != nil {
		t.Fatalf("executor.New: %v", err)
	}
	handler, err := httpapi.New(httpapi.Config{Token: apiToken, MaxBodyBytes: 1 << 20, ReadyTimeout: time.Second}, httpapi.Deps{
		Service: svc, Store: st, Engine: eng, Metrics: reg, Logger: logging.Discard(),
	})
	if err != nil {
		t.Fatalf("httpapi.New: %v", err)
	}
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return &harness{t: t, server: srv, engine: eng, prober: pr, store: st, metrics: reg, svc: svc}
}

type response struct {
	code int
	hdr  http.Header
	body string
}

func (h *harness) do(method, path, body string, auth bool) response {
	h.t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, h.server.URL+path, reader)
	if err != nil {
		h.t.Fatalf("NewRequest: %v", err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if auth {
		req.Header.Set("Authorization", "Bearer "+apiToken)
	}
	resp, err := h.server.Client().Do(req)
	if err != nil {
		h.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return response{code: resp.StatusCode, hdr: resp.Header, body: string(raw)}
}

func (h *harness) deploy(eid string) response {
	return h.do(http.MethodPost, "/v1/deploy", fmt.Sprintf(
		`{"project_slug":%q,"artifact_image_id":%q,"execution_id":%q}`, slug, imageID, eid), true)
}

func (h *harness) rollback(eid string) response {
	return h.do(http.MethodPost, "/v1/rollback", fmt.Sprintf(
		`{"project_slug":%q,"execution_id":%q}`, slug, eid), true)
}

func hash(body string) string {
	sum := sha256.Sum256([]byte(body))
	return hex.EncodeToString(sum[:])
}

func containerName(eid string) string { return "cloudif-prod-canary-" + eid[len(eid)-10:] }

func smokeJSON(body string) string {
	return fmt.Sprintf(`{"status":200,"sha256":%q,"size":%d}`, hash(body), len(body))
}

func expect(t *testing.T, got response, wantCode int, wantBody string) {
	t.Helper()
	if got.code != wantCode {
		t.Fatalf("status = %d, want %d (body %s)", got.code, wantCode, got.body)
	}
	if got.body != wantBody {
		t.Fatalf("body mismatch\n got: %s\nwant: %s", got.body, wantBody)
	}
}

func expectError(t *testing.T, got response, wantCode int, wantError string) {
	t.Helper()
	expect(t, got, wantCode, fmt.Sprintf(`{"ok":false,"error":%q}`, wantError))
}

func expectRuntimeError(t *testing.T, got response, wantCode int, wantError string) {
	t.Helper()
	expect(t, got, wantCode, fmt.Sprintf(`{"ok":false,"error":%q,"secrets_exposed":false}`, wantError))
}

func TestHealthIsUnauthenticatedAndExact(t *testing.T) {
	h := newHarness(t, nil)
	got := h.do(http.MethodGet, "/health", "", false)
	expect(t, got, 200, `{"ok":true,"service":"production-canary-executor","internal_only":true,"public_traffic":false}`)
	if ct := got.hdr.Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q", ct)
	}
	if cc := got.hdr.Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control = %q", cc)
	}
	if xcto := got.hdr.Get("X-Content-Type-Options"); xcto != "nosniff" {
		t.Errorf("X-Content-Type-Options = %q", xcto)
	}
}

func TestHealthIgnoresQueryStringLikePython(t *testing.T) {
	h := newHarness(t, nil)
	// Python compares self.path literally, so /health?x=1 is not /health and
	// falls through to the authenticated branch.
	got := h.do(http.MethodGet, "/health?x=1", "", false)
	expectError(t, got, 401, "unauthorized")
}

func TestUnauthorizedMatrix(t *testing.T) {
	h := newHarness(t, nil)
	for _, tc := range []struct{ method, path, body string }{
		{http.MethodGet, "/v1/status", ""},
		{http.MethodGet, "/v1/unknown", ""},
		{http.MethodPost, "/v1/deploy", `{}`},
		{http.MethodPost, "/v1/rollback", `{}`},
	} {
		got := h.do(tc.method, tc.path, tc.body, false)
		expectError(t, got, 401, "unauthorized")
	}

	req, _ := http.NewRequest(http.MethodGet, h.server.URL+"/v1/status", nil)
	req.Header.Set("Authorization", "Bearer wrong")
	resp, err := h.server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 401 || string(raw) != `{"ok":false,"error":"unauthorized"}` {
		t.Fatalf("wrong token = %d %s", resp.StatusCode, raw)
	}
}

func TestStatusEmptyLedger(t *testing.T) {
	h := newHarness(t, nil)
	got := h.do(http.MethodGet, "/v1/status", "", true)
	expect(t, got, 200, fmt.Sprintf(
		`{"ok":true,"project_slug":%q,"current":null,"history":[],"network_internal":true,"public_traffic":false,"secrets_exposed":false}`, slug))
}

func TestDeployFirstReleaseExactResponse(t *testing.T) {
	h := newHarness(t, nil)
	h.prober.Push("canary-v1").Push("canary-v1")

	got := h.deploy(eid1)
	want := fmt.Sprintf(`{"ok":true,"status":"active","project_slug":%q,"artifact_image_id":%q,"container_name":%q,"previous_release_id":null,"pre_switch_smoke":%s,"post_switch_smoke":%s,"body_sha256":%q,"atomic_switch":true,"network_internal":true,"published_ports":[],"public_traffic":false,"secrets_exposed":false,"release_id":1,"idempotent":false}`,
		slug, imageID, containerName(eid1), smokeJSON("canary-v1"), smokeJSON("canary-v1"), hash("canary-v1"))
	expect(t, got, 200, want)

	// The container must be created exactly like the Python `docker create`.
	creates := h.engine.CallsOf("container_create")
	if len(creates) != 1 {
		t.Fatalf("container_create calls = %d", len(creates))
	}
	spec := creates[0].Spec
	if spec.Name != containerName(eid1) || spec.Image != imageID {
		t.Errorf("spec = %+v", spec)
	}
	if spec.User != "65532:65532" || !spec.ReadOnly || spec.MemoryBytes != 128<<20 || spec.PidsLimit != 128 {
		t.Errorf("isolation flags = %+v", spec)
	}
	if len(spec.CapDrop) != 1 || spec.CapDrop[0] != "ALL" {
		t.Errorf("CapDrop = %v", spec.CapDrop)
	}
	if len(spec.SecurityOpt) != 1 || spec.SecurityOpt[0] != "no-new-privileges" {
		t.Errorf("SecurityOpt = %v", spec.SecurityOpt)
	}
	if spec.Tmpfs["/tmp"] != "rw,noexec,nosuid,size=16m,mode=1777" {
		t.Errorf("Tmpfs = %v", spec.Tmpfs)
	}
	if spec.Labels["org.cloudiff.execution-id"] != eid1 || spec.Labels["org.cloudiff.project"] != slug {
		t.Errorf("labels = %v", spec.Labels)
	}

	// Network sequence: initial no-alias connect, then the alias switch.
	connects := h.engine.CallsOf("network_connect")
	if len(connects) != 2 {
		t.Fatalf("network_connect calls = %d (%+v)", len(connects), connects)
	}
	if len(connects[0].Aliases) != 0 {
		t.Errorf("first connect aliases = %v", connects[0].Aliases)
	}
	if len(connects[1].Aliases) != 1 || connects[1].Aliases[0] != "cloudif-prod-canary" {
		t.Errorf("alias connect = %+v", connects[1])
	}
	if h.engine.Count("network_disconnect") != 1 {
		t.Errorf("network_disconnect calls = %d", h.engine.Count("network_disconnect"))
	}

	// Second smoke runs after the switch.
	if h.engine.Count("container_inspect") != 2 {
		t.Errorf("container_inspect calls = %d, want 2", h.engine.Count("container_inspect"))
	}
	if h.prober.Remaining() != 0 {
		t.Errorf("prober steps left = %d", h.prober.Remaining())
	}
}

func TestDeploySecondReleaseMovesCurrentAndMarksStandby(t *testing.T) {
	h := newHarness(t, nil)
	h.prober.Push("v1").Push("v1")
	expect(t, h.deploy(eid1), 200, fmt.Sprintf(
		`{"ok":true,"status":"active","project_slug":%q,"artifact_image_id":%q,"container_name":%q,"previous_release_id":null,"pre_switch_smoke":%s,"post_switch_smoke":%s,"body_sha256":%q,"atomic_switch":true,"network_internal":true,"published_ports":[],"public_traffic":false,"secrets_exposed":false,"release_id":1,"idempotent":false}`,
		slug, imageID, containerName(eid1), smokeJSON("v1"), smokeJSON("v1"), hash("v1")))

	h.prober.Push("v2").Push("v2")
	got := h.deploy(eid2)
	want := fmt.Sprintf(`{"ok":true,"status":"active","project_slug":%q,"artifact_image_id":%q,"container_name":%q,"previous_release_id":1,"pre_switch_smoke":%s,"post_switch_smoke":%s,"body_sha256":%q,"atomic_switch":true,"network_internal":true,"published_ports":[],"public_traffic":false,"secrets_exposed":false,"release_id":2,"idempotent":false}`,
		slug, imageID, containerName(eid2), smokeJSON("v2"), smokeJSON("v2"), hash("v2"))
	expect(t, got, 200, want)

	snap, err := h.store.Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Releases) != 2 {
		t.Fatalf("releases = %d", len(snap.Releases))
	}
	if snap.Releases[0].Status != state.StatusStandby || snap.Releases[1].Status != state.StatusActive {
		t.Fatalf("statuses = %q/%q", snap.Releases[0].Status, snap.Releases[1].Status)
	}
	if *snap.CurrentReleaseID != 2 {
		t.Fatalf("current = %d", *snap.CurrentReleaseID)
	}

	// Alias moves: the new container is connected plain at create time, the
	// previous one is re-connected plain, then the new one gets the alias.
	connects := h.engine.CallsOf("network_connect")
	if len(connects) != 5 {
		t.Fatalf("connects = %d (%+v)", len(connects), connects)
	}
	if connects[3].Name != containerName(eid1) || len(connects[3].Aliases) != 0 {
		t.Fatalf("previous reconnect = %+v", connects[3])
	}
	if connects[4].Name != containerName(eid2) || len(connects[4].Aliases) != 1 {
		t.Fatalf("new alias connect = %+v", connects[4])
	}
}

func TestDeployReplayIsIdempotentAndInspectsImageFirst(t *testing.T) {
	h := newHarness(t, nil)
	h.prober.Push("v1").Push("v1")
	first := h.deploy(eid1)
	expect(t, first, 200, fmt.Sprintf(
		`{"ok":true,"status":"active","project_slug":%q,"artifact_image_id":%q,"container_name":%q,"previous_release_id":null,"pre_switch_smoke":%s,"post_switch_smoke":%s,"body_sha256":%q,"atomic_switch":true,"network_internal":true,"published_ports":[],"public_traffic":false,"secrets_exposed":false,"release_id":1,"idempotent":false}`,
		slug, imageID, containerName(eid1), smokeJSON("v1"), smokeJSON("v1"), hash("v1")))

	creates := h.engine.Count("container_create")
	inspects := h.engine.Count("image_inspect")
	replay := h.deploy(eid1)
	want := fmt.Sprintf(`{"ok":true,"status":"active","project_slug":%q,"artifact_image_id":%q,"container_name":%q,"previous_release_id":null,"pre_switch_smoke":%s,"post_switch_smoke":%s,"body_sha256":%q,"atomic_switch":true,"network_internal":true,"published_ports":[],"public_traffic":false,"secrets_exposed":false,"idempotent":true}`,
		slug, imageID, containerName(eid1), smokeJSON("v1"), smokeJSON("v1"), hash("v1"))
	expect(t, replay, 200, want)

	if h.engine.Count("container_create") != creates {
		t.Errorf("replay created a container")
	}
	if h.engine.Count("image_inspect") != inspects+1 {
		t.Errorf("image_inspect = %d, want %d (Python inspects before the idempotency lookup)",
			h.engine.Count("image_inspect"), inspects+1)
	}
	if h.engine.Count("container_start") != 1 {
		t.Errorf("container_start = %d, want 1", h.engine.Count("container_start"))
	}
}

func TestDeployReplayFailsWhenImageIsGone(t *testing.T) {
	h := newHarness(t, nil)
	h.prober.Push("v1").Push("v1")
	expect(t, h.deploy(eid1), 200, fmt.Sprintf(
		`{"ok":true,"status":"active","project_slug":%q,"artifact_image_id":%q,"container_name":%q,"previous_release_id":null,"pre_switch_smoke":%s,"post_switch_smoke":%s,"body_sha256":%q,"atomic_switch":true,"network_internal":true,"published_ports":[],"public_traffic":false,"secrets_exposed":false,"release_id":1,"idempotent":false}`,
		slug, imageID, containerName(eid1), smokeJSON("v1"), smokeJSON("v1"), hash("v1")))

	h.engine.ImageFn = func(_ context.Context, ref string) (engine.ImageInfo, error) {
		return engine.ImageInfo{}, engine.ErrNotFound
	}
	got := h.deploy(eid1)
	expectRuntimeError(t, got, 502, executor.WireCalledProcessError)
}

func TestDeployValidationErrors(t *testing.T) {
	h := newHarness(t, nil)
	cases := []struct {
		name string
		body string
		code int
		err  string
	}{
		{"wrong slug", fmt.Sprintf(`{"project_slug":"outro","artifact_image_id":%q,"execution_id":%q}`, imageID, eid1), 400, "invalid_request"},
		{"missing key", fmt.Sprintf(`{"project_slug":%q,"execution_id":%q}`, slug, eid1), 400, "invalid_request"},
		{"extra key", fmt.Sprintf(`{"project_slug":%q,"artifact_image_id":%q,"execution_id":%q,"x":1}`, slug, imageID, eid1), 400, "invalid_request"},
		{"empty object", `{}`, 400, "invalid_request"},
		{"slug not string", fmt.Sprintf(`{"project_slug":7,"artifact_image_id":%q,"execution_id":%q}`, imageID, eid1), 400, "invalid_request"},
		{"bad execution id", fmt.Sprintf(`{"project_slug":%q,"artifact_image_id":%q,"execution_id":"can_XYZ"}`, slug, imageID), 400, "invalid_execution_id"},
		{"execution wrong prefix", fmt.Sprintf(`{"project_slug":%q,"artifact_image_id":%q,"execution_id":%q}`, slug, imageID, crb1), 400, "invalid_execution_id"},
		{"execution not string", fmt.Sprintf(`{"project_slug":%q,"artifact_image_id":%q,"execution_id":123}`, slug, imageID), 400, "invalid_execution_id"},
		{"image not sha256", fmt.Sprintf(`{"project_slug":%q,"artifact_image_id":"sha256:abc","execution_id":%q}`, slug, eid1), 400, "invalid_image_id"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := h.do(http.MethodPost, "/v1/deploy", tc.body, true)
			expectError(t, got, tc.code, tc.err)
		})
	}
	if h.engine.Count("container_create") != 0 {
		t.Fatalf("validation created containers: %d", h.engine.Count("container_create"))
	}
}

func TestDeployImageNotRootless(t *testing.T) {
	for _, user := range []string{"", "root", "0", "0:0", "root:root"} {
		t.Run("user="+user, func(t *testing.T) {
			h := newHarness(t, nil)
			h.engine.ImageFn = func(_ context.Context, ref string) (engine.ImageInfo, error) {
				return engine.ImageInfo{ID: ref, User: user}, nil
			}
			expectError(t, h.deploy(eid1), 400, "image_not_rootless")
			if h.engine.Count("container_create") != 0 {
				t.Fatal("container created for a non-rootless image")
			}
		})
	}
}

func TestDeployRejectsNonStringImageIDLikePythonTypeError(t *testing.T) {
	h := newHarness(t, nil)
	got := h.do(http.MethodPost, "/v1/deploy",
		fmt.Sprintf(`{"project_slug":%q,"artifact_image_id":123,"execution_id":%q}`, slug, eid1), true)
	expectRuntimeError(t, got, 502, executor.WireTypeError)
}

func TestDeployInvalidJSONAndOversizedBody(t *testing.T) {
	h := newHarness(t, nil)
	expectError(t, h.do(http.MethodPost, "/v1/deploy", `{oops`, true), 400, "invalid_json")
	expect(t, h.do(http.MethodPost, "/v1/deploy", `[]`, true), 400, `{"ok":false,"error":"invalid_request"}`)

	big := `{"project_slug":"` + strings.Repeat("a", 1<<20) + `"}`
	got := h.do(http.MethodPost, "/v1/deploy", big, true)
	expectError(t, got, 413, "payload_too_large")
}

func TestDeployEngineFailuresMapToPythonExceptions(t *testing.T) {
	boom := errors.New("boom")
	cases := []struct {
		name  string
		setup func(*harness)
		wire  string
	}{
		{"image inspect", func(h *harness) {
			h.engine.ImageFn = func(_ context.Context, _ string) (engine.ImageInfo, error) { return engine.ImageInfo{}, boom }
		}, executor.WireCalledProcessError},
		{"create", func(h *harness) {
			h.engine.CreateFn = func(_ context.Context, _ engine.ContainerSpec) (string, error) { return "", boom }
		}, executor.WireCalledProcessError},
		{"start", func(h *harness) {
			h.prober.Push("v1")
			h.engine.StartFn = func(_ context.Context, _ string) error { return boom }
		}, executor.WireCalledProcessError},
		{"connect", func(h *harness) {
			h.prober.Push("v1")
			h.engine.ConnectFn = func(_ context.Context, _, _ string, _ []string) error { return boom }
		}, executor.WireCalledProcessError},
		{"inspect", func(h *harness) {
			h.engine.InspectFn = func(_ context.Context, _ string) (engine.ContainerInfo, error) {
				return engine.ContainerInfo{}, boom
			}
		}, executor.WireCalledProcessError},
		{"network not attached", func(h *harness) {
			h.engine.InspectFn = func(_ context.Context, name string) (engine.ContainerInfo, error) {
				return engine.ContainerInfo{Name: name, Running: true, Networks: map[string]engine.NetworkEndpoint{}}, nil
			}
		}, executor.WireKeyError},
		{"smoke transport", func(h *harness) {
			h.prober.PushError(boom)
		}, executor.WireURLError},
		{"smoke http status", func(h *harness) {
			h.prober.PushStatus(500, "err")
		}, executor.WireHTTPError},
		{"smoke non-200 success", func(h *harness) {
			h.prober.PushStatus(204, "")
		}, executor.WireRuntimeError},
		{"smoke timeout", func(h *harness) {
			h.prober.PushError(probe.ErrTimeout)
		}, executor.WireTimeoutExpired},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, nil)
			tc.setup(h)
			got := h.deploy(eid1)
			expectRuntimeError(t, got, 502, tc.wire)
			snap, err := h.store.Load(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if len(snap.Releases) != 0 {
				t.Fatalf("failed deploy recorded a release: %+v", snap.Releases)
			}
		})
	}
}

func TestDeployContentNotDistinctFailsClosedBeforeSwitch(t *testing.T) {
	h := newHarness(t, nil)
	h.prober.Push("v1").Push("v1")
	expect(t, h.deploy(eid1), 200, fmt.Sprintf(
		`{"ok":true,"status":"active","project_slug":%q,"artifact_image_id":%q,"container_name":%q,"previous_release_id":null,"pre_switch_smoke":%s,"post_switch_smoke":%s,"body_sha256":%q,"atomic_switch":true,"network_internal":true,"published_ports":[],"public_traffic":false,"secrets_exposed":false,"release_id":1,"idempotent":false}`,
		slug, imageID, containerName(eid1), smokeJSON("v1"), smokeJSON("v1"), hash("v1")))

	aliasConnectsBefore := aliasConnects(h.engine)
	h.prober.Push("v1") // pre-switch body equals release 1
	got := h.deploy(eid2)
	expectRuntimeError(t, got, 502, executor.WireRuntimeError)

	if aliasConnects(h.engine) != aliasConnectsBefore {
		t.Fatal("alias was moved even though the canary content was not distinct")
	}
	snap, _ := h.store.Load(t.Context())
	if len(snap.Releases) != 1 || *snap.CurrentReleaseID != 1 {
		t.Fatalf("state changed: %+v", snap)
	}
}

func TestRollbackHappyPath(t *testing.T) {
	h := newHarness(t, nil)
	h.prober.Push("v1").Push("v1")
	expect(t, h.deploy(eid1), 200, fmt.Sprintf(
		`{"ok":true,"status":"active","project_slug":%q,"artifact_image_id":%q,"container_name":%q,"previous_release_id":null,"pre_switch_smoke":%s,"post_switch_smoke":%s,"body_sha256":%q,"atomic_switch":true,"network_internal":true,"published_ports":[],"public_traffic":false,"secrets_exposed":false,"release_id":1,"idempotent":false}`,
		slug, imageID, containerName(eid1), smokeJSON("v1"), smokeJSON("v1"), hash("v1")))
	h.prober.Push("v2").Push("v2")
	expect(t, h.deploy(eid2), 200, fmt.Sprintf(
		`{"ok":true,"status":"active","project_slug":%q,"artifact_image_id":%q,"container_name":%q,"previous_release_id":1,"pre_switch_smoke":%s,"post_switch_smoke":%s,"body_sha256":%q,"atomic_switch":true,"network_internal":true,"published_ports":[],"public_traffic":false,"secrets_exposed":false,"release_id":2,"idempotent":false}`,
		slug, imageID, containerName(eid2), smokeJSON("v2"), smokeJSON("v2"), hash("v2")))

	// Rollback smokes the standby container before and after the switch.
	h.prober.Push("v1").Push("v1")
	got := h.rollback(crb1)
	want := fmt.Sprintf(`{"ok":true,"status":"rolled_back","from_release_id":2,"to_release_id":1,"artifact_image_id":%q,"body_sha256":%q,"atomic_switch":true,"public_traffic":false,"secrets_exposed":false}`,
		imageID, hash("v1"))
	expect(t, got, 200, want)

	snap, err := h.store.Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if *snap.CurrentReleaseID != 1 {
		t.Fatalf("current = %d", *snap.CurrentReleaseID)
	}
	if snap.Releases[0].Status != state.StatusActive || snap.Releases[1].Status != state.StatusRolledBack {
		t.Fatalf("statuses = %q/%q", snap.Releases[0].Status, snap.Releases[1].Status)
	}

	status := h.do(http.MethodGet, "/v1/status", "", true)
	if status.code != 200 {
		t.Fatalf("status code = %d", status.code)
	}
	var parsed struct {
		Current struct {
			ID         int64  `json:"id"`
			Status     string `json:"status"`
			ResultJSON string `json:"result_json"`
		} `json:"current"`
		History []struct {
			ID int64 `json:"id"`
		} `json:"history"`
	}
	if err := json.Unmarshal([]byte(status.body), &parsed); err != nil {
		t.Fatalf("status body: %v (%s)", err, status.body)
	}
	if parsed.Current.ID != 1 || parsed.Current.Status != "active" || parsed.Current.ResultJSON == "" {
		t.Fatalf("current = %+v", parsed.Current)
	}
	if len(parsed.History) != 2 || parsed.History[0].ID != 2 || parsed.History[1].ID != 1 {
		t.Fatalf("history = %+v", parsed.History)
	}
}

func TestRollbackErrors(t *testing.T) {
	t.Run("current missing", func(t *testing.T) {
		h := newHarness(t, nil)
		expectError(t, h.rollback(crb1), 400, "current_missing")
	})
	t.Run("previous missing", func(t *testing.T) {
		h := newHarness(t, nil)
		h.prober.Push("v1").Push("v1")
		expect(t, h.deploy(eid1), 200, fmt.Sprintf(
			`{"ok":true,"status":"active","project_slug":%q,"artifact_image_id":%q,"container_name":%q,"previous_release_id":null,"pre_switch_smoke":%s,"post_switch_smoke":%s,"body_sha256":%q,"atomic_switch":true,"network_internal":true,"published_ports":[],"public_traffic":false,"secrets_exposed":false,"release_id":1,"idempotent":false}`,
			slug, imageID, containerName(eid1), smokeJSON("v1"), smokeJSON("v1"), hash("v1")))
		expectError(t, h.rollback(crb1), 400, "previous_missing")
	})
	t.Run("invalid execution id", func(t *testing.T) {
		h := newHarness(t, nil)
		expectError(t, h.rollback("can_0123456789abcdef01234567"), 400, "invalid_execution_id")
	})
	t.Run("wrong slug", func(t *testing.T) {
		h := newHarness(t, nil)
		got := h.do(http.MethodPost, "/v1/rollback",
			fmt.Sprintf(`{"project_slug":"outro","execution_id":%q}`, crb1), true)
		expectError(t, got, 400, "invalid_request")
	})
	t.Run("unknown key", func(t *testing.T) {
		h := newHarness(t, nil)
		got := h.do(http.MethodPost, "/v1/rollback",
			fmt.Sprintf(`{"project_slug":%q,"execution_id":%q,"x":1}`, slug, crb1), true)
		expectError(t, got, 400, "invalid_request")
	})
}

func TestRollbackContentNotDistinctFailsClosed(t *testing.T) {
	h := newHarness(t, nil)
	h.prober.Push("v1").Push("v1")
	h.deploy(eid1)
	h.prober.Push("v2").Push("v2")
	h.deploy(eid2)

	aliasConnectsBefore := aliasConnects(h.engine)
	h.prober.Push("v2") // standby body equals the current release body
	got := h.rollback(crb1)
	expectRuntimeError(t, got, 502, executor.WireRuntimeError)
	if aliasConnects(h.engine) != aliasConnectsBefore {
		t.Fatal("alias moved despite rollback_content_not_distinct")
	}
	snap, _ := h.store.Load(t.Context())
	if *snap.CurrentReleaseID != 2 {
		t.Fatalf("current changed to %d", *snap.CurrentReleaseID)
	}
}

func TestUnknownRoutes(t *testing.T) {
	h := newHarness(t, nil)
	expectError(t, h.do(http.MethodGet, "/v1/nope", "", true), 404, "not_found")
	expectError(t, h.do(http.MethodPost, "/v1/nope", `{}`, true), 404, "not_found")
	// Python parses the body before routing, so invalid JSON wins over 404.
	expectError(t, h.do(http.MethodPost, "/v1/nope", `{bad`, true), 400, "invalid_json")
	// PUT has no do_PUT in Python (501 HTML); the Go handler answers JSON 405.
	expectError(t, h.do(http.MethodPut, "/v1/status", "", true), 405, "method_not_allowed")
}

func TestNewEndpoints(t *testing.T) {
	h := newHarness(t, nil)
	expect(t, h.do(http.MethodGet, "/healthz", "", false), 200, fmt.Sprintf(
		`{"ok":true,"service":"production-canary-executor","version":%q,"public_traffic":false}`, version.Version))
	expect(t, h.do(http.MethodGet, "/readyz", "", false), 200, fmt.Sprintf(
		`{"ok":true,"version":%q,"checks":{"docker":"ok","state":"ok"}}`, version.Version))

	h.engine.PingFn = func(_ context.Context) error { return errors.New("daemon down") }
	expect(t, h.do(http.MethodGet, "/readyz", "", false), 503, fmt.Sprintf(
		`{"ok":false,"version":%q,"checks":{"docker":"error","state":"ok"}}`, version.Version))
}

func TestMetricsEndpoint(t *testing.T) {
	h := newHarness(t, nil)
	h.prober.Push("v1").Push("v1")
	h.deploy(eid1)
	got := h.do(http.MethodGet, "/metrics", "", false)
	if got.code != 200 {
		t.Fatalf("code = %d", got.code)
	}
	if !strings.HasPrefix(got.hdr.Get("Content-Type"), "text/plain; version=0.0.4") {
		t.Errorf("Content-Type = %q", got.hdr.Get("Content-Type"))
	}
	for _, want := range []string{
		`cloudiff_executor_requests_total{op="deploy",code="200"} 1`,
		`cloudiff_executor_deploys_total{outcome="active"} 1`,
		`cloudiff_executor_idempotent_replays_total 0`,
	} {
		if !strings.Contains(got.body, want) {
			t.Errorf("missing %q in metrics", want)
		}
	}
}

func TestDeployIsSerializedAndRejectsExcessWith503(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	h := newHarness(t, func(cfg *executor.Config) { cfg.LockWait = 50 * time.Millisecond })
	var once sync.Once
	h.engine.Hook = func(op string) {
		if op == "container_create" {
			once.Do(func() { close(entered) })
			<-release
		}
	}
	h.prober.Push("v1").Push("v1")

	firstDone := make(chan response, 1)
	go func() { firstDone <- h.deploy(eid1) }()
	<-entered

	second := h.deploy(eid2)
	expectRuntimeError(t, second, 503, "busy")
	if second.hdr.Get("Retry-After") != "2" {
		t.Errorf("Retry-After = %q", second.hdr.Get("Retry-After"))
	}

	close(release)
	first := <-firstDone
	if first.code != 200 {
		t.Fatalf("first deploy = %d %s", first.code, first.body)
	}
	if h.engine.Count("container_create") != 1 {
		t.Fatalf("create calls = %d", h.engine.Count("container_create"))
	}
}

func TestStatusHistoryCapsAtTen(t *testing.T) {
	h := newHarness(t, nil)
	for i := 1; i <= 11; i++ {
		body := fmt.Sprintf("body-%d", i)
		h.prober.Push(body).Push(body)
		eid := fmt.Sprintf("can_%024x", i)
		got := h.deploy(eid)
		if got.code != 200 {
			t.Fatalf("deploy %d = %d %s", i, got.code, got.body)
		}
	}
	status := h.do(http.MethodGet, "/v1/status", "", true)
	var parsed struct {
		Current struct {
			ID int64 `json:"id"`
		} `json:"current"`
		History []struct {
			ID int64 `json:"id"`
		} `json:"history"`
	}
	if err := json.Unmarshal([]byte(status.body), &parsed); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if parsed.Current.ID != 11 {
		t.Fatalf("current = %d", parsed.Current.ID)
	}
	if len(parsed.History) != 10 {
		t.Fatalf("history = %d, want 10", len(parsed.History))
	}
	if parsed.History[0].ID != 11 || parsed.History[9].ID != 2 {
		t.Fatalf("history ids = %+v", parsed.History)
	}
}

func aliasConnects(f *enginetest.Fake) int {
	n := 0
	for _, c := range f.CallsOf("network_connect") {
		if len(c.Aliases) > 0 {
			n++
		}
	}
	return n
}
