// Package keylock provides an in-process keyed mutual exclusion lock.
//
// It is the concurrency primitive behind the komodo-agent mutation guard: one
// lock per (project, public_number) pair serializes mutating requests that
// would otherwise race on the same stack, runtime directory or container. The
// lock is process-local by design; it is not a distributed lease.
package keylock

import (
	"context"
	"sync"
)

// Key identifies a serialized mutation target. PublicNumber 0 means the number
// was not resolved and still serializes every mutation of the project.
type Key struct {
	Project      string
	PublicNumber int
}

// NewKey builds a Key from a project slug and public number.
func NewKey(project string, publicNumber int) Key {
	return Key{Project: project, PublicNumber: publicNumber}
}

// Locker is a zero-allocation-on-acquire keyed lock safe for concurrent use.
type Locker struct {
	mu    sync.Mutex
	held  map[Key]struct{}
	waits map[Key]chan struct{}
}

// New returns an empty Locker.
func New() *Locker {
	return &Locker{held: map[Key]struct{}{}, waits: map[Key]chan struct{}{}}
}

// TryAcquire takes the lock for key without waiting. When ok is true, release
// must be called; release is idempotent. When ok is false the returned release
// is a no-op.
func (l *Locker) TryAcquire(key Key) (release func(), ok bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.held == nil {
		l.held = map[Key]struct{}{}
	}
	if _, busy := l.held[key]; busy {
		return func() {}, false
	}
	l.held[key] = struct{}{}
	var once sync.Once
	return func() {
		once.Do(func() { l.release(key) })
	}, true
}

// Acquire waits for the lock for key until it is available or ctx is done.
func (l *Locker) Acquire(ctx context.Context, key Key) (func(), error) {
	for {
		l.mu.Lock()
		if l.held == nil {
			l.held = map[Key]struct{}{}
		}
		if _, busy := l.held[key]; !busy {
			l.held[key] = struct{}{}
			l.mu.Unlock()
			var once sync.Once
			return func() {
				once.Do(func() { l.release(key) })
			}, nil
		}
		if l.waits == nil {
			l.waits = map[Key]chan struct{}{}
		}
		ch := l.waits[key]
		if ch == nil {
			ch = make(chan struct{})
			l.waits[key] = ch
		}
		l.mu.Unlock()

		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ch:
		}
	}
}

func (l *Locker) release(key Key) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.held, key)
	if ch, ok := l.waits[key]; ok {
		close(ch)
		delete(l.waits, key)
	}
}

// Len returns the number of currently held locks (observability and tests).
func (l *Locker) Len() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.held)
}
