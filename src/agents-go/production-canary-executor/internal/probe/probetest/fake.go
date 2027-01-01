// Package probetest provides a scripted probe.Prober for tests.
package probetest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sync"

	"cloudiff.local/production-canary-executor/internal/probe"
)

type step struct {
	result probe.Result
	err    error
}

// Fake implements probe.Prober from a queue of scripted responses. Each Smoke
// call consumes one step; when the queue is empty a fallback body is used, or
// the call fails (so a test that forgets to script a response notices).
type Fake struct {
	mu       sync.Mutex
	steps    []step
	calls    []string
	fallback *step
}

// New returns an empty Fake.
func New() *Fake { return &Fake{} }

// Push scripts a 200 response with the given body.
func (f *Fake) Push(body string) *Fake {
	return f.PushStatus(200, body)
}

// PushStatus scripts a response with an explicit HTTP status, mirroring the
// real prober: >=400 is an HTTPStatusError, 2xx except 200 is
// ErrUnexpectedStatus, 200 carries sha256/size.
func (f *Fake) PushStatus(status int, body string) *Fake {
	sum := sha256.Sum256([]byte(body))
	result := probe.Result{
		Status: status,
		SHA256: hex.EncodeToString(sum[:]),
		Size:   int64(len(body)),
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case status >= 400:
		f.steps = append(f.steps, step{err: &probe.HTTPStatusError{Status: status}})
	case status != 200:
		f.steps = append(f.steps, step{err: fmt.Errorf("%w: %d", probe.ErrUnexpectedStatus, status)})
	default:
		f.steps = append(f.steps, step{result: result})
	}
	return f
}

// PushError scripts a failure.
func (f *Fake) PushError(err error) *Fake {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.steps = append(f.steps, step{err: err})
	return f
}

// SetFallback makes every call without a scripted step return a 200 with body.
func (f *Fake) SetFallback(body string) *Fake {
	sum := sha256.Sum256([]byte(body))
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fallback = &step{result: probe.Result{Status: 200, SHA256: hex.EncodeToString(sum[:]), Size: int64(len(body))}}
	return f
}

// Smoke implements probe.Prober.
func (f *Fake) Smoke(_ context.Context, ip string) (probe.Result, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, ip)
	if len(f.steps) > 0 {
		s := f.steps[0]
		f.steps = f.steps[1:]
		return s.result, s.err
	}
	if f.fallback != nil {
		return f.fallback.result, nil
	}
	return probe.Result{}, fmt.Errorf("probetest: no scripted response for %s", ip)
}

// Calls returns the IPs passed to Smoke, in order.
func (f *Fake) Calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, len(f.calls))
	copy(out, f.calls)
	return out
}

// Remaining returns how many scripted steps were not consumed.
func (f *Fake) Remaining() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.steps)
}

// BodyResult computes the probe.Result a 200 response would produce.
func BodyResult(body string) probe.Result {
	sum := sha256.Sum256([]byte(body))
	return probe.Result{Status: 200, SHA256: hex.EncodeToString(sum[:]), Size: int64(len(body))}
}
