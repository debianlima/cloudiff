// Package state persists the release log. It never opens SQLite: the Python
// executor's state.sqlite3 is imported once (see ImportSQLite) into a small
// atomically-replaced JSON document.
package state

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"

	"cloudiff.dev/agents/production-homologation-executor/internal/domain"
)

// Store is the persistence port used by the service. Load returns an
// independent snapshot; Save replaces the whole document atomically.
type Store interface {
	Load(ctx context.Context) (domain.State, error)
	Save(ctx context.Context, st domain.State) error
}

// FileStore is a single-writer JSON store with write-temp/fsync/rename
// semantics. A missing file means "no releases yet".
type FileStore struct {
	path string

	mu sync.RWMutex
}

// NewFileStore returns a store backed by path.
func NewFileStore(path string) *FileStore { return &FileStore{path: path} }

// Path returns the backing file path.
func (f *FileStore) Path() string { return f.path }

// Load reads and validates the state document.
func (f *FileStore) Load(ctx context.Context) (domain.State, error) {
	if err := ctx.Err(); err != nil {
		return domain.State{}, err
	}
	f.mu.RLock()
	defer f.mu.RUnlock()

	b, err := os.ReadFile(f.path)
	if errors.Is(err, fs.ErrNotExist) {
		return domain.NewState(), nil
	}
	if err != nil {
		return domain.State{}, fmt.Errorf("read state %s: %w", f.path, err)
	}
	if len(bytes.TrimSpace(b)) == 0 {
		return domain.NewState(), nil
	}
	var st domain.State
	if err := json.Unmarshal(b, &st); err != nil {
		return domain.State{}, fmt.Errorf("decode state %s: %w", f.path, err)
	}
	// Stored results may be indented by the pretty-printed state file; the
	// contract exposes result_json as compact JSON, like the Python executor.
	for i := range st.Releases {
		if len(st.Releases[i].Result) == 0 {
			continue
		}
		var compact bytes.Buffer
		if err := json.Compact(&compact, st.Releases[i].Result); err != nil {
			return domain.State{}, fmt.Errorf("state %s: release %d result: %w", f.path, st.Releases[i].ID, err)
		}
		st.Releases[i].Result = json.RawMessage(compact.Bytes())
	}
	if err := st.Validate(); err != nil {
		return domain.State{}, fmt.Errorf("state %s: %w", f.path, err)
	}
	return st, nil
}

// Save validates and atomically replaces the state document.
func (f *FileStore) Save(ctx context.Context, st domain.State) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := st.Validate(); err != nil {
		return fmt.Errorf("refusing to persist invalid state: %w", err)
	}
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return fmt.Errorf("encode state: %w", err)
	}
	b = append(b, '\n')

	f.mu.Lock()
	defer f.mu.Unlock()

	dir := filepath.Dir(f.path)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("create state dir %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, ".state-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp state: %w", err)
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()

	if _, err := tmp.Write(b); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp state: %w", err)
	}
	if err := tmp.Chmod(0o640); err != nil && !errors.Is(err, fs.ErrPermission) {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp state: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("fsync temp state: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp state: %w", err)
	}
	if err := os.Rename(tmpName, f.path); err != nil {
		return fmt.Errorf("replace state %s: %w", f.path, err)
	}
	syncDir(dir)
	return nil
}

// syncDir best-effort fsyncs the directory so the rename survives a crash.
// Windows cannot open a directory for fsync; the error is intentionally
// ignored there.
func syncDir(dir string) {
	d, err := os.Open(dir)
	if err != nil {
		return
	}
	defer func() { _ = d.Close() }()
	_ = d.Sync()
}
