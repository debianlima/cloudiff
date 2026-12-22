package executor

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
	"time"

	"cloudiff.local/production-canary-executor/internal/engine"
	"cloudiff.local/production-canary-executor/internal/engine/enginetest"
	"cloudiff.local/production-canary-executor/internal/logging"
	"cloudiff.local/production-canary-executor/internal/probe"
	"cloudiff.local/production-canary-executor/internal/probe/probetest"
	"cloudiff.local/production-canary-executor/internal/state"
)

const (
	testImageID = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	testEID1    = "can_0123456789abcdef01234567"
	testEID2    = "can_fedcba987654321001234567"
	testCRB1    = "crb_0123456789abcdef01234567"
)

type failingStore struct {
	state.Store
	failDeploy   bool
	failRollback bool
}

func (f *failingStore) CommitDeploy(ctx context.Context, rel state.Release) (state.Release, error) {
	if f.failDeploy {
		return state.Release{}, errors.New("state: disk full")
	}
	return f.Store.CommitDeploy(ctx, rel)
}

func (f *failingStore) CommitRollback(ctx context.Context, fromID, toID int64) error {
	if f.failRollback {
		return errors.New("state: disk full")
	}
	return f.Store.CommitRollback(ctx, fromID, toID)
}

type rig struct {
	svc    *Service
	engine *enginetest.Fake
	prober *probetest.Fake
	store  *failingStore
}

func newRig(t *testing.T) *rig {
	t.Helper()
	eng := enginetest.New()
	pr := probetest.New()
	mem := state.NewMemory()
	fs := &failingStore{Store: mem}
	cfg := DefaultConfig()
	cfg.SettleDelay = time.Nanosecond
	cfg.LockWait = time.Second
	cfg.MutationTimeout = 2 * time.Second
	svc, err := New(cfg, Deps{
		Engine: eng, Prober: pr, Store: fs, Logger: logging.Discard(),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return &rig{svc: svc, engine: eng, prober: pr, store: fs}
}

func (r *rig) seed(t *testing.T, eid, container, body string) state.Release {
	t.Helper()
	rel, err := r.store.Store.CommitDeploy(context.Background(), state.Release{
		ExecutionID:   eid,
		ImageID:       testImageID,
		ContainerName: container,
		Status:        state.StatusActive,
		CreatedAt:     1700000000,
		BodySHA256:    bodyHash(body),
		ResultJSON:    `{"ok":true,"status":"active"}`,
	})
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	return rel
}

func bodyHash(body string) string {
	sum := sha256.Sum256([]byte(body))
	return hex.EncodeToString(sum[:])
}

func TestContainerNameMatchesPythonSuffix(t *testing.T) {
	cases := map[string]string{
		testEID1: "cloudif-prod-canary-ef01234567",
		"abc":    "cloudif-prod-canary-abc",
	}
	for eid, want := range cases {
		if got := containerName(eid); got != want {
			t.Errorf("containerName(%q) = %q, want %q", eid, got, want)
		}
	}
}

func TestInspectImageRootlessRules(t *testing.T) {
	cases := []struct {
		user string
		ok   bool
	}{
		{"65532:65532", true},
		{"1000", true},
		{"1000:1000", true},
		{"", false},
		{"root", false},
		{"root:root", false},
		{"0", false},
		{"0:0", false},
	}
	for _, tc := range cases {
		t.Run("user="+tc.user, func(t *testing.T) {
			eng := enginetest.New()
			eng.ImageFn = func(_ context.Context, ref string) (engine.ImageInfo, error) {
				return engine.ImageInfo{ID: ref, User: tc.user}, nil
			}
			svc, err := New(DefaultConfig(), Deps{Engine: eng, Prober: probetest.New(), Store: state.NewMemory(), Logger: logging.Discard()})
			if err != nil {
				t.Fatal(err)
			}
			_, e := svc.inspectImage(context.Background(), testImageID)
			if tc.ok && e != nil {
				t.Fatalf("user %q rejected: %v", tc.user, e)
			}
			if !tc.ok {
				if e == nil || e.Code != CodeImageNotRootless {
					t.Fatalf("user %q error = %#v", tc.user, e)
				}
			}
		})
	}
}

func TestDeployCompensatesWhenLedgerWriteFails(t *testing.T) {
	r := newRig(t)
	r.seed(t, testEID1, "cloudif-prod-canary-old", "old-body")
	r.store.failDeploy = true
	r.prober.Push("new-body").Push("new-body")

	_, err := r.svc.Deploy(context.Background(), DeployRequest{
		ProjectSlug: DefaultConfig().Slug, ArtifactImageID: testImageID, ExecutionID: testEID2,
	})
	var e *Error
	if !errors.As(err, &e) || e.Kind != KindRuntime || e.Wire != WireOperationalError {
		t.Fatalf("err = %v, want OperationalError", err)
	}

	connects := r.engine.CallsOf("network_connect")
	if len(connects) < 4 {
		t.Fatalf("connects = %+v", connects)
	}
	tail := connects[len(connects)-2:]
	if tail[0].Name != "cloudif-prod-canary-old" || len(tail[0].Aliases) != 1 || tail[0].Aliases[0] != "cloudif-prod-canary" {
		t.Fatalf("previous release was not restored on the alias: %+v", tail[0])
	}
	if tail[1].Name != containerName(testEID2) || len(tail[1].Aliases) != 0 {
		t.Fatalf("new container kept the alias after a failed ledger write: %+v", tail[1])
	}

	snap, _ := r.store.Load(context.Background())
	if len(snap.Releases) != 1 || *snap.CurrentReleaseID != 1 {
		t.Fatalf("ledger changed: %+v", snap)
	}
}

func TestRollbackCompensatesWhenLedgerWriteFails(t *testing.T) {
	r := newRig(t)
	first := r.seed(t, testEID1, "cloudif-prod-canary-old", "old-body")
	second := r.seed(t, testEID2, "cloudif-prod-canary-new", "new-body")
	r.store.failRollback = true
	r.prober.Push("old-body").Push("old-body")

	_, err := r.svc.Rollback(context.Background(), RollbackRequest{
		ProjectSlug: DefaultConfig().Slug, ExecutionID: testCRB1,
	})
	var e *Error
	if !errors.As(err, &e) || e.Wire != WireOperationalError {
		t.Fatalf("err = %v, want OperationalError", err)
	}

	connects := r.engine.CallsOf("network_connect")
	tail := connects[len(connects)-2:]
	if tail[0].Name != second.ContainerName || len(tail[0].Aliases) != 1 {
		t.Fatalf("current release was not restored: %+v (first=%d)", tail[0], first.ID)
	}
	if tail[1].Name != first.ContainerName || len(tail[1].Aliases) != 0 {
		t.Fatalf("previous release kept the alias: %+v", tail[1])
	}
	snap, _ := r.store.Load(context.Background())
	if *snap.CurrentReleaseID != second.ID {
		t.Fatalf("current = %d, want %d", *snap.CurrentReleaseID, second.ID)
	}
}

func TestDeployDoesNotRecordOnPostSmokeFailure(t *testing.T) {
	r := newRig(t)
	r.prober.Push("pre-body").PushError(probe.ErrTimeout)
	_, err := r.svc.Deploy(context.Background(), DeployRequest{
		ProjectSlug: DefaultConfig().Slug, ArtifactImageID: testImageID, ExecutionID: testEID1,
	})
	var e *Error
	if !errors.As(err, &e) || e.Wire != WireTimeoutExpired {
		t.Fatalf("err = %v, want TimeoutExpired", err)
	}
	snap, _ := r.store.Load(context.Background())
	if len(snap.Releases) != 0 {
		t.Fatalf("release recorded after a failed post smoke: %+v", snap.Releases)
	}
}

func TestDeployValidatesSlugAndExecutionBeforeDocker(t *testing.T) {
	r := newRig(t)
	cases := []DeployRequest{
		{ProjectSlug: "outro", ArtifactImageID: testImageID, ExecutionID: testEID1},
		{ProjectSlug: DefaultConfig().Slug, ArtifactImageID: testImageID, ExecutionID: "can_bad"},
		{ProjectSlug: DefaultConfig().Slug, ArtifactImageID: testImageID, ExecutionID: testCRB1},
	}
	for _, req := range cases {
		if _, err := r.svc.Deploy(context.Background(), req); !IsValidation(err) {
			t.Errorf("Deploy(%+v) err = %v, want validation", req, err)
		}
	}
	if got := len(r.engine.Calls()); got != 0 {
		t.Fatalf("engine touched on validation failure: %d calls", got)
	}
}

func TestRollbackUsesPreviousOfCurrentOnly(t *testing.T) {
	r := newRig(t)
	seed := r.seed(t, testEID1, "c1", "old-body")
	r.prober.Push("new-body").Push("new-body")
	if _, err := r.svc.Deploy(context.Background(), DeployRequest{
		ProjectSlug: DefaultConfig().Slug, ArtifactImageID: testImageID, ExecutionID: testEID2,
	}); err != nil {
		t.Fatalf("deploy: %v", err)
	}
	// Rollback smokes the standby container twice (before and after the switch).
	r.prober.Push("old-body").Push("old-body")
	res, err := r.svc.Rollback(context.Background(), RollbackRequest{
		ProjectSlug: DefaultConfig().Slug, ExecutionID: testCRB1,
	})
	if err != nil {
		t.Fatalf("rollback: %v", err)
	}
	if res.FromReleaseID != 2 || res.ToReleaseID != seed.ID {
		t.Fatalf("result = %+v", res)
	}
	if res.ArtifactImageID != testImageID {
		t.Fatalf("image = %q", res.ArtifactImageID)
	}
}

func TestSmokeMapsMissingNetworkToKeyError(t *testing.T) {
	r := newRig(t)
	r.engine.InspectFn = func(_ context.Context, name string) (engine.ContainerInfo, error) {
		return engine.ContainerInfo{Name: name, Running: true, Networks: map[string]engine.NetworkEndpoint{}}, nil
	}
	_, e := r.svc.smoke(context.Background(), "some-container")
	if e == nil || e.Wire != WireKeyError {
		t.Fatalf("error = %#v, want KeyError", e)
	}
}

func TestDeployRestoresPreviousWhenPostSmokeFails(t *testing.T) {
	r := newRig(t)
	r.prober.Push("v1").Push("v1")
	if _, err := r.svc.Deploy(context.Background(), DeployRequest{
		ProjectSlug: DefaultConfig().Slug, ArtifactImageID: testImageID, ExecutionID: testEID1,
	}); err != nil {
		t.Fatalf("first deploy: %v", err)
	}
	// Pre-switch smoke answers, post-switch smoke times out.
	r.prober.Push("v2").PushError(probe.ErrTimeout)
	_, err := r.svc.Deploy(context.Background(), DeployRequest{
		ProjectSlug: DefaultConfig().Slug, ArtifactImageID: testImageID, ExecutionID: testEID2,
	})
	var e *Error
	if !errors.As(err, &e) || e.Wire != WireTimeoutExpired {
		t.Fatalf("err = %v, want TimeoutExpired", err)
	}
	connects := r.engine.CallsOf("network_connect")
	tail := connects[len(connects)-2:]
	if tail[0].Name != containerName(testEID1) || len(tail[0].Aliases) != 1 {
		t.Fatalf("previous release not restored on the alias: %+v", tail[0])
	}
	if tail[1].Name != containerName(testEID2) || len(tail[1].Aliases) != 0 {
		t.Fatalf("failed canary kept the alias: %+v", tail[1])
	}
	snap, _ := r.store.Load(context.Background())
	if len(snap.Releases) != 1 || *snap.CurrentReleaseID != 1 {
		t.Fatalf("ledger = %+v", snap)
	}
}

func TestDeployRemovesAliasWhenFirstReleasePostSmokeFails(t *testing.T) {
	r := newRig(t)
	r.prober.Push("v1").PushError(probe.ErrTimeout)
	_, err := r.svc.Deploy(context.Background(), DeployRequest{
		ProjectSlug: DefaultConfig().Slug, ArtifactImageID: testImageID, ExecutionID: testEID1,
	})
	if err == nil {
		t.Fatal("expected failure")
	}
	connects := r.engine.CallsOf("network_connect")
	last := connects[len(connects)-1]
	if last.Name != containerName(testEID1) || len(last.Aliases) != 0 {
		t.Fatalf("first canary kept the alias after a failed post smoke: %+v", last)
	}
	snap, _ := r.store.Load(context.Background())
	if len(snap.Releases) != 0 || snap.CurrentReleaseID != nil {
		t.Fatalf("ledger = %+v", snap)
	}
}

func TestRollbackRestoresCurrentWhenPostSmokeFails(t *testing.T) {
	r := newRig(t)
	r.seed(t, testEID1, "c1", "old-body")
	second := r.seed(t, testEID2, "c2", "new-body")
	r.prober.Push("old-body").PushError(probe.ErrTimeout)
	_, err := r.svc.Rollback(context.Background(), RollbackRequest{
		ProjectSlug: DefaultConfig().Slug, ExecutionID: testCRB1,
	})
	var e *Error
	if !errors.As(err, &e) || e.Wire != WireTimeoutExpired {
		t.Fatalf("err = %v, want TimeoutExpired", err)
	}
	connects := r.engine.CallsOf("network_connect")
	tail := connects[len(connects)-2:]
	if tail[0].Name != second.ContainerName || len(tail[0].Aliases) != 1 {
		t.Fatalf("current release was not restored: %+v", tail[0])
	}
	if tail[1].Name != "c1" || len(tail[1].Aliases) != 0 {
		t.Fatalf("standby kept the alias: %+v", tail[1])
	}
	snap, _ := r.store.Load(context.Background())
	if *snap.CurrentReleaseID != second.ID {
		t.Fatalf("current = %d, want %d", *snap.CurrentReleaseID, second.ID)
	}
}

func TestDeployRestoresAliasWhenPreviousReconnectFails(t *testing.T) {
	r := newRig(t)
	r.prober.Push("v1").Push("v1")
	if _, err := r.svc.Deploy(context.Background(), DeployRequest{
		ProjectSlug: DefaultConfig().Slug, ArtifactImageID: testImageID, ExecutionID: testEID1,
	}); err != nil {
		t.Fatalf("first deploy: %v", err)
	}
	prevName := containerName(testEID1)
	r.engine.ConnectFn = func(_ context.Context, _, container string, aliases []string) error {
		if container == prevName && len(aliases) == 0 {
			return errors.New("network connect failed")
		}
		return nil
	}
	r.prober.Push("v2").Push("v2")
	_, err := r.svc.Deploy(context.Background(), DeployRequest{
		ProjectSlug: DefaultConfig().Slug, ArtifactImageID: testImageID, ExecutionID: testEID2,
	})
	var e *Error
	if !errors.As(err, &e) || e.Wire != WireCalledProcessError {
		t.Fatalf("err = %v, want CalledProcessError", err)
	}
	connects := r.engine.CallsOf("network_connect")
	restored := false
	for _, c := range connects {
		if c.Name == prevName && len(c.Aliases) == 1 && c.Aliases[0] == "cloudif-prod-canary" {
			restored = true
		}
	}
	if !restored {
		t.Fatalf("previous release never got its alias back: %+v", connects)
	}
	snap, _ := r.store.Load(context.Background())
	if len(snap.Releases) != 1 || *snap.CurrentReleaseID != 1 {
		t.Fatalf("ledger = %+v", snap)
	}
}

func TestStoredResultShapeMatchesPython(t *testing.T) {
	// The stored payload must not carry release_id or idempotent: a replay in
	// Python merges only {'idempotent': true} over the stored dict.
	r := newRig(t)
	r.prober.Push("body").Push("body")
	res, err := r.svc.Deploy(context.Background(), DeployRequest{
		ProjectSlug: DefaultConfig().Slug, ArtifactImageID: testImageID, ExecutionID: testEID1,
	})
	if err != nil {
		t.Fatalf("deploy: %v", err)
	}
	if res.ReleaseID == nil || *res.ReleaseID != 1 || res.Idempotent {
		t.Fatalf("response = %+v", res)
	}
	snap, _ := r.store.Load(context.Background())
	if strings.Contains(snap.Releases[0].ResultJSON, `"release_id"`) || strings.Contains(snap.Releases[0].ResultJSON, "idempotent") {
		t.Fatalf("stored result leaked response-only keys: %s", snap.Releases[0].ResultJSON)
	}
}

func assertDisconnectBeforeAliasRestore(t *testing.T, calls []enginetest.Call, container string) {
	t.Helper()
	connectIdx := -1
	for i, c := range calls {
		if c.Op == "network_connect" && c.Name == container && len(c.Aliases) == 1 && c.Aliases[0] == DefaultConfig().Alias {
			connectIdx = i
		}
	}
	if connectIdx < 0 {
		t.Fatalf("no alias restore connect for %s: %+v", container, calls)
	}
	if connectIdx == 0 || calls[connectIdx-1].Op != "network_disconnect" || calls[connectIdx-1].Name != container {
		t.Fatalf("alias restore for %s was not preceded by disconnect: %+v", container, calls[max(0, connectIdx-1):connectIdx+1])
	}
}

func TestDeployCompensationDisconnectsPreviousBeforeAliasRestore(t *testing.T) {
	r := newRig(t)
	old := r.seed(t, testEID1, "cloudif-prod-canary-old", "old-body")
	r.store.failDeploy = true
	r.prober.Push("new-body").Push("new-body")

	_, err := r.svc.Deploy(context.Background(), DeployRequest{
		ProjectSlug: DefaultConfig().Slug, ArtifactImageID: testImageID, ExecutionID: testEID2,
	})
	if err == nil {
		t.Fatal("expected deploy to fail on ledger write")
	}
	assertDisconnectBeforeAliasRestore(t, r.engine.Calls(), old.ContainerName)
}

func TestRollbackCompensationDisconnectsCurrentBeforeAliasRestore(t *testing.T) {
	r := newRig(t)
	r.seed(t, testEID1, "cloudif-prod-canary-old", "old-body")
	second := r.seed(t, testEID2, "cloudif-prod-canary-new", "new-body")
	r.store.failRollback = true
	r.prober.Push("old-body").Push("old-body")

	_, err := r.svc.Rollback(context.Background(), RollbackRequest{
		ProjectSlug: DefaultConfig().Slug, ExecutionID: testCRB1,
	})
	if err == nil {
		t.Fatal("expected rollback to fail on ledger write")
	}
	assertDisconnectBeforeAliasRestore(t, r.engine.Calls(), second.ContainerName)
}
