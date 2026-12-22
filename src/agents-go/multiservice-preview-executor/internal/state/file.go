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

const fileFormatVersion = 1

type fileDocument struct {
	Version  int                `json:"version"`
	Previews map[string]Preview `json:"previews"`
}

// File is an atomically rewritten JSON document. Every mutation serializes
// the whole map to a temporary file in the same directory, fsyncs it and
// renames it over the previous revision, so a crash never leaves a partial
// document. Rows are small and bounded (previews are TTL-scoped), which is
// why a snapshot is preferred over an append-only log.
type File struct {
	mu   sync.RWMutex
	path string
	rows map[string]Preview
}

// NewFile opens (or creates) the store at path.
func NewFile(path string) (*File, error) {
	if path == "" {
		return nil, errors.New("state: empty path")
	}
	f := &File{path: path, rows: map[string]Preview{}}
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return f, nil
		}
		return nil, fmt.Errorf("state: read %s: %w", path, err)
	}
	if len(raw) == 0 {
		return f, nil
	}
	var doc fileDocument
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("state: parse %s: %w", path, err)
	}
	if doc.Version != fileFormatVersion {
		return nil, fmt.Errorf("state: unsupported format version %d in %s", doc.Version, path)
	}
	if doc.Previews != nil {
		f.rows = doc.Previews
	}
	return f, nil
}

// Path returns the backing file path.
func (f *File) Path() string { return f.path }

// Get implements Store.
func (f *File) Get(_ context.Context, previewID string) (Preview, bool, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	row, ok := f.rows[previewID]
	if !ok {
		return Preview{}, false, nil
	}
	return row.Clone(), true, nil
}

// Put implements Store.
func (f *File) Put(_ context.Context, preview Preview) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	next := cloneRows(f.rows)
	next[preview.PreviewID] = preview.Clone()
	if err := f.persist(next); err != nil {
		return err
	}
	f.rows = next
	return nil
}

// ListExpired implements Store.
func (f *File) ListExpired(_ context.Context, now int64) ([]Preview, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	var out []Preview
	for _, row := range f.rows {
		if row.Status == "running" && row.ExpiresAt <= now {
			out = append(out, row.Clone())
		}
	}
	return out, nil
}

// PruneTerminal implements Store.
func (f *File) PruneTerminal(_ context.Context, before int64) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	next := cloneRows(f.rows)
	removed := 0
	for id, row := range next {
		if row.Status != "running" && row.UpdatedAt < before {
			delete(next, id)
			removed++
		}
	}
	if removed == 0 {
		return 0, nil
	}
	if err := f.persist(next); err != nil {
		return 0, err
	}
	f.rows = next
	return removed, nil
}

// Counts implements Store.
func (f *File) Counts(_ context.Context) (map[string]int, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return countLocked(f.rows), nil
}

// Close implements Store. The file is rewritten on every mutation, so there
// is nothing left to flush.
func (f *File) Close() error { return nil }

func (f *File) persist(rows map[string]Preview) error {
	dir := filepath.Dir(f.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("state: create dir %s: %w", dir, err)
	}
	doc := fileDocument{Version: fileFormatVersion, Previews: rows}
	raw, err := json.Marshal(doc)
	if err != nil {
		return fmt.Errorf("state: encode: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".previews-*.tmp")
	if err != nil {
		return fmt.Errorf("state: temp file: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}
	if err := tmp.Chmod(0o600); err != nil {
		cleanup()
		return fmt.Errorf("state: chmod: %w", err)
	}
	if _, err := tmp.Write(raw); err != nil {
		cleanup()
		return fmt.Errorf("state: write: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return fmt.Errorf("state: sync: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("state: close: %w", err)
	}
	if err := os.Rename(tmpName, f.path); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("state: rename: %w", err)
	}
	return nil
}

func cloneRows(in map[string]Preview) map[string]Preview {
	out := make(map[string]Preview, len(in))
	for k, v := range in {
		out[k] = v.Clone()
	}
	return out
}
