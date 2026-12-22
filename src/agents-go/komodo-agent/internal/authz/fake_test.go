package authz

import (
	"context"
	"errors"
	"testing"
)

func TestFakeDefaultSuccessAndRequestCloning(t *testing.T) {
	f := &Fake{}
	acl := []ACLEntry{{Type: "user", Subject: "bob"}}
	ids := []string{"s1"}
	res, err := f.Sync(context.Background(), Request{Project: "demo", Owner: "alice", ACL: acl, StackID: "s1", StackIDs: ids})
	if err != nil {
		t.Fatalf("Sync error = %v", err)
	}
	if !res.OK() {
		t.Fatalf("default result = %#v", res)
	}
	// Mutating the caller slices after the call must not leak into the record.
	acl[0].Subject = "mallory"
	ids[0] = "mutated"
	reqs := f.Requests()
	if len(reqs) != 1 {
		t.Fatalf("requests = %d", len(reqs))
	}
	if reqs[0].ACL[0].Subject != "bob" || reqs[0].StackIDs[0] != "s1" {
		t.Fatalf("recorded request was aliased: %#v", reqs[0])
	}
	// Mutating the returned copy must not leak back either.
	reqs[0].ACL[0].Subject = "again"
	last, ok := f.LastRequest()
	if !ok || last.ACL[0].Subject != "bob" || last.Project != "demo" || last.Owner != "alice" {
		t.Fatalf("last request = %#v (ok=%v)", last, ok)
	}
}

func TestFakeScriptedOutcomes(t *testing.T) {
	t.Run("configured ok false yields typed error", func(t *testing.T) {
		f := &Fake{Result: Result{"ok": false, "error": "identity_missing", "pending": true}}
		res, err := f.Sync(context.Background(), Request{Project: "demo"})
		if res.Pending() != true {
			t.Fatalf("result = %#v", res)
		}
		var ae *Error
		if !errors.As(err, &ae) || ae.Kind != KindRejected || ae.Code != "identity_missing" {
			t.Fatalf("error = %#v", err)
		}
	})

	t.Run("configured error is returned", func(t *testing.T) {
		boom := errors.New("boom")
		f := &Fake{Err: boom}
		res, err := f.Sync(context.Background(), Request{Project: "demo"})
		if res != nil || !errors.Is(err, boom) {
			t.Fatalf("res=%#v err=%v", res, err)
		}
	})

	t.Run("fn overrides result and error", func(t *testing.T) {
		f := &Fake{
			Result: Result{"ok": false, "error": "ignored"},
			Fn: func(_ context.Context, req Request) (Result, error) {
				if req.Project != "demo" {
					t.Errorf("project = %q", req.Project)
				}
				return Result{"ok": true, "pending": true}, nil
			},
		}
		res, err := f.Sync(context.Background(), Request{Project: "demo", StackIDs: []string{"s1"}})
		if err != nil || !res.OK() || !res.Pending() {
			t.Fatalf("res=%#v err=%v", res, err)
		}
		if len(f.Requests()) != 1 {
			t.Fatalf("requests = %d", len(f.Requests()))
		}
	})
}
