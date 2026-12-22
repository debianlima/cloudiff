package reconcile

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"cloudiff.local/production-canary-executor/internal/engine"
	"cloudiff.local/production-canary-executor/internal/engine/enginetest"
	"cloudiff.local/production-canary-executor/internal/state"
)

const (
	testNetwork = "cloudif-production-canary"
	testAlias   = "cloudif-prod-canary"
)

func ledger(current int64, rels ...state.Release) state.Snapshot {
	s := state.NewSnapshot()
	s.Releases = rels
	max := int64(0)
	for _, r := range rels {
		if r.ID > max {
			max = r.ID
		}
	}
	s.NextReleaseID = max + 1
	if current > 0 {
		s.CurrentReleaseID = &current
	}
	return s
}

func release(id int64, name string) state.Release {
	return state.Release{
		ID:            id,
		ExecutionID:   "can_00000000000000000000" + string(rune('0'+id)),
		ContainerName: name,
		Status:        state.StatusActive,
		BodySHA256:    strings.Repeat("a", 64),
	}
}

func container(name string, created time.Time, running bool, aliases ...string) engine.ContainerInfo {
	ep := engine.NetworkEndpoint{IPAddress: "10.9.1.10", Aliases: aliases}
	return engine.ContainerInfo{
		ID:        "cid-" + name,
		Name:      name,
		Running:   running,
		CreatedAt: created,
		Networks:  map[string]engine.NetworkEndpoint{testNetwork: ep},
		Labels:    Labels(),
	}
}

func kinds(p Plan) []string {
	out := make([]string, 0, len(p.Actions))
	for _, a := range p.Actions {
		out = append(out, a.Kind)
	}
	return out
}

func hasKind(p Plan, kind string) bool {
	for _, a := range p.Actions {
		if a.Kind == kind {
			return true
		}
	}
	return false
}

func TestBuildEmptyLedgerRefusesEveryDestructiveAction(t *testing.T) {
	now := time.Now()
	orphan := container("cloudif-prod-canary-deadbeef00", now.Add(-time.Hour), true, testAlias)
	plan := Build(state.NewSnapshot(), []engine.ContainerInfo{orphan}, Options{Now: now})
	if plan.Status != "empty_ledger" {
		t.Fatalf("status = %q", plan.Status)
	}
	if plan.HasDestructive() {
		t.Fatalf("empty ledger planned destructive actions: %+v", plan.Actions)
	}
	if !hasKind(plan, KindReportEmptyLedger) {
		t.Fatalf("missing refusal action: %+v", plan.Actions)
	}
	if len(plan.AliasHolders) != 1 || plan.AliasHolders[0] != orphan.Name {
		t.Fatalf("alias holders = %+v", plan.AliasHolders)
	}
}

func TestBuildHealthyCurrentIsNoop(t *testing.T) {
	now := time.Now()
	snap := ledger(1, release(1, "cloudif-prod-canary-aaaaaaaaaa"))
	plan := Build(snap, []engine.ContainerInfo{
		container("cloudif-prod-canary-aaaaaaaaaa", now.Add(-time.Hour), true, testAlias),
	}, Options{Now: now})
	if plan.Status != "ok" || len(plan.Actions) != 0 || plan.HasDestructive() {
		t.Fatalf("plan = %+v", plan)
	}
	if len(plan.AliasHolders) != 1 {
		t.Fatalf("alias holders = %+v", plan.AliasHolders)
	}
}

func TestBuildReattachesRunningCurrentWithoutAlias(t *testing.T) {
	now := time.Now()
	snap := ledger(1, release(1, "cloudif-prod-canary-aaaaaaaaaa"))
	plan := Build(snap, []engine.ContainerInfo{
		container("cloudif-prod-canary-aaaaaaaaaa", now.Add(-time.Hour), true),
	}, Options{Now: now})
	if !hasKind(plan, KindAttachCurrent) {
		t.Fatalf("actions = %+v", plan.Actions)
	}
	for _, a := range plan.Actions {
		if a.Kind == KindAttachCurrent && (!a.Destructive || !a.Attached) {
			t.Fatalf("attach action = %+v", a)
		}
	}
}

func TestBuildRemovesAliasFromKnownNonCurrentRelease(t *testing.T) {
	now := time.Now()
	snap := ledger(2,
		release(1, "cloudif-prod-canary-aaaaaaaaaa"),
		release(2, "cloudif-prod-canary-bbbbbbbbbb"),
	)
	plan := Build(snap, []engine.ContainerInfo{
		container("cloudif-prod-canary-bbbbbbbbbb", now.Add(-time.Hour), true, testAlias),
		container("cloudif-prod-canary-aaaaaaaaaa", now.Add(-time.Hour), true, testAlias),
	}, Options{Now: now})
	if plan.Status != "ok" {
		t.Fatalf("status = %q", plan.Status)
	}
	if len(plan.AliasHolders) != 2 {
		t.Fatalf("holders = %+v", plan.AliasHolders)
	}
	var stale *Action
	for i := range plan.Actions {
		if plan.Actions[i].Kind == KindRemoveStaleAlias {
			stale = &plan.Actions[i]
		}
	}
	if stale == nil || stale.Container != "cloudif-prod-canary-aaaaaaaaaa" || !stale.Destructive {
		t.Fatalf("actions = %+v", plan.Actions)
	}
}

func TestBuildRemovesOldOrphanAndSkipsYoungOne(t *testing.T) {
	now := time.Now()
	snap := ledger(1, release(1, "cloudif-prod-canary-aaaaaaaaaa"))
	plan := Build(snap, []engine.ContainerInfo{
		container("cloudif-prod-canary-aaaaaaaaaa", now.Add(-time.Hour), true, testAlias),
		container("cloudif-prod-canary-1111111111", now.Add(-time.Hour), true),
		container("cloudif-prod-canary-2222222222", now.Add(-10*time.Second), true),
	}, Options{Now: now, MinAge: time.Minute})
	if !hasKind(plan, KindRemoveOrphan) || !hasKind(plan, KindSkipYoungOrphan) {
		t.Fatalf("actions = %+v", plan.Actions)
	}
	for _, a := range plan.Actions {
		switch a.Kind {
		case KindRemoveOrphan:
			if a.Container != "cloudif-prod-canary-1111111111" || !a.Destructive {
				t.Fatalf("remove action = %+v", a)
			}
		case KindSkipYoungOrphan:
			if a.Container != "cloudif-prod-canary-2222222222" || a.Destructive {
				t.Fatalf("skip action = %+v", a)
			}
		}
	}
}

func TestBuildOrphanWithAliasIsRemovedAsOneAction(t *testing.T) {
	now := time.Now()
	snap := ledger(1, release(1, "cloudif-prod-canary-aaaaaaaaaa"))
	plan := Build(snap, []engine.ContainerInfo{
		container("cloudif-prod-canary-aaaaaaaaaa", now.Add(-time.Hour), true, testAlias),
		container("cloudif-prod-canary-ffffffffff", now.Add(-time.Hour), true, testAlias),
	}, Options{Now: now})
	if !hasKind(plan, KindRemoveOrphan) {
		t.Fatalf("actions = %+v", plan.Actions)
	}
	for _, a := range plan.Actions {
		if a.Kind == KindRemoveStaleAlias {
			t.Fatalf("orphan with alias should be one removal, got %+v", plan.Actions)
		}
	}
}

func TestBuildRefusesToGuessWhenCurrentIsMissingOrStopped(t *testing.T) {
	now := time.Now()
	snap := ledger(1, release(1, "cloudif-prod-canary-aaaaaaaaaa"))
	for _, tc := range []struct {
		name string
		live []engine.ContainerInfo
		want string
	}{
		{"missing", []engine.ContainerInfo{container("cloudif-prod-canary-deadbeef00", now.Add(-time.Hour), true, testAlias)}, "current_missing"},
		{"stopped", []engine.ContainerInfo{container("cloudif-prod-canary-aaaaaaaaaa", now.Add(-time.Hour), false, testAlias)}, "current_stopped"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan := Build(snap, tc.live, Options{Now: now})
			if plan.Status != tc.want {
				t.Fatalf("status = %q want %q", plan.Status, tc.want)
			}
			if plan.HasDestructive() {
				t.Fatalf("unsafe actions: %+v", plan.Actions)
			}
		})
	}
}

func TestBuildWithoutCurrentReleaseRefusesDestructiveActions(t *testing.T) {
	now := time.Now()
	snap := ledger(0, release(1, "cloudif-prod-canary-aaaaaaaaaa"))
	plan := Build(snap, []engine.ContainerInfo{
		container("cloudif-prod-canary-aaaaaaaaaa", now.Add(-time.Hour), true, testAlias),
	}, Options{Now: now})
	if plan.Status != "no_current" || plan.HasDestructive() {
		t.Fatalf("plan = %+v", plan)
	}
}

func TestApplyRepairsAliasesAndRemovesOrphans(t *testing.T) {
	now := time.Now()
	snap := ledger(2,
		release(1, "cloudif-prod-canary-aaaaaaaaaa"),
		release(2, "cloudif-prod-canary-bbbbbbbbbb"),
	)
	plan := Build(snap, []engine.ContainerInfo{
		container("cloudif-prod-canary-bbbbbbbbbb", now.Add(-time.Hour), true),
		container("cloudif-prod-canary-aaaaaaaaaa", now.Add(-time.Hour), true, testAlias),
		container("cloudif-prod-canary-cccccccccc", now.Add(-time.Hour), true, testAlias),
	}, Options{Now: now, MinAge: time.Minute})
	fake := enginetest.New()
	res := Apply(context.Background(), fake, plan, nil)
	if len(res.Errors) != 0 {
		t.Fatalf("errors = %+v", res.Errors)
	}
	if fake.Count("network_disconnect") != 2 {
		t.Fatalf("disconnect calls = %+v", fake.CallsOf("network_disconnect"))
	}
	connects := fake.CallsOf("network_connect")
	if len(connects) != 2 {
		t.Fatalf("connect calls = %+v", connects)
	}
	var sawAlias, sawNoAlias bool
	for _, c := range connects {
		switch {
		case c.Name == "cloudif-prod-canary-bbbbbbbbbb" && len(c.Aliases) == 1 && c.Aliases[0] == testAlias:
			sawAlias = true
		case c.Name == "cloudif-prod-canary-aaaaaaaaaa" && len(c.Aliases) == 0:
			sawNoAlias = true
		}
	}
	if !sawAlias || !sawNoAlias {
		t.Fatalf("connects = %+v", connects)
	}
	if connects[0].Name != "cloudif-prod-canary-bbbbbbbbbb" {
		t.Fatalf("current alias re-attach did not run first: %+v", connects)
	}
	removes := fake.CallsOf("container_remove")
	if len(removes) != 1 || removes[0].Name != "cloudif-prod-canary-cccccccccc" || !removes[0].Force {
		t.Fatalf("removes = %+v", removes)
	}
	// Alias repairs must be ordered before removals.
	var ops []string
	for _, c := range fake.Calls() {
		if c.Op == "network_connect" || c.Op == "container_remove" {
			ops = append(ops, c.Op)
		}
	}
	if len(ops) == 0 || ops[len(ops)-1] != "container_remove" {
		t.Fatalf("operation order = %+v", ops)
	}
}

func TestApplyContinuesAfterFailureAndReportsIt(t *testing.T) {
	now := time.Now()
	snap := ledger(1, release(1, "cloudif-prod-canary-aaaaaaaaaa"))
	plan := Build(snap, []engine.ContainerInfo{
		container("cloudif-prod-canary-aaaaaaaaaa", now.Add(-time.Hour), true, testAlias),
		container("cloudif-prod-canary-1111111111", now.Add(-time.Hour), true),
		container("cloudif-prod-canary-2222222222", now.Add(-time.Hour), true),
	}, Options{Now: now})
	fake := enginetest.New()
	fake.RemoveFn = func(_ context.Context, name string, _ bool) error {
		if name == "cloudif-prod-canary-1111111111" {
			return errors.New("daemon said no")
		}
		return nil
	}
	res := Apply(context.Background(), fake, plan, nil)
	if len(res.Errors) != 1 || !strings.Contains(res.Errors[0], "daemon said no") {
		t.Fatalf("errors = %+v", res.Errors)
	}
	if len(res.Applied) != 1 {
		t.Fatalf("applied = %+v", res.Applied)
	}
}

func TestApplyDoesNotRemoveOrphansWhenCurrentAliasRepairFails(t *testing.T) {
	now := time.Now()
	snap := ledger(1, release(1, "cloudif-prod-canary-aaaaaaaaaa"))
	plan := Build(snap, []engine.ContainerInfo{
		container("cloudif-prod-canary-aaaaaaaaaa", now.Add(-time.Hour), true), // current without alias
		container("cloudif-prod-canary-ffffffffff", now.Add(-time.Hour), true, testAlias),
	}, Options{Now: now})
	fake := enginetest.New()
	fake.ConnectFn = func(_ context.Context, _, container string, _ []string) error {
		if container == "cloudif-prod-canary-aaaaaaaaaa" {
			return errors.New("cannot re-attach")
		}
		return nil
	}
	res := Apply(context.Background(), fake, plan, nil)
	if len(res.Errors) == 0 {
		t.Fatalf("expected errors, got none")
	}
	if fake.Count("container_remove") != 0 {
		t.Fatalf("orphan removed after failed current re-attach: %+v", fake.CallsOf("container_remove"))
	}
	if len(res.Applied) != 0 {
		t.Fatalf("applied = %+v", res.Applied)
	}
}

func TestPlanJSONIsStableAndComplete(t *testing.T) {
	now := time.Now()
	snap := ledger(1, release(1, "cloudiff-prod-canary-aaaaaaaaaa"))
	plan := Build(snap, []engine.ContainerInfo{
		container("cloudiff-prod-canary-aaaaaaaaaa", now.Add(-time.Hour), true, testAlias),
		container("cloudiff-prod-canary-ffffffffff", now.Add(-time.Hour), true, testAlias),
	}, Options{Now: now})
	raw, err := json.Marshal(plan)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	for _, want := range []string{`"status":"ok"`, `"alias_holders"`, `"remove_orphan_container"`, `"destructive":true`} {
		if !strings.Contains(string(raw), want) {
			t.Fatalf("json %s missing %s", raw, want)
		}
	}
}

func TestBuildIgnoresContainersWithoutTheManagedLabels(t *testing.T) {
	now := time.Now()
	snap := ledger(1, release(1, "cloudif-prod-canary-aaaaaaaaaa"))
	foreign := container("cloudif-prod-canary-ffffffffff", now.Add(-time.Hour), true, testAlias)
	foreign.Labels = map[string]string{"org.cloudiff.kind": "production-canary"} // missing managed-by
	plan := Build(snap, []engine.ContainerInfo{
		container("cloudif-prod-canary-aaaaaaaaaa", now.Add(-time.Hour), true, testAlias),
		foreign,
	}, Options{Now: now})
	if plan.HasDestructive() {
		t.Fatalf("foreign container planned for mutation: %+v", plan.Actions)
	}
	for _, h := range plan.AliasHolders {
		if h == foreign.Name {
			t.Fatalf("foreign container counted as alias holder: %+v", plan.AliasHolders)
		}
	}
}

func TestLabelsAreTheManagedCanaryOnly(t *testing.T) {
	got := Labels()
	if got["org.cloudiff.kind"] != "production-canary" || got["org.cloudiff.managed-by"] != "cloudiff-production-canary-executor" {
		t.Fatalf("labels = %+v", got)
	}
}

func TestApplyDoesNotStripAliasFromStaleReleaseWhenCurrentReattachFails(t *testing.T) {
	now := time.Now()
	snap := ledger(2,
		release(1, "cloudif-prod-canary-aaaaaaaaaa"),
		release(2, "cloudif-prod-canary-bbbbbbbbbb"),
	)
	plan := Build(snap, []engine.ContainerInfo{
		container("cloudif-prod-canary-bbbbbbbbbb", now.Add(-time.Hour), true), // current without alias
		container("cloudif-prod-canary-aaaaaaaaaa", now.Add(-time.Hour), true, testAlias),
		container("cloudif-prod-canary-ffffffffff", now.Add(-time.Hour), true, testAlias),
	}, Options{Now: now})
	for _, want := range []string{KindAttachCurrent, KindRemoveStaleAlias, KindRemoveOrphan} {
		if !hasKind(plan, want) {
			t.Fatalf("plan missing %s: %+v", want, plan.Actions)
		}
	}
	fake := enginetest.New()
	fake.ConnectFn = func(_ context.Context, _, container string, _ []string) error {
		if container == "cloudif-prod-canary-bbbbbbbbbb" {
			return errors.New("cannot re-attach")
		}
		return nil
	}
	res := Apply(context.Background(), fake, plan, nil)
	if len(res.Applied) != 0 {
		t.Fatalf("applied = %+v, want no destructive action", res.Applied)
	}
	if fake.Count("container_remove") != 0 {
		t.Fatalf("orphan removed after failed current re-attach: %+v", fake.CallsOf("container_remove"))
	}
	for _, c := range fake.CallsOf("network_connect") {
		if c.Name != "cloudif-prod-canary-bbbbbbbbbb" {
			t.Fatalf("stale alias holder was touched after failed re-attach: %+v", c)
		}
	}
	for _, c := range fake.CallsOf("network_disconnect") {
		if c.Name != "cloudif-prod-canary-bbbbbbbbbb" {
			t.Fatalf("stale alias holder was disconnected after failed re-attach: %+v", c)
		}
	}
	if len(res.Errors) < 3 {
		t.Fatalf("errors = %+v, want attach failure plus two skips", res.Errors)
	}
	var sawSkip bool
	for _, e := range res.Errors {
		if strings.Contains(e, "skipped: current alias repair failed") {
			sawSkip = true
		}
	}
	if !sawSkip {
		t.Fatalf("skips not reported in errors: %+v", res.Errors)
	}
}

func TestApplyAttachFailureRestoresNetworkAttachmentWithoutAlias(t *testing.T) {
	now := time.Now()
	snap := ledger(1, release(1, "cloudif-prod-canary-aaaaaaaaaa"))
	plan := Build(snap, []engine.ContainerInfo{
		container("cloudif-prod-canary-aaaaaaaaaa", now.Add(-time.Hour), true),
	}, Options{Now: now})
	if len(plan.Actions) != 1 || plan.Actions[0].Kind != KindAttachCurrent {
		t.Fatalf("plan = %+v", plan.Actions)
	}
	fake := enginetest.New()
	fake.ConnectFn = func(_ context.Context, _, container string, aliases []string) error {
		if len(aliases) > 0 {
			return errors.New("alias connect refused")
		}
		return nil
	}
	res := Apply(context.Background(), fake, plan, nil)
	if len(res.Applied) != 0 {
		t.Fatalf("applied = %+v", res.Applied)
	}
	connects := fake.CallsOf("network_connect")
	if len(connects) != 2 {
		t.Fatalf("connect calls = %+v, want alias attempt plus plain reattach", connects)
	}
	if len(connects[0].Aliases) != 1 || connects[0].Aliases[0] != testAlias {
		t.Fatalf("first connect = %+v, want alias attempt", connects[0])
	}
	if len(connects[1].Aliases) != 0 {
		t.Fatalf("fallback connect = %+v, want no alias", connects[1])
	}
	if len(res.Errors) != 1 {
		t.Fatalf("errors = %+v", res.Errors)
	}
}
