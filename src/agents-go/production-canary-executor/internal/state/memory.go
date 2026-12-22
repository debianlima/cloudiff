package state

import (
	"context"
	"sync"
)

// Memory is an in-process Store. It exists for tests and for local demos; the
// production wiring always uses FileStore.
type Memory struct {
	mu   sync.Mutex
	snap Snapshot
}

// NewMemory returns an empty in-memory store.
func NewMemory() *Memory {
	return &Memory{snap: NewSnapshot()}
}

// Load implements Store.
func (m *Memory) Load(_ context.Context) (Snapshot, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.snap.Clone(), nil
}

// CommitDeploy implements Store.
func (m *Memory) CommitDeploy(_ context.Context, rel Release) (Release, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	stored, err := ApplyDeploy(&m.snap, rel)
	if err != nil {
		return Release{}, err
	}
	return stored, nil
}

// CommitRollback implements Store.
func (m *Memory) CommitRollback(_ context.Context, fromID, toID int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return ApplyRollback(&m.snap, fromID, toID)
}
