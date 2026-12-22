package homologation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"cloudiff.dev/agents/production-homologation-executor/internal/domain"
	"cloudiff.dev/agents/production-homologation-executor/internal/testkit"
)

const testImage = "sha256:" + "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

type recordingMetrics struct {
	mu       sync.Mutex
	jobs     []string
	releases []int
}

func (m *recordingMetrics) ObserveJob(job, result string, d time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.jobs = append(m.jobs, job+":"+result)
}

func (m *recordingMetrics) SetReleases(n int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.releases = append(m.releases, n)
}

func newTestService(t *testing.T) (*Service, *testkit.FakeRuntime, *testkit.FakeStore, *recordingMetrics) {
	t.Helper()
	rt := testkit.NewFakeRuntime()
	store := testkit.NewFakeStore()
	metrics := &recordingMetrics{}
	svc, err := New(store, rt, Options{
		Now:     func() time.Time { return time.Unix(1700000000, 0) },
		Sleep:   func(context.Context, time.Duration) error { return nil },
		Metrics: metrics,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return svc, rt, store, metrics
}

func deployReq(id string) domain.DeployRequest {
	return domain.DeployRequest{ProjectSlug: domain.DefaultProjectSlug, ArtifactImageID: testImage, ExecutionID: id}
}

func TestDeployCreatesAndActivatesRelease(t *testing.T) {
	svc, rt, store, metrics := newTestService(t)
	id := testkit.ExecID(0xab)
	out, err := svc.Deploy(context.Background(), deployReq(id))
	if err != nil {
		t.Fatalf("Deploy: %v", err)
	}
	if out.Created == nil || out.Replay != nil {
		t.Fatalf("outcome = %+v", out)
	}
	created := out.Created
	if !created.OK || created.Status != domain.StatusActive || created.ReleaseID != 1 {
		t.Fatalf("created = %+v", created)
	}
	if created.PreviousReleaseID != nil || created.RollbackReady {
		t.Fatalf("first deploy reports a previous release: %+v", created)
	}
	wantName := domain.ContainerName(id)
	if created.ContainerName != wantName {
		t.Fatalf("container = %q, want %q", created.ContainerName, wantName)
	}
	if created.Runtime.User != domain.ContainerUser || !created.Runtime.ReadOnly || len(created.Runtime.CapDrop) != 1 {
		t.Fatalf("runtime = %+v", created.Runtime)
	}
	if created.Runtime.PublishedPorts == nil {
		t.Fatal("published_ports must be an empty array, not null")
	}
	if created.PreSwitchSmoke.Status != 200 || created.PostSwitchSmoke.SHA256 == "" {
		t.Fatalf("smoke = %+v / %+v", created.PreSwitchSmoke, created.PostSwitchSmoke)
	}
	if created.SecretsExposed {
		t.Fatal("secrets_exposed must be false")
	}

	if store.State.CurrentReleaseID == nil || *store.State.CurrentReleaseID != 1 {
		t.Fatalf("persisted current = %v", store.State.CurrentReleaseID)
	}
	rel := store.State.Releases[0]
	if rel.ExecutionID != id || rel.Status != domain.StatusActive || rel.HealthSHA256 == "" {
		t.Fatalf("persisted release = %+v", rel)
	}
	if rt.AliasByName[wantName] != domain.DefaultAlias {
		t.Fatalf("alias = %q", rt.AliasByName[wantName])
	}
	if got := metrics.jobs; len(got) != 1 || got[0] != "deploy:succeeded" {
		t.Fatalf("metrics = %v", got)
	}

	calls := rt.CallsSnapshot()
	wantPrefix := []string{
		"prove " + testImage,
		"remove " + wantName,
		"create " + wantName + " " + testImage,
		"connect " + domain.DefaultNetwork + " " + wantName + ` alias=""`,
		"start " + wantName,
		"running " + wantName,
		"smoke " + wantName,
	}
	for i, want := range wantPrefix {
		if i >= len(calls) || calls[i] != want {
			t.Fatalf("call %d = %q, want %q (all: %v)", i, safeIndex(calls, i), want, calls)
		}
	}
}

func safeIndex(calls []string, i int) string {
	if i < len(calls) {
		return calls[i]
	}
	return "<missing>"
}

func TestDeploySecondReleaseMovesAliasAndMarksStandby(t *testing.T) {
	svc, rt, store, _ := newTestService(t)
	first, err := svc.Deploy(context.Background(), deployReq(testkit.ExecID(0x01)))
	if err != nil {
		t.Fatalf("first Deploy: %v", err)
	}
	second, err := svc.Deploy(context.Background(), deployReq(testkit.ExecID(0x02)))
	if err != nil {
		t.Fatalf("second Deploy: %v", err)
	}
	if second.Created.PreviousReleaseID == nil || *second.Created.PreviousReleaseID != first.Created.ReleaseID {
		t.Fatalf("previous = %v", second.Created.PreviousReleaseID)
	}
	if !second.Created.RollbackReady {
		t.Fatal("rollback_ready should be true")
	}
	if rt.AliasByName[first.Created.ContainerName] != "" {
		t.Fatalf("old alias not cleared: %q", rt.AliasByName[first.Created.ContainerName])
	}
	if rt.AliasByName[second.Created.ContainerName] != domain.DefaultAlias {
		t.Fatalf("new alias = %q", rt.AliasByName[second.Created.ContainerName])
	}
	if got := store.State.Releases[0].Status; got != domain.StatusStandby {
		t.Fatalf("previous status = %q", got)
	}
	if _, ok := rt.NetworksByName[first.Created.ContainerName][domain.DefaultNetwork]; !ok {
		t.Fatal("previous release must stay attached without the alias")
	}
}

func TestDeployIsIdempotentByExecutionID(t *testing.T) {
	svc, rt, store, metrics := newTestService(t)
	id := testkit.ExecID(0x0a)
	first, err := svc.Deploy(context.Background(), deployReq(id))
	if err != nil {
		t.Fatal(err)
	}
	callsAfterFirst := len(rt.CallsSnapshot())

	out, err := svc.Deploy(context.Background(), deployReq(id))
	if err != nil {
		t.Fatalf("replay Deploy: %v", err)
	}
	if out.Replay == nil || out.Created != nil {
		t.Fatalf("outcome = %+v", out)
	}
	replay := out.Replay
	if !replay.Idempotent || replay.SecretsExposed {
		t.Fatalf("replay flags = %+v", replay)
	}
	if replay.ID != first.Created.ReleaseID || replay.ContainerName != first.Created.ContainerName {
		t.Fatalf("replay = %+v", replay)
	}
	if len(replay.Result) == 0 || !json.Valid(replay.Result) {
		t.Fatalf("replay result = %s", replay.Result)
	}
	var result map[string]any
	if err := json.Unmarshal(replay.Result, &result); err != nil {
		t.Fatal(err)
	}
	if result["status"] != domain.StatusActive {
		t.Fatalf("replay result = %v", result)
	}
	if len(store.State.Releases) != 1 {
		t.Fatalf("replay duplicated state: %d releases", len(store.State.Releases))
	}
	newCalls := rt.CallsSnapshot()[callsAfterFirst:]
	for _, call := range newCalls {
		if call != "prove "+testImage {
			t.Fatalf("replay performed an effect: %q", call)
		}
	}
	if got := metrics.jobs; len(got) != 2 || got[1] != "deploy:idempotent" {
		t.Fatalf("metrics = %v", got)
	}
}

func TestDeployValidation(t *testing.T) {
	svc, rt, _, _ := newTestService(t)

	cases := []struct {
		name string
		req  domain.DeployRequest
		code domain.Code
	}{
		{"project", domain.DeployRequest{ProjectSlug: "other", ArtifactImageID: testImage, ExecutionID: testkit.ExecID(1)}, domain.CodeProjectNotAllowed},
		{"execution id", domain.DeployRequest{ProjectSlug: domain.DefaultProjectSlug, ArtifactImageID: testImage, ExecutionID: "exe_short"}, domain.CodeInvalidExecutionID},
		{"image id", domain.DeployRequest{ProjectSlug: domain.DefaultProjectSlug, ArtifactImageID: "nginx:latest", ExecutionID: testkit.ExecID(1)}, domain.CodeInvalidImageID},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := svc.Deploy(context.Background(), tc.req)
			v, ok := domain.AsValidation(err)
			if !ok || v.Code != tc.code {
				t.Fatalf("err = %v, want %s", err, tc.code)
			}
		})
	}
	if len(rt.Created) != 0 {
		t.Fatal("validation failures created containers")
	}
}

func TestDeployOperationalFailures(t *testing.T) {
	t.Run("create", func(t *testing.T) {
		svc, rt, store, _ := newTestService(t)
		rt.CreateErr = errors.New("docker create failed")
		_, err := svc.Deploy(context.Background(), deployReq(testkit.ExecID(1)))
		if op, ok := domain.AsOperational(err); !ok || op.Code != domain.CodeOperationFailed {
			t.Fatalf("err = %v", err)
		}
		if store.State.CurrentReleaseID != nil {
			t.Fatal("state advanced on failure")
		}
	})
	t.Run("candidate not running", func(t *testing.T) {
		svc, rt, _, _ := newTestService(t)
		rt.Stopped[domain.ContainerName(testkit.ExecID(2))] = true
		_, err := svc.Deploy(context.Background(), deployReq(testkit.ExecID(2)))
		op, ok := domain.AsOperational(err)
		if !ok || op.Code != domain.CodeCandidateNotRunning {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("smoke", func(t *testing.T) {
		svc, rt, _, _ := newTestService(t)
		rt.SmokeErr = domain.Operational(domain.CodeCandidateSmokeFailed, "smoke", errors.New("connection refused"))
		_, err := svc.Deploy(context.Background(), deployReq(testkit.ExecID(3)))
		op, ok := domain.AsOperational(err)
		if !ok || op.Code != domain.CodeCandidateSmokeFailed {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("state save", func(t *testing.T) {
		svc, _, store, _ := newTestService(t)
		store.SaveErr = errors.New("disk full")
		_, err := svc.Deploy(context.Background(), deployReq(testkit.ExecID(4)))
		if op, ok := domain.AsOperational(err); !ok || op.Code != domain.CodeOperationFailed {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestRollbackRestoresPreviousRelease(t *testing.T) {
	svc, rt, store, _ := newTestService(t)
	first, err := svc.Deploy(context.Background(), deployReq(testkit.ExecID(0x11)))
	if err != nil {
		t.Fatal(err)
	}
	second, err := svc.Deploy(context.Background(), deployReq(testkit.ExecID(0x12)))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := svc.Rollback(context.Background(), domain.RollbackRequest{
		ProjectSlug: domain.DefaultProjectSlug,
		ExecutionID: testkit.RollbackID(0x21),
	})
	if err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	if !resp.OK || resp.Status != domain.StatusRolledBack {
		t.Fatalf("resp = %+v", resp)
	}
	if resp.FromReleaseID != second.Created.ReleaseID || resp.ToReleaseID != first.Created.ReleaseID {
		t.Fatalf("release ids = %+v", resp)
	}
	if resp.ArtifactImageID != testImage || resp.PreSwitchSmoke.Status != 200 || resp.PostSwitchSmoke.Status != 200 {
		t.Fatalf("resp = %+v", resp)
	}
	if rt.AliasByName[first.Created.ContainerName] != domain.DefaultAlias {
		t.Fatalf("alias did not return to previous: %q", rt.AliasByName[first.Created.ContainerName])
	}
	if rt.AliasByName[second.Created.ContainerName] != "" {
		t.Fatal("rolled back release kept the alias")
	}
	if store.State.CurrentReleaseID == nil || *store.State.CurrentReleaseID != first.Created.ReleaseID {
		t.Fatalf("current = %v", store.State.CurrentReleaseID)
	}
	for _, rel := range store.State.Releases {
		switch rel.ID {
		case first.Created.ReleaseID:
			if rel.Status != domain.StatusActive || rel.ActivatedAt != 1700000000 {
				t.Fatalf("old release after rollback = %+v", rel)
			}
		case second.Created.ReleaseID:
			if rel.Status != domain.StatusRolledBack || rel.RemovedAt != 1700000000 {
				t.Fatalf("current release after rollback = %+v", rel)
			}
		}
	}
}

func TestRollbackValidation(t *testing.T) {
	svc, _, _, _ := newTestService(t)
	_, err := svc.Rollback(context.Background(), domain.RollbackRequest{
		ProjectSlug: domain.DefaultProjectSlug,
		ExecutionID: testkit.RollbackID(1),
	})
	if v, ok := domain.AsValidation(err); !ok || v.Code != domain.CodeCurrentReleaseMissing {
		t.Fatalf("empty state err = %v", err)
	}

	if _, err := svc.Deploy(context.Background(), deployReq(testkit.ExecID(1))); err != nil {
		t.Fatal(err)
	}
	_, err = svc.Rollback(context.Background(), domain.RollbackRequest{
		ProjectSlug: domain.DefaultProjectSlug,
		ExecutionID: testkit.RollbackID(2),
	})
	if v, ok := domain.AsValidation(err); !ok || v.Code != domain.CodePreviousReleaseMissing {
		t.Fatalf("single release err = %v", err)
	}
}

func TestRollbackRequiresRunningPrevious(t *testing.T) {
	svc, rt, _, _ := newTestService(t)
	first, err := svc.Deploy(context.Background(), deployReq(testkit.ExecID(1)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Deploy(context.Background(), deployReq(testkit.ExecID(2))); err != nil {
		t.Fatal(err)
	}
	rt.RunningByName[first.Created.ContainerName] = false
	_, err = svc.Rollback(context.Background(), domain.RollbackRequest{
		ProjectSlug: domain.DefaultProjectSlug,
		ExecutionID: testkit.RollbackID(3),
	})
	op, ok := domain.AsOperational(err)
	if !ok || op.Code != domain.CodePreviousContainerNotRunning {
		t.Fatalf("err = %v", err)
	}
}

func TestRollbackRejectsBadExecutionID(t *testing.T) {
	svc, _, _, _ := newTestService(t)
	_, err := svc.Rollback(context.Background(), domain.RollbackRequest{
		ProjectSlug: domain.DefaultProjectSlug,
		ExecutionID: testkit.ExecID(1),
	})
	if v, ok := domain.AsValidation(err); !ok || v.Code != domain.CodeInvalidExecutionID {
		t.Fatalf("err = %v", err)
	}
}

func TestStatusReportsCurrentAndHistory(t *testing.T) {
	svc, _, _, _ := newTestService(t)
	empty, err := svc.Status(context.Background())
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if empty.Current != nil || len(empty.History) != 0 {
		t.Fatalf("empty status = %+v", empty)
	}
	if empty.PublicPath != "/production-homologation/"+domain.DefaultProjectSlug+"/" {
		t.Fatalf("public path = %q", empty.PublicPath)
	}

	for i := 1; i <= 12; i++ {
		if _, err := svc.Deploy(context.Background(), deployReq(testkit.ExecID(byte(i)))); err != nil {
			t.Fatalf("deploy %d: %v", i, err)
		}
	}
	status, err := svc.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if status.Current == nil || status.Current.ID != 12 {
		t.Fatalf("current = %+v", status.Current)
	}
	if len(status.History) != 10 {
		t.Fatalf("history length = %d, want 10", len(status.History))
	}
	if status.History[0].ID != 12 || status.History[9].ID != 3 {
		t.Fatalf("history order = %d..%d", status.History[0].ID, status.History[9].ID)
	}
	if status.Current.ResultJSON == "" || !json.Valid([]byte(status.Current.ResultJSON)) {
		t.Fatalf("result_json = %q", status.Current.ResultJSON)
	}
}

func TestReady(t *testing.T) {
	svc, rt, store, _ := newTestService(t)
	if err := svc.Ready(context.Background()); err != nil {
		t.Fatalf("Ready: %v", err)
	}
	rt.PingErr = errors.New("daemon down")
	if err := svc.Ready(context.Background()); err == nil {
		t.Fatal("expected docker readiness failure")
	}
	rt.PingErr = nil
	store.LoadErr = errors.New("state unreadable")
	if err := svc.Ready(context.Background()); err == nil {
		t.Fatal("expected state readiness failure")
	}
}

func TestDeploySerializesConcurrentRequests(t *testing.T) {
	svc, _, store, _ := newTestService(t)
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			_, err := svc.Deploy(context.Background(), deployReq(testkit.ExecID(byte(n+1))))
			errs <- err
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent deploy: %v", err)
		}
	}
	if len(store.State.Releases) != 8 {
		t.Fatalf("releases = %d, want 8", len(store.State.Releases))
	}
	seen := map[int64]bool{}
	for _, rel := range store.State.Releases {
		if seen[rel.ID] {
			t.Fatalf("duplicate release id %d", rel.ID)
		}
		seen[rel.ID] = true
	}
	if store.State.CurrentReleaseID == nil || *store.State.CurrentReleaseID != 8 {
		t.Fatalf("current = %v", store.State.CurrentReleaseID)
	}
}

func TestNewRequiresPorts(t *testing.T) {
	if _, err := New(nil, testkit.NewFakeRuntime(), Options{}); err == nil {
		t.Fatal("nil store accepted")
	}
	if _, err := New(testkit.NewFakeStore(), nil, Options{}); err == nil {
		t.Fatal("nil runtime accepted")
	}
}

func TestContainerNameStable(t *testing.T) {
	// Guard against accidental changes to the on-host naming contract.
	id := fmt.Sprintf("exe_%024x", 0)
	if got := domain.ContainerName(id); got != "cloudif-prod-h-000000000000" {
		t.Fatalf("name = %q", got)
	}
}
