package preview

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestCreateNewPreview(t *testing.T) {
	rig := newTestRig(t)
	req := validCreate()

	outcome, aerr := rig.svc.Create(context.Background(), req)
	if aerr != nil {
		t.Fatalf("Create: unexpected error %v", aerr)
	}
	if outcome.Replay || outcome.Created == nil {
		t.Fatalf("expected a created outcome, got %+v", outcome)
	}
	got := outcome.Created
	if !got.OK || got.Idempotent {
		t.Errorf("ok/idempotent = %v/%v", got.OK, got.Idempotent)
	}
	if got.PreviewID != req.PreviewID {
		t.Errorf("preview_id = %q", got.PreviewID)
	}
	wantURL := "https://cloudiff.duckdns.org/preview/" + req.PreviewID + "/"
	if got.URL != wantURL {
		t.Errorf("url = %q, want %q", got.URL, wantURL)
	}
	if got.Status != StatusActive {
		t.Errorf("status = %q", got.Status)
	}
	if want := int64(1_700_000_000 + 3600); got.ExpiresAt != want {
		t.Errorf("expires_at = %d, want %d", got.ExpiresAt, want)
	}
	if got.SiteDigest != req.ImmutableSourceDigest {
		t.Errorf("site_digest = %q", got.SiteDigest)
	}
	if got.ImageUser != ContainerUser {
		t.Errorf("image_user = %q", got.ImageUser)
	}
	if got.Network != DefaultNetwork {
		t.Errorf("network = %q", got.Network)
	}
	if len(got.PublishedPorts) != 0 {
		t.Errorf("published_ports = %v, want empty", got.PublishedPorts)
	}
	if got.SecretsExposed {
		t.Error("secrets_exposed must be false")
	}

	specs := rig.docker.createdSpecs()
	if len(specs) != 1 {
		t.Fatalf("docker creates = %d, want 1", len(specs))
	}
	spec := specs[0]
	if spec.Name != "cloudif-prv-0123456789abcdef0123" {
		t.Errorf("container name = %q", spec.Name)
	}
	if spec.Image != req.ArtifactImageID {
		t.Errorf("image = %q", spec.Image)
	}
	if spec.User != ContainerUser {
		t.Errorf("user = %q", spec.User)
	}
	if spec.Network != DefaultNetwork {
		t.Errorf("network = %q", spec.Network)
	}
	if !spec.Readonly {
		t.Error("readonly must be true")
	}
	if spec.Tmpfs[TmpfsPath] != TmpfsOptions {
		t.Errorf("tmpfs = %q", spec.Tmpfs[TmpfsPath])
	}
	if spec.Memory != ContainerMemoryBytes {
		t.Errorf("memory = %d", spec.Memory)
	}
	if spec.PidsLimit != ContainerPidsLimit {
		t.Errorf("pids = %d", spec.PidsLimit)
	}
	if len(spec.CapDrop) != 1 || spec.CapDrop[0] != "ALL" {
		t.Errorf("cap_drop = %v", spec.CapDrop)
	}
	if len(spec.SecurityOpt) != 1 || spec.SecurityOpt[0] != "no-new-privileges" {
		t.Errorf("security_opt = %v", spec.SecurityOpt)
	}
	if spec.Labels[LabelProject] != req.ProjectSlug {
		t.Errorf("project label = %q", spec.Labels[LabelProject])
	}
	if spec.Labels[LabelSourceCommit] != req.SourceCommit {
		t.Errorf("source commit label = %q", spec.Labels[LabelSourceCommit])
	}

	stored, found, err := rig.store.Get(context.Background(), req.PreviewID)
	if err != nil || !found {
		t.Fatalf("stored record missing: found=%v err=%v", found, err)
	}
	if stored.Status != StatusActive || stored.SourceCommit != req.SourceCommit {
		t.Errorf("stored record = %+v", stored)
	}
}

func TestCreateIsIdempotent(t *testing.T) {
	rig := newTestRig(t)
	req := validCreate()

	if _, aerr := rig.svc.Create(context.Background(), req); aerr != nil {
		t.Fatalf("first create: %v", aerr)
	}
	outcome, aerr := rig.svc.Create(context.Background(), req)
	if aerr != nil {
		t.Fatalf("replay: %v", aerr)
	}
	if !outcome.Replay || outcome.Replayed == nil {
		t.Fatalf("expected replay outcome, got %+v", outcome)
	}
	if !outcome.Replayed.Idempotent {
		t.Error("idempotent must be true on replay")
	}
	if got := len(rig.docker.createdSpecs()); got != 1 {
		t.Errorf("docker creates = %d, want 1", got)
	}
	if outcome.Replayed.ExpiresAt != 1_700_003_600 {
		t.Errorf("replay expires_at = %d", outcome.Replayed.ExpiresAt)
	}
	if rig.metrics.idempotentReplays != 1 {
		t.Errorf("idempotent replay counter = %d", rig.metrics.idempotentReplays)
	}
}

func TestCreateArtifactMismatch(t *testing.T) {
	rig := newTestRig(t)
	req := validCreate()
	if _, aerr := rig.svc.Create(context.Background(), req); aerr != nil {
		t.Fatalf("seed create: %v", aerr)
	}
	other := validCreate()
	other.ImmutableSourceDigest = hex64('d')

	_, aerr := rig.svc.Create(context.Background(), other)
	if aerr == nil || aerr.Status != 400 || aerr.Code != "preview_artifact_mismatch" {
		t.Fatalf("error = %+v, want 400 preview_artifact_mismatch", aerr)
	}
}

func TestSourceCommitBinding(t *testing.T) {
	rig := newTestRig(t)
	req := validCreate()
	if _, aerr := rig.svc.Create(context.Background(), req); aerr != nil {
		t.Fatalf("create: %v", aerr)
	}

	// Same artifacts, different commit: conflict.
	other := req
	other.SourceCommit = hex40('d')
	_, aerr := rig.svc.Create(context.Background(), other)
	if aerr == nil || aerr.Status != 409 || aerr.Code != "source_commit_mismatch" {
		t.Fatalf("error = %+v, want 409 source_commit_mismatch", aerr)
	}

	// Same commit: idempotent replay.
	outcome, aerr := rig.svc.Create(context.Background(), req)
	if aerr != nil || !outcome.Replay {
		t.Fatalf("replay with same commit: outcome=%+v err=%v", outcome, aerr)
	}
	if outcome.SourceCommit != req.SourceCommit {
		t.Errorf("outcome commit = %q, want %q", outcome.SourceCommit, req.SourceCommit)
	}

	// Retry without the header still exposes the stored commit (D4).
	without := req
	without.SourceCommit = ""
	outcome, aerr = rig.svc.Create(context.Background(), without)
	if aerr != nil || !outcome.Replay {
		t.Fatalf("replay without commit: outcome=%+v err=%v", outcome, aerr)
	}
	if outcome.SourceCommit != req.SourceCommit {
		t.Errorf("replay commit = %q, want stored %q", outcome.SourceCommit, req.SourceCommit)
	}
}

func TestSourceCommitAdoptedOnReplay(t *testing.T) {
	rig := newTestRig(t)
	req := validCreate()
	req.SourceCommit = ""
	if _, aerr := rig.svc.Create(context.Background(), req); aerr != nil {
		t.Fatalf("create: %v", aerr)
	}

	withCommit := req
	withCommit.SourceCommit = hex40('e')
	outcome, aerr := rig.svc.Create(context.Background(), withCommit)
	if aerr != nil || !outcome.Replay {
		t.Fatalf("replay: outcome=%+v err=%v", outcome, aerr)
	}
	stored, _, _ := rig.store.Get(context.Background(), req.PreviewID)
	if stored.SourceCommit != withCommit.SourceCommit {
		t.Errorf("stored commit = %q, want %q", stored.SourceCommit, withCommit.SourceCommit)
	}
}

func TestCreateValidation(t *testing.T) {
	cases := []struct {
		name string
		edit func(*CreateRequest)
		want string
	}{
		{"bad preview id", func(r *CreateRequest) { r.PreviewID = "prv_XYZ" }, "invalid_preview_id"},
		{"project not allowed", func(r *CreateRequest) { r.ProjectSlug = "outro-projeto" }, "project_not_allowed"},
		{"ttl low", func(r *CreateRequest) { r.TTLSeconds = 299 }, "ttl_not_allowed"},
		{"ttl high", func(r *CreateRequest) { r.TTLSeconds = 86401 }, "ttl_not_allowed"},
		{"digest uppercase", func(r *CreateRequest) { r.ImmutableSourceDigest = hex64('A') }, "invalid_immutable_source_digest"},
		{"digest short", func(r *CreateRequest) { r.ImmutableSourceDigest = hex64('b')[:63] }, "invalid_immutable_source_digest"},
		{"image missing prefix", func(r *CreateRequest) { r.ArtifactImageID = hex64('a') }, "invalid_artifact_image_id"},
		{"image uppercase", func(r *CreateRequest) { r.ArtifactImageID = "sha256:" + hex64('A') }, "invalid_artifact_image_id"},
		{"commit too short", func(r *CreateRequest) { r.SourceCommit = "abc" }, "invalid_source_commit"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rig := newTestRig(t)
			req := validCreate()
			tc.edit(&req)
			_, aerr := rig.svc.Create(context.Background(), req)
			if aerr == nil || aerr.Status != 400 || aerr.Code != tc.want {
				t.Fatalf("error = %+v, want 400 %s", aerr, tc.want)
			}
			if got := len(rig.docker.createdSpecs()); got != 0 {
				t.Errorf("no container must be created, got %d", got)
			}
		})
	}
}

func TestTTLBoundariesAccepted(t *testing.T) {
	for _, ttl := range []int64{MinTTLSeconds, MaxTTLSeconds} {
		rig := newTestRig(t)
		req := validCreate()
		req.TTLSeconds = ttl
		outcome, aerr := rig.svc.Create(context.Background(), req)
		if aerr != nil || outcome.Created == nil {
			t.Fatalf("ttl %d: outcome=%+v err=%v", ttl, outcome, aerr)
		}
		if want := int64(1_700_000_000) + ttl; outcome.Created.ExpiresAt != want {
			t.Errorf("ttl %d: expires_at=%d want %d", ttl, outcome.Created.ExpiresAt, want)
		}
	}
}

func TestImageMustBeRootless(t *testing.T) {
	accepted := []string{"65532:65532", "1000:1000", "nobody"}
	rejected := []string{"", "0", "0:0", "root", "root:root"}
	for _, user := range accepted {
		t.Run("accept_"+user, func(t *testing.T) {
			rig := newTestRig(t)
			rig.docker.imageUser = user
			if _, aerr := rig.svc.Create(context.Background(), validCreate()); aerr != nil {
				t.Fatalf("user %q rejected: %v", user, aerr)
			}
		})
	}
	for _, user := range rejected {
		t.Run("reject_"+user, func(t *testing.T) {
			rig := newTestRig(t)
			rig.docker.imageUser = user
			_, aerr := rig.svc.Create(context.Background(), validCreate())
			if aerr == nil || aerr.Status != 400 || aerr.Code != "artifact_image_not_rootless" {
				t.Fatalf("user %q: error = %+v, want artifact_image_not_rootless", user, aerr)
			}
		})
	}
}

func TestImageNotFound(t *testing.T) {
	rig := newTestRig(t)
	rig.docker.imageErr = ErrImageNotFound
	_, aerr := rig.svc.Create(context.Background(), validCreate())
	if aerr == nil || aerr.Status != 400 || aerr.Code != "artifact_image_not_found" {
		t.Fatalf("error = %+v", aerr)
	}
}

func TestImageInspectDockerUnavailable(t *testing.T) {
	rig := newTestRig(t)
	rig.docker.imageErr = errors.New("dial unix /var/run/docker.sock: connect: no such file")
	_, aerr := rig.svc.Create(context.Background(), validCreate())
	if aerr == nil || aerr.Status != 503 || aerr.Code != "docker_unavailable" {
		t.Fatalf("error = %+v", aerr)
	}
	if aerr.RetryAfterSeconds != 1 {
		t.Errorf("retry after = %d", aerr.RetryAfterSeconds)
	}
}

func TestNetworkMissing(t *testing.T) {
	rig := newTestRig(t)
	rig.docker.networkExists = false
	_, aerr := rig.svc.Create(context.Background(), validCreate())
	if aerr == nil || aerr.Status != 400 || aerr.Code != "network_not_found" {
		t.Fatalf("error = %+v, want network_not_found", aerr)
	}
	if got := len(rig.docker.createdSpecs()); got != 0 {
		t.Errorf("no container must be created, got %d", got)
	}
}

func TestContainerCreateFailure(t *testing.T) {
	rig := newTestRig(t)
	rig.docker.createErr = errors.New("docker: port already allocated")
	_, aerr := rig.svc.Create(context.Background(), validCreate())
	if aerr == nil || aerr.Status != 500 || aerr.Code != "container_create_failed" {
		t.Fatalf("error = %+v", aerr)
	}
	if _, found, _ := rig.store.Get(context.Background(), validCreate().PreviewID); found {
		t.Error("no record must be written on docker failure")
	}
	removed := rig.docker.removedNames()
	if len(removed) == 0 || removed[len(removed)-1] != "cloudif-prv-0123456789abcdef0123" {
		t.Errorf("rollback removal not attempted: %v", removed)
	}
}

// failingStore wraps a Store with injectable save failures.
type failingStore struct {
	Store
	failSave bool
}

func (f *failingStore) Save(ctx context.Context, p Preview) error {
	if f.failSave {
		return errors.New("disk full")
	}
	return f.Store.Save(ctx, p)
}

func TestStateWriteFailureRollsBackContainer(t *testing.T) {
	cfg := testConfig()
	docker := newFakeDocker()
	store := &failingStore{Store: NewMemoryStore(), failSave: true}
	metrics := newMetrics()
	svc := NewService(cfg, docker, store, metrics, discardLogger())
	svc.now = func() time.Time { return time.Unix(1_700_000_000, 0) }

	_, aerr := svc.Create(context.Background(), validCreate())
	if aerr == nil || aerr.Status != 500 || aerr.Code != "state_error" {
		t.Fatalf("error = %+v, want 500 state_error", aerr)
	}
	removed := docker.removedNames()
	if len(removed) == 0 || removed[len(removed)-1] != "cloudif-prv-0123456789abcdef0123" {
		t.Errorf("rollback removal not attempted: %v", removed)
	}
}

func TestGetPreview(t *testing.T) {
	rig := newTestRig(t)
	req := validCreate()
	if _, aerr := rig.svc.Create(context.Background(), req); aerr != nil {
		t.Fatalf("create: %v", aerr)
	}
	view, aerr := rig.svc.Get(context.Background(), req.PreviewID)
	if aerr != nil || view == nil {
		t.Fatalf("get: view=%v err=%v", view, aerr)
	}
	if !view.ContainerRunning {
		t.Error("container_running must come from docker inspect")
	}
	if view.SourceCommit != req.SourceCommit {
		t.Errorf("source_commit = %q", view.SourceCommit)
	}
	if view.SecretsExposed {
		t.Error("secrets_exposed must be false")
	}

	missing, aerr := rig.svc.Get(context.Background(), "prv_aaaaaaaaaaaaaaaaaaaa")
	if aerr != nil || missing != nil {
		t.Fatalf("missing: view=%v err=%v", missing, aerr)
	}
	invalid, aerr := rig.svc.Get(context.Background(), "not-a-preview")
	if aerr != nil || invalid != nil {
		t.Fatalf("invalid: view=%v err=%v", invalid, aerr)
	}
}

func TestGetRunningErrorIsReportedAsFalse(t *testing.T) {
	rig := newTestRig(t)
	req := validCreate()
	if _, aerr := rig.svc.Create(context.Background(), req); aerr != nil {
		t.Fatalf("create: %v", aerr)
	}
	rig.docker.runningErr = errors.New("daemon gone")
	view, aerr := rig.svc.Get(context.Background(), req.PreviewID)
	if aerr != nil || view == nil {
		t.Fatalf("get: view=%v err=%v", view, aerr)
	}
	if view.ContainerRunning {
		t.Error("container_running must be false when inspect fails")
	}
}

func TestRemovePreview(t *testing.T) {
	rig := newTestRig(t)
	req := validCreate()
	if _, aerr := rig.svc.Create(context.Background(), req); aerr != nil {
		t.Fatalf("create: %v", aerr)
	}

	result, aerr := rig.svc.Remove(context.Background(), req.PreviewID)
	if aerr != nil {
		t.Fatalf("remove: %v", aerr)
	}
	if !result.Removed || !result.OK || result.PreviewID != req.PreviewID {
		t.Errorf("remove result = %+v", result)
	}
	stored, _, _ := rig.store.Get(context.Background(), req.PreviewID)
	if stored.Status != StatusRemoved {
		t.Errorf("stored status = %q", stored.Status)
	}

	// The legacy service returns removed:true again while the row exists.
	again, aerr := rig.svc.Remove(context.Background(), req.PreviewID)
	if aerr != nil || !again.Removed {
		t.Errorf("second remove = %+v err=%v", again, aerr)
	}

	missing, aerr := rig.svc.Remove(context.Background(), "prv_aaaaaaaaaaaaaaaaaaaa")
	if aerr != nil || missing == nil || !missing.Idempotent || missing.Removed {
		t.Errorf("missing remove = %+v err=%v", missing, aerr)
	}
}

func TestCreateBusyWhenSaturated(t *testing.T) {
	rig := newTestRig(t)
	rig.cfg.MaxConcurrentPreviews = 1
	rig.svc.sem = make(chan struct{}, 1)
	rig.docker.createStarted = make(chan struct{}, 1)
	rig.docker.createBlock = make(chan struct{})

	firstDone := make(chan struct{})
	go func() {
		defer close(firstDone)
		_, _ = rig.svc.Create(context.Background(), validCreate())
	}()
	select {
	case <-rig.docker.createStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("first create never reached docker")
	}

	second := validCreate()
	second.PreviewID = "prv_bbbbbbbbbbbbbbbbbbbb"
	_, aerr := rig.svc.Create(context.Background(), second)
	if aerr == nil || aerr.Status != 503 || aerr.Code != "busy" || aerr.RetryAfterSeconds != 1 {
		t.Fatalf("second create error = %+v, want 503 busy", aerr)
	}

	close(rig.docker.createBlock)
	select {
	case <-firstDone:
	case <-time.After(2 * time.Second):
		t.Fatal("first create did not finish")
	}
}

func TestMetricsCountersTrackLifecycle(t *testing.T) {
	rig := newTestRig(t)
	req := validCreate()
	if _, aerr := rig.svc.Create(context.Background(), req); aerr != nil {
		t.Fatalf("create: %v", aerr)
	}
	if _, aerr := rig.svc.Remove(context.Background(), req.PreviewID); aerr != nil {
		t.Fatalf("remove: %v", aerr)
	}
	rig.metrics.mu.Lock()
	created := rig.metrics.jobs["created"]
	removed := rig.metrics.jobs["removed"]
	active, gone := rig.metrics.previewsActive, rig.metrics.previewsRemoved
	rig.metrics.mu.Unlock()
	if created != 1 || removed != 1 {
		t.Errorf("jobs created=%d removed=%d", created, removed)
	}
	if active != 0 || gone != 1 {
		t.Errorf("previews active=%d removed=%d", active, gone)
	}
}

func TestValidSlugHelper(t *testing.T) {
	for _, slug := range DefaultProjects {
		if !ValidSlug(slug) {
			t.Errorf("default project %q must be a valid slug", slug)
		}
	}
	if ValidSlug(strings.Repeat("a", 64)) {
		t.Error("64-char slug must be rejected")
	}
}

// Concurrent retries of the same preview_id must produce exactly one docker
// effect and N-1 idempotent replays. The per-id lock is the idempotency
// boundary the Python service lacked (CONTRACT.md §6).
func TestConcurrentSameIDCreatesSingleContainer(t *testing.T) {
	rig := newTestRig(t)
	rig.docker.createStarted = make(chan struct{}, 1)
	rig.docker.createBlock = make(chan struct{})

	const requests = 8
	var wg sync.WaitGroup
	outcomes := make([]CreateOutcome, requests)
	errs := make([]*APIError, requests)
	for i := 0; i < requests; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			outcomes[i], errs[i] = rig.svc.Create(context.Background(), validCreate())
		}(i)
	}

	select {
	case <-rig.docker.createStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("no create reached docker")
	}
	close(rig.docker.createBlock)
	wg.Wait()

	if got := len(rig.docker.createdSpecs()); got != 1 {
		t.Fatalf("docker creates = %d, want 1", got)
	}
	var created, replays int
	for i, aerr := range errs {
		if aerr != nil {
			t.Fatalf("request %d: %v", i, aerr)
		}
	}
	for _, out := range outcomes {
		if out.Replay {
			replays++
			continue
		}
		created++
	}
	if created != 1 || replays != requests-1 {
		t.Errorf("created=%d replays=%d, want 1/%d", created, replays, requests-1)
	}
	if got := rig.metrics.idempotentReplays; got != uint64(requests-1) {
		t.Errorf("idempotent replay counter = %d, want %d", got, requests-1)
	}
}
