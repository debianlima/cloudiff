package executor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/debianlima/cloudiff/agents/production-public-executor/internal/config"
	"github.com/debianlima/cloudiff/agents/production-public-executor/internal/docker"
	"github.com/debianlima/cloudiff/agents/production-public-executor/internal/probe"
	"github.com/debianlima/cloudiff/agents/production-public-executor/internal/state"
)

// ---------------------------------------------------------------------------
// fakes

type fakeRuntime struct {
	mu         sync.Mutex
	images     map[string]docker.Image
	containers map[string]*docker.Container
	specs      map[string]docker.CreateSpec
	ips        map[string]string
	nextIP     int
	calls      []string

	failPing         error
	failCreate       error
	failStart        error
	failConnect      error
	failConnectAlias error
	failInspect      map[string]error
	failList         error
	dropEndpoint     map[string]bool
}

func newFakeRuntime() *fakeRuntime {
	return &fakeRuntime{
		images:       map[string]docker.Image{},
		containers:   map[string]*docker.Container{},
		specs:        map[string]docker.CreateSpec{},
		ips:          map[string]string{},
		failInspect:  map[string]error{},
		dropEndpoint: map[string]bool{},
	}
}

func (f *fakeRuntime) record(call string) { f.calls = append(f.calls, call) }

func (f *fakeRuntime) addImage(input, resolved, user string) {
	f.images[input] = docker.Image{ID: resolved, User: user}
}

func copyContainer(c docker.Container) docker.Container {
	out := c
	out.Labels = map[string]string{}
	for k, v := range c.Labels {
		out.Labels[k] = v
	}
	out.Endpoints = map[string]docker.Endpoint{}
	for k, v := range c.Endpoints {
		out.Endpoints[k] = docker.Endpoint{IPAddress: v.IPAddress, Aliases: append([]string(nil), v.Aliases...), Connected: v.Connected}
	}
	return out
}

func (f *fakeRuntime) Ping(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("ping")
	return f.failPing
}

func (f *fakeRuntime) InspectImage(_ context.Context, id string) (docker.Image, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("inspect_image:" + id)
	img, ok := f.images[id]
	if !ok {
		return docker.Image{}, &docker.CommandError{Args: []string{"image", "inspect", id}, Err: errors.New("exit status 1"), Stderr: "No such image"}
	}
	return img, nil
}

func (f *fakeRuntime) InspectContainer(_ context.Context, name string) (docker.Container, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("inspect_container:" + name)
	if err := f.failInspect[name]; err != nil {
		return docker.Container{}, err
	}
	c, ok := f.containers[name]
	if !ok {
		return docker.Container{}, &docker.CommandError{Args: []string{"inspect", name}, Err: errors.New("exit status 1"), Stderr: "No such container"}
	}
	return copyContainer(*c), nil
}

func (f *fakeRuntime) ListContainers(_ context.Context, filters map[string]string) ([]docker.Container, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("list")
	if f.failList != nil {
		return nil, f.failList
	}
	var out []docker.Container
	for _, c := range f.containers {
		match := true
		for k, v := range filters {
			if c.Labels[k] != v {
				match = false
				break
			}
		}
		if match {
			out = append(out, copyContainer(*c))
		}
	}
	return out, nil
}

func (f *fakeRuntime) CreateContainer(_ context.Context, spec docker.CreateSpec) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("create:" + spec.Name)
	if f.failCreate != nil {
		return f.failCreate
	}
	f.specs[spec.Name] = spec
	f.nextIP++
	ip := fmt.Sprintf("10.9.0.%d", f.nextIP)
	f.ips[spec.Name] = ip
	f.containers[spec.Name] = &docker.Container{
		ID:        "id-" + spec.Name,
		Name:      spec.Name,
		Image:     spec.Image,
		State:     "created",
		Labels:    spec.Labels,
		Endpoints: map[string]docker.Endpoint{},
	}
	return nil
}

func (f *fakeRuntime) StartContainer(_ context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("start:" + name)
	if f.failStart != nil {
		return f.failStart
	}
	c, ok := f.containers[name]
	if !ok {
		return &docker.CommandError{Args: []string{"start", name}, Err: errors.New("exit 1")}
	}
	c.State = "running"
	c.Running = true
	return nil
}

func (f *fakeRuntime) RemoveContainer(_ context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("remove:" + name)
	delete(f.containers, name)
	delete(f.specs, name)
	return nil
}

func (f *fakeRuntime) ConnectNetwork(_ context.Context, network, container string, aliases []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("connect:" + network + ":" + container + ":" + strings.Join(aliases, ","))
	if f.failConnect != nil {
		return f.failConnect
	}
	if len(aliases) > 0 && f.failConnectAlias != nil {
		return f.failConnectAlias
	}
	c, ok := f.containers[container]
	if !ok {
		return &docker.CommandError{Args: []string{"network", "connect", network, container}, Err: errors.New("exit 1")}
	}
	if f.dropEndpoint[container] {
		return nil
	}
	c.Endpoints[network] = docker.Endpoint{IPAddress: f.ips[container], Aliases: append([]string(nil), aliases...), Connected: true}
	if len(aliases) > 0 {
		// The routing alias is only attached to a serving container in
		// production; model that in the fake as well.
		c.Running = true
		c.State = "running"
	}
	return nil
}

func (f *fakeRuntime) DisconnectNetwork(_ context.Context, network, container string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("disconnect:" + network + ":" + container)
	if c, ok := f.containers[container]; ok {
		delete(c.Endpoints, network)
	}
	return nil
}

func (f *fakeRuntime) container(name string) docker.Container {
	f.mu.Lock()
	defer f.mu.Unlock()
	c, ok := f.containers[name]
	if !ok {
		return docker.Container{}
	}
	return copyContainer(*c)
}

func (f *fakeRuntime) countCreated() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if strings.HasPrefix(c, "create:") {
			n++
		}
	}
	return n
}

type proberResult struct {
	sample probe.Sample
	err    error
}

type fakeProber struct {
	mu    sync.Mutex
	items []proberResult
	calls []string
}

func (f *fakeProber) set(items ...proberResult) {
	f.mu.Lock()
	f.items = items
	f.calls = nil
	f.mu.Unlock()
}

func (f *fakeProber) Get(_ context.Context, rawURL string, _ time.Duration) (probe.Sample, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	idx := len(f.calls)
	f.calls = append(f.calls, rawURL)
	if idx < len(f.items) {
		return f.items[idx].sample, f.items[idx].err
	}
	if len(f.items) > 0 {
		last := f.items[len(f.items)-1]
		return last.sample, last.err
	}
	return probe.Sample{}, errors.New("fake prober has no response")
}

func (f *fakeProber) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

// ---------------------------------------------------------------------------
// harness

type harness struct {
	svc    *Service
	rt     *fakeRuntime
	prober *fakeProber
	cfg    config.Config
	store  *state.Store
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	cfg := config.Default()
	cfg.Token = "test-token"
	cfg.StateDir = t.TempDir()
	cfg.ExternalHealthURL = "http://gateway.test/production/atalhos/"
	cfg.PublicURL = "https://public.test/production/atalhos/"
	cfg.Network = "cloudif-publications"
	cfg.Alias = "cloudif-production-active"
	cfg.ReadinessDelay = 0
	cfg.SwitchDelay = 0
	cfg.InternalProbeTimeout = time.Second
	cfg.ExternalProbeTimeout = time.Second
	store := state.NewStore(cfg.StateDir)
	ledger, err := store.Load()
	if err != nil {
		t.Fatalf("load ledger: %v", err)
	}
	rt := newFakeRuntime()
	prober := &fakeProber{}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	return &harness{
		svc:    New(cfg, rt, prober, store, ledger, logger),
		rt:     rt,
		prober: prober,
		cfg:    cfg,
		store:  store,
	}
}

func (h *harness) reload(t *testing.T) *Service {
	t.Helper()
	ledger, err := h.store.Load()
	if err != nil {
		t.Fatalf("reload ledger: %v", err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	return New(h.cfg, h.rt, h.prober, h.store, ledger, logger)
}

func fixed(n int, ch string) string { return strings.Repeat(ch, n) }

func imageInput(ch string) string { return "sha256:" + fixed(64, ch) }

func executionID(prefix string, ch string) string { return prefix + fixed(24, ch) }

func validDeployRequest(ch string) DeployRequest {
	return DeployRequest{
		ProjectSlug:     config.DefaultProjectSlug,
		ArtifactImageID: imageInput(ch),
		ExecutionID:     executionID("prd_", ch),
	}
}

func (h *harness) readyImage(req DeployRequest, resolvedUser string) string {
	resolved := "sha256:" + fixed(64, "f")
	h.rt.addImage(req.ArtifactImageID, resolved, resolvedUser)
	return resolved
}

// ---------------------------------------------------------------------------
// deploy

func TestDeployFirstReleaseSuccess(t *testing.T) {
	h := newHarness(t)
	req := validDeployRequest("a")
	resolved := h.readyImage(req, "65532:65532")
	h.prober.set(proberResult{sample: probe.Sample{Status: 200, SHA256: "shared", Size: 5}})

	resp, err := h.svc.Deploy(context.Background(), req)
	if err != nil {
		t.Fatalf("Deploy: %v", err)
	}
	if !resp.OK || resp.Status != "active" || resp.Idempotent {
		t.Fatalf("unexpected response: %+v", resp)
	}
	if resp.ReleaseID == nil || *resp.ReleaseID != 1 {
		t.Fatalf("release id = %v", resp.ReleaseID)
	}
	if resp.ArtifactImageID != resolved {
		t.Fatalf("image = %s, want %s", resp.ArtifactImageID, resolved)
	}
	if resp.ContainerName != containerName(req.ExecutionID) {
		t.Fatalf("container = %s", resp.ContainerName)
	}
	if resp.PreviousReleaseID != nil {
		t.Fatalf("previous = %v", resp.PreviousReleaseID)
	}
	if resp.BodySHA256 != "shared" || resp.InternalHealth == nil || resp.ExternalHealth == nil {
		t.Fatalf("health not recorded: %+v", resp)
	}
	if !resp.AtomicSwitch || !resp.PublicTraffic || resp.RollbackReady || resp.SecretsExposed {
		t.Fatalf("boolean contract mismatch: %+v", resp)
	}

	spec := h.rt.specs[resp.ContainerName]
	if spec.Image != resolved || spec.User != "65532:65532" || !spec.ReadOnly {
		t.Fatalf("hardening spec: %+v", spec)
	}
	if spec.Memory != "192m" || spec.PidsLimit != 160 || len(spec.CapDrop) != 1 || spec.CapDrop[0] != "ALL" {
		t.Fatalf("resource limits: %+v", spec)
	}
	if len(spec.SecurityOpts) != 1 || spec.SecurityOpts[0] != "no-new-privileges" {
		t.Fatalf("security opts: %+v", spec)
	}
	if spec.Labels[docker.LabelExecutionID] != req.ExecutionID {
		t.Fatalf("labels: %+v", spec.Labels)
	}
	if spec.Labels[docker.LabelStage] != docker.StageProductionPublic {
		t.Fatalf("stage label: %+v", spec.Labels)
	}

	ep := h.rt.container(resp.ContainerName).Endpoints["cloudif-publications"]
	if !containsAlias(ep.Aliases, "cloudif-production-active") {
		t.Fatalf("alias not attached: %+v", ep)
	}
	if h.svc.ledger.CurrentRelease() == nil || h.svc.ledger.CurrentRelease().ID != 1 {
		t.Fatalf("ledger current: %+v", h.svc.ledger.CurrentRelease())
	}
	if h.svc.ledger.NextReleaseID != 2 {
		t.Fatalf("next release = %d", h.svc.ledger.NextReleaseID)
	}
	if len(h.svc.ledger.Pending) != 0 {
		t.Fatalf("pending not cleared: %+v", h.svc.ledger.Pending)
	}

	// The first deploy must inspect internal then external, in that order.
	if got := h.prober.calls; len(got) != 2 || !strings.HasPrefix(got[0], "http://10.9.0.1:8080/") || got[1] != h.cfg.ExternalHealthURL {
		t.Fatalf("probe order: %v", got)
	}

	// A fresh process must see the same current release.
	restarted := h.reload(t)
	status, err := restarted.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if status.Current == nil || status.Current.ID != 1 || !status.PublicTraffic {
		t.Fatalf("status after reload: %+v", status)
	}
}

func TestDeploySecondReleaseMarksStandbyAndReplays(t *testing.T) {
	h := newHarness(t)
	req1 := validDeployRequest("a")
	h.readyImage(req1, "65532:65532")
	h.prober.set(proberResult{sample: probe.Sample{Status: 200, SHA256: "one", Size: 3}})
	first, err := h.svc.Deploy(context.Background(), req1)
	if err != nil {
		t.Fatalf("first deploy: %v", err)
	}

	req2 := validDeployRequest("b")
	h.readyImage(req2, "65532:65532")
	h.prober.set(proberResult{sample: probe.Sample{Status: 200, SHA256: "two", Size: 3}})
	second, err := h.svc.Deploy(context.Background(), req2)
	if err != nil {
		t.Fatalf("second deploy: %v", err)
	}
	if second.ReleaseID == nil || *second.ReleaseID != 2 {
		t.Fatalf("second release id = %v", second.ReleaseID)
	}
	if second.PreviousReleaseID == nil || *second.PreviousReleaseID != 1 {
		t.Fatalf("previous = %v", second.PreviousReleaseID)
	}
	if !second.RollbackReady {
		t.Fatal("rollback_ready should be true")
	}

	status, _ := h.svc.Status(context.Background())
	if status.Current == nil || status.Current.ID != 2 {
		t.Fatalf("current: %+v", status.Current)
	}
	if len(status.History) != 2 || status.History[0].ID != 2 || status.History[1].ID != 1 {
		t.Fatalf("history: %+v", status.History)
	}
	if status.History[1].Status != "standby" {
		t.Fatalf("release 1 status = %s", status.History[1].Status)
	}
	if old := h.rt.container(first.ContainerName); containsAlias(old.Endpoints["cloudif-publications"].Aliases, h.cfg.Alias) {
		t.Fatal("old release still holds the alias")
	}
	if ep := h.rt.container(second.ContainerName).Endpoints["cloudif-publications"]; !containsAlias(ep.Aliases, h.cfg.Alias) {
		t.Fatalf("new release does not hold the alias: %+v", ep)
	}

	createdBefore := h.rt.countCreated()
	replay, err := h.svc.Deploy(context.Background(), req1)
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	if !replay.Idempotent {
		t.Fatal("replay must be idempotent")
	}
	if replay.ReleaseID != nil {
		t.Fatalf("replay must not include release_id: %v", replay.ReleaseID)
	}
	if replay.BodySHA256 != "one" {
		t.Fatalf("replay body sha = %s", replay.BodySHA256)
	}
	if h.rt.countCreated() != createdBefore {
		t.Fatal("replay created a container")
	}
	// Python inspects the image before checking idempotency.
	if !strings.HasPrefix(h.rt.calls[len(h.rt.calls)-1], "inspect_image:") {
		t.Fatalf("last call = %s", h.rt.calls[len(h.rt.calls)-1])
	}
}

func TestDeployExternalMismatchRevertsAndCleansCandidate(t *testing.T) {
	h := newHarness(t)
	req := validDeployRequest("a")
	h.readyImage(req, "65532:65532")
	h.prober.set(
		proberResult{sample: probe.Sample{Status: 200, SHA256: "internal", Size: 8}},
		proberResult{sample: probe.Sample{Status: 200, SHA256: "external", Size: 8}},
	)

	_, err := h.svc.Deploy(context.Background(), req)
	class, detail, ok := ClassOf(err)
	if !ok || class != "RuntimeError" || detail != "external_health_mismatch" {
		t.Fatalf("err = %v (%s/%s/%v)", err, class, detail, ok)
	}
	if len(h.svc.ledger.Releases) != 0 || len(h.svc.ledger.Pending) != 0 || h.svc.ledger.CurrentReleaseID != nil {
		t.Fatalf("failed deploy left visible state: %+v", h.svc.ledger)
	}
	if h.rt.container(containerName(req.ExecutionID)).Name != "" {
		t.Fatal("unserved candidate was not removed")
	}
	if h.svc.ledger.NextReleaseID != 1 {
		t.Fatalf("failed deploy consumed a release id: %d", h.svc.ledger.NextReleaseID)
	}
}

func TestDeploySecondReleaseMismatchRestoresPreviousAlias(t *testing.T) {
	h := newHarness(t)
	req1 := validDeployRequest("a")
	h.readyImage(req1, "65532:65532")
	h.prober.set(proberResult{sample: probe.Sample{Status: 200, SHA256: "one", Size: 3}})
	if _, err := h.svc.Deploy(context.Background(), req1); err != nil {
		t.Fatalf("first deploy: %v", err)
	}

	req2 := validDeployRequest("b")
	h.readyImage(req2, "65532:65532")
	h.prober.set(
		proberResult{sample: probe.Sample{Status: 200, SHA256: "internal", Size: 8}},
		proberResult{sample: probe.Sample{Status: 200, SHA256: "other", Size: 5}},
	)
	if _, err := h.svc.Deploy(context.Background(), req2); err == nil {
		t.Fatal("expected mismatch")
	}
	if h.svc.ledger.CurrentRelease() == nil || h.svc.ledger.CurrentRelease().ID != 1 {
		t.Fatalf("current changed: %+v", h.svc.ledger.CurrentRelease())
	}
	if h.svc.ledger.CurrentRelease().Status != "active" {
		t.Fatal("previous release is not active")
	}
	prev := h.rt.container(containerName(req1.ExecutionID))
	if !containsAlias(prev.Endpoints["cloudif-publications"].Aliases, h.cfg.Alias) {
		t.Fatalf("previous alias not restored: %+v", prev.Endpoints)
	}
	if h.rt.container(containerName(req2.ExecutionID)).Name != "" {
		t.Fatal("failed candidate was not removed")
	}
}

func TestDeployExternalHTTPErrorReverts(t *testing.T) {
	h := newHarness(t)
	req := validDeployRequest("a")
	h.readyImage(req, "65532:65532")
	h.prober.set(
		proberResult{sample: probe.Sample{Status: 200, SHA256: "ok", Size: 2}},
		proberResult{err: &probe.StatusError{Code: 502}},
	)

	_, err := h.svc.Deploy(context.Background(), req)
	class, _, ok := ClassOf(err)
	if !ok || class != "HTTPError" {
		t.Fatalf("err = %v", err)
	}
	if len(h.svc.ledger.Releases) != 0 {
		t.Fatal("failed deploy recorded a release")
	}
}

func TestDeployValidation(t *testing.T) {
	h := newHarness(t)
	base := validDeployRequest("a")
	cases := []struct {
		name string
		req  DeployRequest
		code string
	}{
		{"slug", DeployRequest{ProjectSlug: "other", ArtifactImageID: base.ArtifactImageID, ExecutionID: base.ExecutionID}, "invalid_request"},
		{"execution", DeployRequest{ProjectSlug: base.ProjectSlug, ArtifactImageID: base.ArtifactImageID, ExecutionID: "prd_short"}, "invalid_execution_id"},
		{"image", DeployRequest{ProjectSlug: base.ProjectSlug, ArtifactImageID: "sha256:abc", ExecutionID: base.ExecutionID}, "invalid_image_id"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := h.svc.Deploy(context.Background(), tc.req)
			code, ok := CodeOf(err)
			if !ok || code != tc.code {
				t.Fatalf("err = %v, want %s", err, tc.code)
			}
		})
	}
}

func TestDeployImageProof(t *testing.T) {
	h := newHarness(t)
	req := validDeployRequest("a")
	h.rt.addImage(req.ArtifactImageID, "sha256:"+fixed(64, "f"), "root")
	_, err := h.svc.Deploy(context.Background(), req)
	if code, ok := CodeOf(err); !ok || code != "image_not_rootless" {
		t.Fatalf("err = %v", err)
	}

	missing := validDeployRequest("b")
	_, err = h.svc.Deploy(context.Background(), missing)
	class, _, ok := ClassOf(err)
	if !ok || class != "CalledProcessError" {
		t.Fatalf("err = %v", err)
	}
}

func TestDeployFailsWhenPreviousContainerIsMissing(t *testing.T) {
	h := newHarness(t)
	// Seed a current release whose container does not exist, matching a
	// manually removed container. The Python executor fails inspection here.
	prevID := int64(1)
	h.svc.ledger.Releases = []state.Release{{
		ID:            1,
		ExecutionID:   executionID("prd_", "9"),
		ImageID:       imageInput("9"),
		ContainerName: containerName(executionID("prd_", "9")),
		Status:        "active",
		CreatedAt:     1,
	}}
	h.svc.ledger.NextReleaseID = 2
	h.svc.ledger.CurrentReleaseID = &prevID
	req := validDeployRequest("a")
	h.readyImage(req, "65532:65532")
	h.prober.set(proberResult{sample: probe.Sample{Status: 200, SHA256: "x", Size: 1}})

	_, err := h.svc.Deploy(context.Background(), req)
	class, _, ok := ClassOf(err)
	if !ok || class != "CalledProcessError" {
		t.Fatalf("err = %v", err)
	}
	if len(h.svc.ledger.Pending) != 0 {
		t.Fatal("pending not cleared")
	}
	if h.rt.container(containerName(req.ExecutionID)).Name != "" {
		t.Fatal("candidate not cleaned")
	}
}

// ---------------------------------------------------------------------------
// rollback

func TestRollbackSuccess(t *testing.T) {
	h := newHarness(t)
	req1 := validDeployRequest("a")
	h.readyImage(req1, "65532:65532")
	h.prober.set(proberResult{sample: probe.Sample{Status: 200, SHA256: "one", Size: 3}})
	if _, err := h.svc.Deploy(context.Background(), req1); err != nil {
		t.Fatal(err)
	}
	req2 := validDeployRequest("b")
	h.readyImage(req2, "65532:65532")
	h.prober.set(proberResult{sample: probe.Sample{Status: 200, SHA256: "two", Size: 3}})
	if _, err := h.svc.Deploy(context.Background(), req2); err != nil {
		t.Fatal(err)
	}

	h.prober.set(proberResult{sample: probe.Sample{Status: 200, SHA256: "one", Size: 3}})
	rb, err := h.svc.Rollback(context.Background(), RollbackRequest{
		ProjectSlug: req1.ProjectSlug,
		ExecutionID: executionID("prb_", "c"),
	})
	if err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	if !rb.OK || rb.Status != "rolled_back" || rb.FromReleaseID != 2 || rb.ToReleaseID != 1 {
		t.Fatalf("response: %+v", rb)
	}
	if rb.ExternalHealth.SHA256 != "one" || !rb.AtomicSwitch || !rb.PublicTraffic || rb.SecretsExposed {
		t.Fatalf("response: %+v", rb)
	}
	status, _ := h.svc.Status(context.Background())
	if status.Current == nil || status.Current.ID != 1 || status.Current.Status != "active" {
		t.Fatalf("current: %+v", status.Current)
	}
	if status.History[0].ID != 2 || status.History[0].Status != "rolled_back" {
		t.Fatalf("history: %+v", status.History)
	}
	if ep := h.rt.container(containerName(req1.ExecutionID)).Endpoints["cloudif-publications"]; !containsAlias(ep.Aliases, h.cfg.Alias) {
		t.Fatalf("alias not on previous: %+v", ep)
	}
	if ep := h.rt.container(containerName(req2.ExecutionID)).Endpoints["cloudif-publications"]; containsAlias(ep.Aliases, h.cfg.Alias) {
		t.Fatalf("alias still on current: %+v", ep)
	}
}

func TestRollbackPreviousMissing(t *testing.T) {
	h := newHarness(t)
	_, err := h.svc.Rollback(context.Background(), RollbackRequest{
		ProjectSlug: config.DefaultProjectSlug,
		ExecutionID: executionID("prb_", "a"),
	})
	if code, ok := CodeOf(err); !ok || code != "previous_missing" {
		t.Fatalf("err = %v", err)
	}
}

func TestRollbackMismatchLeavesLedgerAndAliasOnPrevious(t *testing.T) {
	h := newHarness(t)
	req1 := validDeployRequest("a")
	h.readyImage(req1, "65532:65532")
	h.prober.set(proberResult{sample: probe.Sample{Status: 200, SHA256: "one", Size: 3}})
	if _, err := h.svc.Deploy(context.Background(), req1); err != nil {
		t.Fatal(err)
	}
	req2 := validDeployRequest("b")
	h.readyImage(req2, "65532:65532")
	h.prober.set(proberResult{sample: probe.Sample{Status: 200, SHA256: "two", Size: 3}})
	if _, err := h.svc.Deploy(context.Background(), req2); err != nil {
		t.Fatal(err)
	}

	h.prober.set(
		proberResult{sample: probe.Sample{Status: 200, SHA256: "one", Size: 3}},
		proberResult{sample: probe.Sample{Status: 200, SHA256: "changed", Size: 7}},
	)
	_, err := h.svc.Rollback(context.Background(), RollbackRequest{
		ProjectSlug: req1.ProjectSlug,
		ExecutionID: executionID("prb_", "d"),
	})
	class, detail, ok := ClassOf(err)
	if !ok || class != "RuntimeError" || detail != "rollback_health_mismatch" {
		t.Fatalf("err = %v", err)
	}
	if h.svc.ledger.CurrentRelease() == nil || h.svc.ledger.CurrentRelease().ID != 2 {
		t.Fatalf("ledger changed: %+v", h.svc.ledger.CurrentRelease())
	}
	if h.svc.ledger.CurrentRelease().Status != "active" {
		t.Fatal("current status changed")
	}
	// Routing moved before the digest comparison, exactly like Python.
	if ep := h.rt.container(containerName(req1.ExecutionID)).Endpoints["cloudif-publications"]; !containsAlias(ep.Aliases, h.cfg.Alias) {
		t.Fatalf("alias not on previous: %+v", ep)
	}
}

func TestRollbackReconnectsDetachedPrevious(t *testing.T) {
	h := newHarness(t)
	req1 := validDeployRequest("a")
	h.readyImage(req1, "65532:65532")
	h.prober.set(proberResult{sample: probe.Sample{Status: 200, SHA256: "one", Size: 3}})
	if _, err := h.svc.Deploy(context.Background(), req1); err != nil {
		t.Fatal(err)
	}
	req2 := validDeployRequest("b")
	h.readyImage(req2, "65532:65532")
	h.prober.set(proberResult{sample: probe.Sample{Status: 200, SHA256: "two", Size: 3}})
	if _, err := h.svc.Deploy(context.Background(), req2); err != nil {
		t.Fatal(err)
	}

	oldName := containerName(req1.ExecutionID)
	if err := h.rt.DisconnectNetwork(context.Background(), h.cfg.Network, oldName); err != nil {
		t.Fatal(err)
	}
	h.prober.set(proberResult{sample: probe.Sample{Status: 200, SHA256: "one", Size: 3}})
	if _, err := h.svc.Rollback(context.Background(), RollbackRequest{ProjectSlug: req1.ProjectSlug, ExecutionID: executionID("prb_", "e")}); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	if ep := h.rt.container(oldName).Endpoints[h.cfg.Network]; !containsAlias(ep.Aliases, h.cfg.Alias) {
		t.Fatalf("previous not reattached: %+v", ep)
	}
}

// ---------------------------------------------------------------------------
// concurrency and status

func TestConcurrentDeployOfSameExecutionID(t *testing.T) {
	h := newHarness(t)
	req := validDeployRequest("a")
	h.readyImage(req, "65532:65532")
	h.prober.set(proberResult{sample: probe.Sample{Status: 200, SHA256: "shared", Size: 5}})

	var wg sync.WaitGroup
	results := make([]*DeployResponse, 2)
	errs := make([]error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i], errs[i] = h.svc.Deploy(context.Background(), req)
		}(i)
	}
	wg.Wait()

	fresh, idempotent := 0, 0
	for i := range results {
		if errs[i] != nil {
			t.Fatalf("deploy %d: %v", i, errs[i])
		}
		if results[i].Idempotent {
			idempotent++
		} else {
			fresh++
		}
	}
	if fresh != 1 || idempotent != 1 {
		t.Fatalf("fresh=%d idempotent=%d", fresh, idempotent)
	}
	if h.rt.countCreated() != 1 {
		t.Fatalf("created %d containers", h.rt.countCreated())
	}
	if len(h.svc.ledger.Releases) != 1 {
		t.Fatalf("releases: %+v", h.svc.ledger.Releases)
	}
}

func TestStatusEmptyContract(t *testing.T) {
	h := newHarness(t)
	status, err := h.svc.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !status.OK || status.ProjectSlug != config.DefaultProjectSlug {
		t.Fatalf("status: %+v", status)
	}
	if status.Current != nil || status.PublicTraffic || status.SecretsExposed {
		t.Fatalf("status: %+v", status)
	}
	if status.History == nil || len(status.History) != 0 {
		t.Fatalf("history must be an empty array, got %#v", status.History)
	}
	if status.PublicURL != h.cfg.PublicURL {
		t.Fatalf("public_url: %s", status.PublicURL)
	}
}

// ---------------------------------------------------------------------------
// readiness

func TestReadiness(t *testing.T) {
	h := newHarness(t)
	if err := h.svc.Ready(); err == nil || err.Error() != "readiness_not_checked" {
		t.Fatalf("err = %v", err)
	}
	h.svc.CheckReadiness(context.Background())
	if err := h.svc.Ready(); err != nil {
		t.Fatalf("Ready: %v", err)
	}

	h.rt.mu.Lock()
	h.rt.failPing = errors.New("no daemon")
	h.rt.mu.Unlock()
	h.svc.CheckReadiness(context.Background())
	if err := h.svc.Ready(); err == nil || !strings.Contains(err.Error(), "docker_unavailable") {
		t.Fatalf("err = %v", err)
	}
}

func TestReadinessDetectsDetachedAlias(t *testing.T) {
	h := newHarness(t)
	h.svc.CheckReadiness(context.Background())
	prev := int64(1)
	h.svc.ledger.Releases = []state.Release{{ID: 1, ExecutionID: "prd_x", ContainerName: "c", Status: "active"}}
	h.svc.ledger.CurrentReleaseID = &prev
	h.svc.CheckReadiness(context.Background())
	if err := h.svc.Ready(); err == nil || !strings.Contains(err.Error(), "production_alias_detached") {
		t.Fatalf("err = %v", err)
	}
	h.svc.setAliasPresent(true)
	if err := h.svc.Ready(); err != nil {
		t.Fatalf("Ready: %v", err)
	}
}

// TestReadinessRefreshesAliasFromDocker covers the contract clause that
// readiness must be false as soon as the current release stops holding the
// routing alias, even when the change was made outside this process. Before
// the readiness tick inspected the current container, the cached flag only
// refreshed on a 300 s reconcile.
func TestReadinessRefreshesAliasFromDocker(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	eid := executionID("prd_", "a")
	name := containerName(eid)
	if err := h.rt.CreateContainer(ctx, docker.CreateSpec{Name: name, Image: imageInput("a")}); err != nil {
		t.Fatal(err)
	}
	if err := h.rt.ConnectNetwork(ctx, h.cfg.Network, name, []string{h.cfg.Alias}); err != nil {
		t.Fatal(err)
	}
	prev := int64(1)
	h.svc.ledger.Releases = []state.Release{{ID: 1, ExecutionID: eid, ContainerName: name, Status: "active"}}
	h.svc.ledger.CurrentReleaseID = &prev

	h.svc.CheckReadiness(ctx)
	if err := h.svc.Ready(); err != nil {
		t.Fatalf("ready with alias attached: %v", err)
	}

	// An operator detaches the alias without touching the ledger.
	if err := h.rt.DisconnectNetwork(ctx, h.cfg.Network, name); err != nil {
		t.Fatal(err)
	}
	if err := h.rt.ConnectNetwork(ctx, h.cfg.Network, name, nil); err != nil {
		t.Fatal(err)
	}
	h.svc.CheckReadiness(ctx)
	if err := h.svc.Ready(); err == nil || !strings.Contains(err.Error(), "production_alias_detached") {
		t.Fatalf("ready after external detach: %v", err)
	}

	// Restoring the alias makes it ready again on the next tick.
	if err := h.rt.DisconnectNetwork(ctx, h.cfg.Network, name); err != nil {
		t.Fatal(err)
	}
	if err := h.rt.ConnectNetwork(ctx, h.cfg.Network, name, []string{h.cfg.Alias}); err != nil {
		t.Fatal(err)
	}
	h.svc.CheckReadiness(ctx)
	if err := h.svc.Ready(); err != nil {
		t.Fatalf("ready after restore: %v", err)
	}
}

// blockingRuntime stalls image inspection so a deploy stays in flight while
// the test reads status.
type blockingRuntime struct {
	*fakeRuntime
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (b *blockingRuntime) InspectImage(ctx context.Context, id string) (docker.Image, error) {
	b.once.Do(func() { close(b.started) })
	select {
	case <-b.release:
	case <-ctx.Done():
		return docker.Image{}, ctx.Err()
	}
	return b.fakeRuntime.InspectImage(ctx, id)
}

// TestStatusDoesNotBlockOnDeploy keeps /v1/status responsive while a mutation
// holds the write lock, matching Python's ThreadingHTTPServer.
func TestStatusDoesNotBlockOnDeploy(t *testing.T) {
	h := newHarness(t)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	block := &blockingRuntime{fakeRuntime: h.rt, started: make(chan struct{}), release: make(chan struct{})}
	svc := New(h.cfg, block, h.prober, h.store, state.New(), logger)

	req := validDeployRequest("a")
	h.readyImage(req, "65532:65532")
	h.prober.set(proberResult{sample: probe.Sample{Status: 200, SHA256: "shared", Size: 5}})

	deployed := make(chan error, 1)
	go func() {
		_, err := svc.Deploy(context.Background(), req)
		deployed <- err
	}()
	<-block.started

	type result struct {
		status *StatusResponse
		err    error
	}
	statusCh := make(chan result, 1)
	go func() {
		s, err := svc.Status(context.Background())
		statusCh <- result{status: s, err: err}
	}()

	select {
	case got := <-statusCh:
		if got.err != nil {
			t.Fatalf("Status: %v", got.err)
		}
		if got.status.Current != nil || got.status.PublicTraffic {
			t.Fatalf("status during deploy exposed an uncommitted release: %+v", got.status.Current)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Status blocked behind an in-flight deploy")
	}

	close(block.release)
	if err := <-deployed; err != nil {
		t.Fatalf("Deploy: %v", err)
	}
	after, err := svc.Status(context.Background())
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if after.Current == nil || after.Current.ID != 1 || !after.PublicTraffic {
		t.Fatalf("status after deploy: %+v", after)
	}
}

// ---------------------------------------------------------------------------
// reconcile

func TestReconcileAdoptsRunningAliasContainer(t *testing.T) {
	h := newHarness(t)
	eid := executionID("prd_", "a")
	name := containerName(eid)
	if err := h.rt.CreateContainer(context.Background(), docker.CreateSpec{
		Name:  name,
		Image: imageInput("a"),
		Labels: map[string]string{
			docker.LabelProject:     config.DefaultProjectSlug,
			docker.LabelStage:       docker.StageProductionPublic,
			docker.LabelExecutionID: eid,
			docker.LabelImageID:     imageInput("a"),
			docker.LabelCreatedAt:   "1700000000",
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := h.rt.ConnectNetwork(context.Background(), h.cfg.Network, name, []string{h.cfg.Alias}); err != nil {
		t.Fatal(err)
	}

	report, err := h.svc.Reconcile(context.Background())
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if report.Finalized != 1 || !report.AliasPresent {
		t.Fatalf("report: %+v", report)
	}
	cur := h.svc.ledger.CurrentRelease()
	if cur == nil || cur.ExecutionID != eid || cur.Status != "active" {
		t.Fatalf("current: %+v", cur)
	}
	if h.svc.ledger.NextReleaseID != 2 {
		t.Fatalf("next = %d", h.svc.ledger.NextReleaseID)
	}
	h.svc.CheckReadiness(context.Background())
	if err := h.svc.Ready(); err != nil {
		t.Fatalf("Ready: %v", err)
	}
}

func TestReconcileRecognizesPreCutoverContainerWithoutLabels(t *testing.T) {
	h := newHarness(t)
	name := "cloudif-prod-public-legacy000001"
	id := int64(1)
	h.svc.ledger.Releases = []state.Release{{
		ID:            id,
		ExecutionID:   executionID("prd_", "9"),
		ImageID:       imageInput("9"),
		ContainerName: name,
		Status:        "active",
		CreatedAt:     1,
	}}
	h.svc.ledger.NextReleaseID = 2
	h.svc.ledger.CurrentReleaseID = &id
	if err := h.store.Save(h.svc.ledger); err != nil {
		t.Fatal(err)
	}
	// Python created this container, so it has no cloudif.* labels.
	if err := h.rt.CreateContainer(context.Background(), docker.CreateSpec{Name: name}); err != nil {
		t.Fatal(err)
	}
	if err := h.rt.ConnectNetwork(context.Background(), h.cfg.Network, name, []string{h.cfg.Alias}); err != nil {
		t.Fatal(err)
	}

	report, err := h.svc.Reconcile(context.Background())
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if !report.AliasPresent || report.Finalized != 0 {
		t.Fatalf("report: %+v", report)
	}
	if len(h.svc.ledger.Releases) != 1 {
		t.Fatalf("releases changed: %+v", h.svc.ledger.Releases)
	}
	h.svc.CheckReadiness(context.Background())
	if err := h.svc.Ready(); err != nil {
		t.Fatalf("Ready: %v", err)
	}
}

func TestReconcileFinalizesPendingAfterCrash(t *testing.T) {
	h := newHarness(t)
	prevID := int64(1)
	h.svc.ledger.Releases = []state.Release{{
		ID:            1,
		ExecutionID:   executionID("prd_", "9"),
		ImageID:       imageInput("9"),
		ContainerName: containerName(executionID("prd_", "9")),
		Status:        "active",
		CreatedAt:     1,
	}}
	h.svc.ledger.NextReleaseID = 2
	h.svc.ledger.CurrentReleaseID = &prevID
	eid := executionID("prd_", "a")
	name := containerName(eid)
	h.svc.ledger.Pending = []state.Pending{{
		ExecutionID:       eid,
		ContainerName:     name,
		ImageID:           imageInput("a"),
		CreatedAt:         2,
		PreviousReleaseID: &prevID,
	}}
	if err := h.store.Save(h.svc.ledger); err != nil {
		t.Fatal(err)
	}
	if err := h.rt.CreateContainer(context.Background(), docker.CreateSpec{Name: name, Labels: map[string]string{
		docker.LabelProject:     config.DefaultProjectSlug,
		docker.LabelStage:       docker.StageProductionPublic,
		docker.LabelExecutionID: eid,
		docker.LabelImageID:     imageInput("a"),
	}}); err != nil {
		t.Fatal(err)
	}
	if err := h.rt.ConnectNetwork(context.Background(), h.cfg.Network, name, []string{h.cfg.Alias}); err != nil {
		t.Fatal(err)
	}

	report, err := h.svc.Reconcile(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if report.Finalized != 1 {
		t.Fatalf("report: %+v", report)
	}
	cur := h.svc.ledger.CurrentRelease()
	if cur == nil || cur.ExecutionID != eid || cur.ID != 2 || cur.Status != "active" {
		t.Fatalf("current: %+v", cur)
	}
	if len(h.svc.ledger.Pending) != 0 {
		t.Fatalf("pending: %+v", h.svc.ledger.Pending)
	}
	if prev := h.svc.ledger.ReleaseByID(1); prev == nil || prev.Status != "standby" {
		t.Fatalf("previous: %+v", prev)
	}
}

func TestReconcileRemovesUnservedPendingWhenAliasIsHeld(t *testing.T) {
	h := newHarness(t)
	prevID := int64(1)
	h.svc.ledger.Releases = []state.Release{{
		ID:            1,
		ExecutionID:   executionID("prd_", "9"),
		ImageID:       imageInput("9"),
		ContainerName: containerName(executionID("prd_", "9")),
		Status:        "active",
		CreatedAt:     1,
	}}
	h.svc.ledger.NextReleaseID = 2
	h.svc.ledger.CurrentReleaseID = &prevID
	eid := executionID("prd_", "a")
	name := containerName(eid)
	h.svc.ledger.Pending = []state.Pending{{ExecutionID: eid, ContainerName: name, ImageID: imageInput("a")}}
	if err := h.store.Save(h.svc.ledger); err != nil {
		t.Fatal(err)
	}
	// Previous still serves the alias.
	prevName := containerName(executionID("prd_", "9"))
	if err := h.rt.CreateContainer(context.Background(), docker.CreateSpec{Name: prevName, Labels: map[string]string{
		docker.LabelProject:     config.DefaultProjectSlug,
		docker.LabelStage:       docker.StageProductionPublic,
		docker.LabelExecutionID: executionID("prd_", "9"),
		docker.LabelImageID:     imageInput("9"),
	}}); err != nil {
		t.Fatal(err)
	}
	if err := h.rt.ConnectNetwork(context.Background(), h.cfg.Network, prevName, []string{h.cfg.Alias}); err != nil {
		t.Fatal(err)
	}
	// Candidate was created but never switched.
	if err := h.rt.CreateContainer(context.Background(), docker.CreateSpec{Name: name, Labels: map[string]string{
		docker.LabelProject:     config.DefaultProjectSlug,
		docker.LabelStage:       docker.StageProductionPublic,
		docker.LabelExecutionID: eid,
		docker.LabelImageID:     imageInput("a"),
	}}); err != nil {
		t.Fatal(err)
	}
	if err := h.rt.ConnectNetwork(context.Background(), h.cfg.Network, name, nil); err != nil {
		t.Fatal(err)
	}

	report, err := h.svc.Reconcile(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if report.Cleaned != 1 {
		t.Fatalf("report: %+v", report)
	}
	if len(h.svc.ledger.Pending) != 0 {
		t.Fatalf("pending: %+v", h.svc.ledger.Pending)
	}
	if h.rt.container(name).Name != "" {
		t.Fatal("unserved candidate was not removed")
	}
	if ep := h.rt.container(prevName).Endpoints[h.cfg.Network]; !containsAlias(ep.Aliases, h.cfg.Alias) {
		t.Fatalf("previous lost the alias: %+v", ep)
	}
}

func TestReconcileRemovesPendingFromFirstDeployCrash(t *testing.T) {
	h := newHarness(t)
	eid := executionID("prd_", "a")
	name := containerName(eid)
	h.svc.ledger.Pending = []state.Pending{{ExecutionID: eid, ContainerName: name, ImageID: imageInput("a")}}
	if err := h.store.Save(h.svc.ledger); err != nil {
		t.Fatal(err)
	}
	if err := h.rt.CreateContainer(context.Background(), docker.CreateSpec{Name: name, Labels: map[string]string{
		docker.LabelProject:     config.DefaultProjectSlug,
		docker.LabelStage:       docker.StageProductionPublic,
		docker.LabelExecutionID: eid,
	}}); err != nil {
		t.Fatal(err)
	}
	if err := h.rt.ConnectNetwork(context.Background(), h.cfg.Network, name, nil); err != nil {
		t.Fatal(err)
	}

	report, err := h.svc.Reconcile(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if report.Cleaned != 1 || len(h.svc.ledger.Pending) != 0 {
		t.Fatalf("report=%+v pending=%+v", report, h.svc.ledger.Pending)
	}
	if h.rt.container(name).Name != "" {
		t.Fatal("first-deploy orphan was not removed")
	}
}

func TestReconcileDropsPendingWithoutContainer(t *testing.T) {
	h := newHarness(t)
	h.svc.ledger.Pending = []state.Pending{{ExecutionID: "prd_x", ContainerName: "ghost"}}
	if err := h.store.Save(h.svc.ledger); err != nil {
		t.Fatal(err)
	}
	report, err := h.svc.Reconcile(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if report.Cleaned != 1 || len(h.svc.ledger.Pending) != 0 {
		t.Fatalf("report=%+v pending=%+v", report, h.svc.ledger.Pending)
	}
}

func TestReconcileDetectsAmbiguousAlias(t *testing.T) {
	h := newHarness(t)
	for _, ch := range []string{"a", "b"} {
		eid := executionID("prd_", ch)
		name := containerName(eid)
		if err := h.rt.CreateContainer(context.Background(), docker.CreateSpec{Name: name, Labels: map[string]string{
			docker.LabelProject:     config.DefaultProjectSlug,
			docker.LabelStage:       docker.StageProductionPublic,
			docker.LabelExecutionID: eid,
		}}); err != nil {
			t.Fatal(err)
		}
		if err := h.rt.ConnectNetwork(context.Background(), h.cfg.Network, name, []string{h.cfg.Alias}); err != nil {
			t.Fatal(err)
		}
	}
	report, err := h.svc.Reconcile(context.Background())
	if err == nil {
		t.Fatal("expected ambiguous alias error")
	}
	if !report.AliasAmbiguous {
		t.Fatalf("report: %+v", report)
	}
	h.svc.CheckReadiness(context.Background())
	if readyErr := h.svc.Ready(); readyErr == nil || !strings.Contains(readyErr.Error(), "reconcile_failed") {
		t.Fatalf("readiness = %v", readyErr)
	}
}

// ---------------------------------------------------------------------------
// decoding and image proof

func TestDecodeDeploy(t *testing.T) {
	slug := config.DefaultProjectSlug
	eid := executionID("prd_", "a")
	img := imageInput("a")
	valid := fmt.Sprintf(`{"project_slug":%q,"artifact_image_id":%q,"execution_id":%q}`, slug, img, eid)
	if _, err := DecodeDeploy([]byte(valid), slug); err != nil {
		t.Fatalf("valid: %v", err)
	}
	cases := []struct {
		body string
		code string
	}{
		{`{}`, "invalid_request"},
		{`{"project_slug":"other","artifact_image_id":"` + img + `","execution_id":"` + eid + `"}`, "invalid_request"},
		{`{"project_slug":"` + slug + `","artifact_image_id":"` + img + `","execution_id":"bad"}`, "invalid_execution_id"},
		{`{"project_slug":"` + slug + `","artifact_image_id":"bad","execution_id":"` + eid + `"}`, "invalid_image_id"},
		{`{"project_slug":"` + slug + `","artifact_image_id":"` + img + `","execution_id":"` + eid + `","extra":1}`, "invalid_request"},
		{`{not-json`, "invalid_json"},
		{``, "invalid_request"},
		{`{"project_slug":"` + slug + `","artifact_image_id":"` + img + `","execution_id":123}`, "invalid_execution_id"},
		{`{"project_slug":"` + slug + `","artifact_image_id":123,"execution_id":"` + eid + `"}`, "invalid_image_id"},
	}
	for i, tc := range cases {
		_, err := DecodeDeploy([]byte(tc.body), slug)
		code, ok := CodeOf(err)
		if !ok || code != tc.code {
			t.Fatalf("case %d: err = %v, want %s", i, err, tc.code)
		}
	}
}

func TestDecodeRollback(t *testing.T) {
	slug := config.DefaultProjectSlug
	eid := executionID("prb_", "a")
	valid := fmt.Sprintf(`{"project_slug":%q,"execution_id":%q}`, slug, eid)
	if _, err := DecodeRollback([]byte(valid), slug); err != nil {
		t.Fatalf("valid: %v", err)
	}
	for _, body := range []string{
		`{}`,
		fmt.Sprintf(`{"project_slug":"other","execution_id":%q}`, eid),
		fmt.Sprintf(`{"project_slug":%q,"execution_id":"prd_%s"}`, slug, fixed(24, "a")),
		`{"project_slug":"` + slug + `","execution_id":"` + eid + `","x":1}`,
	} {
		if _, err := DecodeRollback([]byte(body), slug); err == nil {
			t.Fatalf("accepted %s", body)
		}
	}
}

func TestRootlessRuleMatchesPython(t *testing.T) {
	for _, user := range []string{"", "0", "root", "0:0", "root:root"} {
		if rootless(user) {
			t.Fatalf("%q accepted", user)
		}
	}
	for _, user := range []string{"65532:65532", "1000", "rootless", "rootless:rootless"} {
		if !rootless(user) {
			t.Fatalf("%q rejected", user)
		}
	}
}

func TestDockerErrorClassMapping(t *testing.T) {
	h := newHarness(t)
	cases := []struct {
		err   error
		class string
	}{
		{&docker.CommandError{Err: exec.ErrNotFound}, "FileNotFoundError"},
		{&docker.CommandError{Err: fs.ErrPermission}, "PermissionError"},
		{&docker.CommandError{Err: errors.New("exit 1")}, "CalledProcessError"},
		{context.DeadlineExceeded, "TimeoutError"},
		{errors.New("other"), "RuntimeError"},
	}
	for _, tc := range cases {
		err := h.svc.dockerError("test", tc.err)
		class, _, ok := ClassOf(err)
		if !ok || class != tc.class {
			t.Fatalf("%v: class = %s, want %s", tc.err, class, tc.class)
		}
	}
}

func TestContainerNameUsesLastTwelveCharacters(t *testing.T) {
	eid := "prd_0123456789abcdef01234567"
	if got, want := containerName(eid), "cloudif-prod-public-cdef01234567"; got != want {
		t.Fatalf("got %s want %s", got, want)
	}
}
