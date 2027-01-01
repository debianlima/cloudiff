package executor

import (
	"context"
	"testing"

	"cloudiff.local/agents/multiservice-deployment-executor/internal/config"
	"cloudiff.local/agents/multiservice-deployment-executor/internal/contract"
	"cloudiff.local/agents/multiservice-deployment-executor/internal/state"
)

// TestConcurrencyGuardIsNonBlocking pins difference D2: when every slot is
// taken the executor answers 429 executor_busy immediately instead of parking
// the request until a deploy finishes.
func TestConcurrencyGuardIsNonBlocking(t *testing.T) {
	cfg := config.Config{MaxConcurrentDeploys: 1}
	engine := New(cfg, state.NewMemory(), nil, nil)
	engine.sem <- struct{}{} // occupy the only slot
	t.Cleanup(func() { <-engine.sem })

	_, err := engine.CreateDeployment(context.Background(), map[string]any{})
	typed, ok := contract.AsError(err)
	if !ok {
		t.Fatalf("err = %v, want a contract error", err)
	}
	if typed.Status != 429 || typed.Code != "executor_busy" {
		t.Fatalf("status=%d code=%s", typed.Status, typed.Code)
	}
}

// TestConcurrencyGuardReleasesSlot proves the slot is returned even when the
// payload is rejected after acquisition (the deferred release path).
func TestConcurrencyGuardReleasesSlot(t *testing.T) {
	cfg := config.Config{MaxConcurrentDeploys: 1}
	engine := New(cfg, state.NewMemory(), nil, nil)
	for attempt := 0; attempt < 3; attempt++ {
		if _, err := engine.CreateDeployment(context.Background(), map[string]any{}); err == nil {
			t.Fatalf("empty payload must be rejected")
		}
		if len(engine.sem) != 0 {
			t.Fatalf("attempt %d leaked a concurrency slot", attempt)
		}
	}
}
