// Package retry provides a small context-aware retry loop for read-only
// operations. Mutating Docker calls are deliberately not retried.
package retry

import (
	"context"
	"errors"
	"time"
)

// Do calls fn until it succeeds, attempts is exhausted, the context is done or
// retryable reports false. The delay grows exponentially from base (base,
// 2*base, 4*base, ...). A nil retryable retries every error.
func Do(ctx context.Context, attempts int, base time.Duration, fn func(context.Context) error, retryable func(error) bool) error {
	if attempts < 1 {
		attempts = 1
	}
	if base < 0 {
		base = 0
	}
	var last error
	delay := base
	for i := 0; i < attempts; i++ {
		if err := ctx.Err(); err != nil {
			if last != nil {
				return last
			}
			return err
		}
		last = fn(ctx)
		if last == nil {
			return nil
		}
		if retryable != nil && !retryable(last) {
			return last
		}
		if i == attempts-1 {
			break
		}
		if delay > 0 {
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return last
			case <-timer.C:
			}
			if delay < 30*time.Second {
				delay *= 2
			}
		}
	}
	if last == nil {
		last = errors.New("retry: no attempt executed")
	}
	return last
}
