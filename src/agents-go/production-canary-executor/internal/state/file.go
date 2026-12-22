package state

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

// FileStore persists the ledger as one JSON document, written with
// write-to-temp + fsync + atomic rename. There is a single writer process; the
// mutex serialises reads and writes inside it.
//
// The file is re-read on every Load so an operator edit or an external export
// is visible without a restart, and so the on-disk document — not a cache — is
// the source of truth.
type FileStore struct {
	path string
	mu   sync.Mutex
}

// Open prepares the state directory and the document. A missing document is
// created empty (like SQLite's CREATE TABLE IF NOT EXISTS in the Python agent).
func Open(path string) (*FileStore, error) {
	if path == "" {
		return nil, fmt.Errorf("state: empty path")
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, fmt.Errorf("state: create directory %s: %w", dir, err)
	}
	f := &FileStore{path: path}
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, err := os.Stat(path); err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("state: stat %s: %w", path, err)
		}
		if err := f.writeLocked(NewSnapshot()); err != nil {
			return nil, err
		}
		return f, nil
	}
	if _, err := f.readLocked(); err != nil {
		return nil, err
	}
	return f, nil
}

// Path returns the document path.
func (f *FileStore) Path() string { return f.path }

// Load implements Store.
//
// The context is part of the interface but is not consulted: once a deploy has
// switched the alias, the ledger write must not be aborted by a request deadline
// (that would leave production pointing at an unrecorded release).
func (f *FileStore) Load(_ context.Context) (Snapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.readLocked()
}

// CommitDeploy implements Store.
func (f *FileStore) CommitDeploy(_ context.Context, rel Release) (Release, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	snap, err := f.readLocked()
	if err != nil {
		return Release{}, err
	}
	stored, err := ApplyDeploy(&snap, rel)
	if err != nil {
		return Release{}, err
	}
	if err := f.writeLocked(snap); err != nil {
		return Release{}, err
	}
	return stored, nil
}

// CommitRollback implements Store.
func (f *FileStore) CommitRollback(_ context.Context, fromID, toID int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	snap, err := f.readLocked()
	if err != nil {
		return err
	}
	if err := ApplyRollback(&snap, fromID, toID); err != nil {
		return err
	}
	return f.writeLocked(snap)
}

func (f *FileStore) readLocked() (Snapshot, error) {
	raw, err := os.ReadFile(f.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			// The document was removed while running. The Python agent would
			// silently recreate empty tables; do the same but keep the schema.
			return NewSnapshot(), nil
		}
		return Snapshot{}, fmt.Errorf("state: read %s: %w", f.path, err)
	}
	var snap Snapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		return Snapshot{}, fmt.Errorf("%w: %s: %w", ErrCorrupt, f.path, err)
	}
	if err := snap.Validate(); err != nil {
		return Snapshot{}, err
	}
	return snap, nil
}

func (f *FileStore) writeLocked(snap Snapshot) error {
	raw, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return fmt.Errorf("state: encode: %w", err)
	}
	raw = append(raw, '\n')
	if err := writeFileAtomic(f.path, raw, 0o600); err != nil {
		return fmt.Errorf("state: write %s: %w", f.path, err)
	}
	return nil
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".state-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}
	if err := tmp.Chmod(perm); err != nil {
		cleanup()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	// Persist the rename itself. On Windows opening a directory fails; that is
	// not an error for us (NTFS journals the metadata).
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}
