package keylock

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestTryAcquireIsExclusivePerKey(t *testing.T) {
	l := New()
	keyA := NewKey("demo", 7)
	keyB := NewKey("demo", 8)

	relA, ok := l.TryAcquire(keyA)
	if !ok {
		t.Fatal("first acquire failed")
	}
	if _, ok := l.TryAcquire(keyA); ok {
		t.Fatal("second acquire on same key must fail")
	}
	relB, ok := l.TryAcquire(keyB)
	if !ok {
		t.Fatal("different public_number must not block")
	}
	relB()

	relA()
	// Releasing twice must not free a lock held by someone else.
	relAgain, ok := l.TryAcquire(keyA)
	if !ok {
		t.Fatal("key must be free after release")
	}
	relA() // stale idempotent release
	if _, ok := l.TryAcquire(keyA); ok {
		t.Fatal("stale release freed the new holder")
	}
	relAgain()
	if l.Len() != 0 {
		t.Fatalf("Len = %d, want 0", l.Len())
	}
}

func TestAcquireWaitsAndWakes(t *testing.T) {
	l := New()
	key := NewKey("demo", 0)
	rel, err := l.Acquire(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}

	done := make(chan func(), 1)
	go func() {
		r, err := l.Acquire(context.Background(), key)
		if err != nil {
			t.Errorf("Acquire: %v", err)
			done <- nil
			return
		}
		done <- r
	}()

	select {
	case <-done:
		t.Fatal("Acquire returned while the key was held")
	case <-time.After(30 * time.Millisecond):
	}

	rel()
	select {
	case r := <-done:
		if r == nil {
			t.Fatal("waiter failed")
		}
		r()
	case <-time.After(2 * time.Second):
		t.Fatal("waiter did not wake after release")
	}
}

func TestAcquireHonoursContext(t *testing.T) {
	l := New()
	key := NewKey("demo", 1)
	rel, ok := l.TryAcquire(key)
	if !ok {
		t.Fatal("acquire failed")
	}
	defer rel()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := l.Acquire(ctx, key); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want deadline exceeded", err)
	}
}
