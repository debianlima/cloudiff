package authz

import (
	"context"
	"sync"
)

// Fake is a scriptable AuthzSyncer for tests. It never executes the host
// helper and records every Request it receives.
//
// With Fn nil and Err nil, Fake returns Result (or {"ok": true} when Result is
// nil) and applies the same fail-closed rule as Helper: a configured Result
// whose "ok" is not boolean true yields a *Error.
type Fake struct {
	mu    sync.Mutex
	calls []Request

	// Fn, when set, computes the outcome for each call.
	Fn func(ctx context.Context, req Request) (Result, error)
	// Result is returned when Fn is nil.
	Result Result
	// Err is returned when Fn is nil; when non-nil it takes precedence over
	// Result's ok check.
	Err error
}

var _ AuthzSyncer = (*Fake)(nil)

// Sync records req and returns the configured outcome.
func (f *Fake) Sync(ctx context.Context, req Request) (Result, error) {
	f.mu.Lock()
	f.calls = append(f.calls, cloneRequest(req))
	fn := f.Fn
	res := cloneResult(f.Result)
	err := f.Err
	f.mu.Unlock()

	if fn != nil {
		return fn(ctx, cloneRequest(req))
	}
	if err != nil {
		return res, err
	}
	if res == nil {
		res = Result{"ok": true}
	}
	if res.OK() {
		return res, nil
	}
	return res, rejectedError(res, 0)
}

// Requests returns a copy of the recorded requests in call order.
func (f *Fake) Requests() []Request {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]Request, len(f.calls))
	for i, req := range f.calls {
		out[i] = cloneRequest(req)
	}
	return out
}

// LastRequest returns the last recorded request and whether one was recorded.
func (f *Fake) LastRequest() (Request, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.calls) == 0 {
		return Request{}, false
	}
	return cloneRequest(f.calls[len(f.calls)-1]), true
}
