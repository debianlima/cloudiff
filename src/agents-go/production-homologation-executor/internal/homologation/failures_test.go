package homologation

import (
	"context"
	"errors"
	"testing"

	"cloudiff.dev/agents/production-homologation-executor/internal/domain"
	"cloudiff.dev/agents/production-homologation-executor/internal/testkit"
)

// These tests cover the failure branches that the original suite left open:
// every runtime/state failure must return the contract error without advancing
// the release log, so a failed switch can be retried idempotently.
func TestDeployRuntimeFailureLeavesStateUnchanged(t *testing.T) {
	cases := []struct {
		name  string
		setup func(*testkit.FakeRuntime)
	}{
		{"create", func(rt *testkit.FakeRuntime) { rt.CreateErr = errors.New("create failed") }},
		{"connect", func(rt *testkit.FakeRuntime) { rt.ConnectErr = errors.New("connect failed") }},
		{"start", func(rt *testkit.FakeRuntime) { rt.StartErr = errors.New("start failed") }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc, rt, store, _ := newTestService(t)
			tc.setup(rt)
			_, err := svc.Deploy(context.Background(), deployReq(testkit.ExecID(0x31)))
			if err == nil {
				t.Fatal("expected deploy error")
			}
			if store.State.CurrentReleaseID != nil || len(store.State.Releases) != 0 {
				t.Fatalf("state advanced on failure: %+v", store.State)
			}
			if store.Saves != 0 {
				t.Fatalf("Save called %d times on failure", store.Saves)
			}
		})
	}
}

func TestDeployDisconnectFailureOnSecondReleaseLeavesLogUnchanged(t *testing.T) {
	svc, rt, store, _ := newTestService(t)
	if _, err := svc.Deploy(context.Background(), deployReq(testkit.ExecID(0x41))); err != nil {
		t.Fatalf("first deploy: %v", err)
	}
	rt.DiscErr = errors.New("disconnect failed")
	_, err := svc.Deploy(context.Background(), deployReq(testkit.ExecID(0x42)))
	op, ok := domain.AsOperational(err)
	if !ok || op.Code != domain.CodeOperationFailed {
		t.Fatalf("err = %v, want operation_failed", err)
	}
	if len(store.State.Releases) != 1 || store.State.CurrentReleaseID == nil || *store.State.CurrentReleaseID != 1 {
		t.Fatalf("state changed after failed second deploy: %+v", store.State)
	}
}

func TestRollbackFailureLeavesLogUnchanged(t *testing.T) {
	cases := []struct {
		name  string
		setup func(*testkit.FakeRuntime, *testkit.FakeStore)
		code  domain.Code
		valid bool
	}{
		{"load", func(_ *testkit.FakeRuntime, st *testkit.FakeStore) { st.LoadErr = errors.New("read failed") }, domain.CodeOperationFailed, false},
		{"smoke", func(rt *testkit.FakeRuntime, _ *testkit.FakeStore) {
			rt.SmokeErr = domain.Operational(domain.CodeCandidateSmokeFailed, "smoke", errors.New("smoke failed"))
		}, domain.CodeCandidateSmokeFailed, false},
		{"disconnect", func(rt *testkit.FakeRuntime, _ *testkit.FakeStore) { rt.DiscErr = errors.New("disconnect failed") }, domain.CodeOperationFailed, false},
		{"alias connect", func(rt *testkit.FakeRuntime, _ *testkit.FakeStore) { rt.ConnectErr = errors.New("alias failed") }, domain.CodeOperationFailed, false},
		{"save", func(_ *testkit.FakeRuntime, st *testkit.FakeStore) { st.SaveErr = errors.New("disk full") }, domain.CodeOperationFailed, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc, rt, store, _ := newTestService(t)
			if _, err := svc.Deploy(context.Background(), deployReq(testkit.ExecID(0x51))); err != nil {
				t.Fatal(err)
			}
			if _, err := svc.Deploy(context.Background(), deployReq(testkit.ExecID(0x52))); err != nil {
				t.Fatal(err)
			}
			before := store.State.CurrentReleaseID
			tc.setup(rt, store)
			_, err := svc.Rollback(context.Background(), domain.RollbackRequest{
				ProjectSlug: domain.DefaultProjectSlug,
				ExecutionID: testkit.RollbackID(0x53),
			})
			if err == nil {
				t.Fatal("expected rollback error")
			}
			if op, ok := domain.AsOperational(err); ok {
				if op.Code != tc.code {
					t.Fatalf("code = %s, want %s", op.Code, tc.code)
				}
			} else if v, ok := domain.AsValidation(err); !ok || v.Code != tc.code {
				t.Fatalf("err = %v, want %s", err, tc.code)
			}
			if before == nil || store.State.CurrentReleaseID == nil || *store.State.CurrentReleaseID != *before {
				t.Fatalf("state pointer changed after failed rollback: %v -> %v", before, store.State.CurrentReleaseID)
			}
			if len(store.State.Releases) != 2 {
				t.Fatalf("release count changed after failed rollback: %d", len(store.State.Releases))
			}
		})
	}
}

func TestDeployNetworksFailureOnSecondReleaseLeavesLogUnchanged(t *testing.T) {
	svc, rt, store, _ := newTestService(t)
	if _, err := svc.Deploy(context.Background(), deployReq(testkit.ExecID(0x61))); err != nil {
		t.Fatal(err)
	}
	rt.NetworksErr = errors.New("inspect failed")
	_, err := svc.Deploy(context.Background(), deployReq(testkit.ExecID(0x62)))
	if op, ok := domain.AsOperational(err); !ok || op.Code != domain.CodeOperationFailed {
		t.Fatalf("err = %v, want operation_failed", err)
	}
	if len(store.State.Releases) != 1 || store.State.CurrentReleaseID == nil || *store.State.CurrentReleaseID != 1 {
		t.Fatalf("state changed after failed second deploy: %+v", store.State)
	}
}

func TestDeployRemoveFailureIsBestEffort(t *testing.T) {
	svc, rt, store, _ := newTestService(t)
	rt.RemoveErr = errors.New("rm failed")
	if _, err := svc.Deploy(context.Background(), deployReq(testkit.ExecID(0x63))); err != nil {
		t.Fatalf("remove failure must be tolerated (best effort), got %v", err)
	}
	if len(store.State.Releases) != 1 {
		t.Fatalf("releases = %d, want 1", len(store.State.Releases))
	}
}
