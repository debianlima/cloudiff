// Package state persists one JSON document per project exactly where the
// legacy Python agent keeps it:
//
//	/var/lib/cloudif/forja-agent/projects/<slug>.json
//
// The document is not re-modelled: it stays an opaque JSON object with typed
// accessors. That keeps rollback lossless — switching back to the Python agent
// finds every field it wrote, including fields this agent does not understand.
package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"cloudiff.local/agents/forja-agent/internal/domain"
)

// Doc is a project document.
type Doc map[string]any

// GetString returns a string field, or "" when absent or not a string.
func (d Doc) GetString(key string) string {
	if d == nil {
		return ""
	}
	if v, ok := d[key].(string); ok {
		return v
	}
	return ""
}

// GetMap returns a nested object, or nil.
func (d Doc) GetMap(key string) map[string]any {
	if d == nil {
		return nil
	}
	if v, ok := d[key].(map[string]any); ok {
		return v
	}
	return nil
}

// GetSlice returns a JSON array, or nil.
func (d Doc) GetSlice(key string) []any {
	if d == nil {
		return nil
	}
	if v, ok := d[key].([]any); ok {
		return v
	}
	return nil
}

// Set writes a field and returns the document for chaining.
func (d Doc) Set(key string, value any) Doc {
	if d != nil {
		d[key] = value
	}
	return d
}

// Clone returns a deep copy so callers cannot mutate the cached document.
func (d Doc) Clone() Doc {
	if d == nil {
		return nil
	}
	raw, err := json.Marshal(d)
	if err != nil {
		return Doc{}
	}
	out := Doc{}
	if err := json.Unmarshal(raw, &out); err != nil {
		return Doc{}
	}
	return out
}

// Store reads and writes project documents and events.
type Store struct {
	dir      string
	eventDir string

	mu    sync.Mutex
	locks map[string]*sync.Mutex
}

// New creates the directories and returns a store.
func New(dir, eventDir string) (*Store, error) {
	for _, path := range []string{dir, eventDir} {
		if err := os.MkdirAll(path, 0o750); err != nil {
			return nil, fmt.Errorf("state: create %s: %w", path, err)
		}
	}
	return &Store{dir: dir, eventDir: eventDir, locks: map[string]*sync.Mutex{}}, nil
}

// Dir exposes the project directory (used by readiness and tests).
func (s *Store) Dir() string { return s.dir }

func (s *Store) lockFor(slug string) *sync.Mutex {
	s.mu.Lock()
	defer s.mu.Unlock()
	lock, ok := s.locks[slug]
	if !ok {
		lock = &sync.Mutex{}
		s.locks[slug] = lock
	}
	return lock
}

func (s *Store) path(slug string) (string, error) {
	if !domain.ValidSlug(slug) {
		return "", fmt.Errorf("state: invalid slug %q", slug)
	}
	return filepath.Join(s.dir, slug+".json"), nil
}

// Load returns the document and whether it exists. A corrupt document is
// reported as missing with a non-nil error, matching load_project()'s
// behaviour of returning None while making the problem visible to the caller.
func (s *Store) Load(slug string) (Doc, bool, error) {
	path, err := s.path(slug)
	if err != nil {
		return nil, false, err
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, err
	}
	doc := Doc{}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, false, fmt.Errorf("state: decode %s: %w", path, err)
	}
	return doc, true, nil
}

// Save merges updates into the stored document, stamps updated_at and writes
// it atomically. It mirrors save_project(): old.update(project) then
// old["updated_at"] = now().
func (s *Store) Save(slug string, updates Doc) (Doc, error) {
	path, err := s.path(slug)
	if err != nil {
		return nil, err
	}
	lock := s.lockFor(slug)
	lock.Lock()
	defer lock.Unlock()

	merged := Doc{}
	raw, err := os.ReadFile(path)
	switch {
	case err == nil:
		if err := json.Unmarshal(raw, &merged); err != nil {
			// A corrupt file must not take the project offline: start a new
			// document but keep the previous bytes aside for forensics.
			_ = os.Rename(path, path+".corrupt-"+time.Now().UTC().Format("20060102T150405Z"))
			merged = Doc{}
		}
	case errors.Is(err, os.ErrNotExist):
		merged = Doc{}
	default:
		return nil, err
	}
	for key, value := range updates {
		merged[key] = value
	}
	merged["project_slug"] = slug
	merged["updated_at"] = domain.Now()
	return merged, writeAtomic(path, merged)
}

// List returns every project document sorted by file name. Unreadable or
// corrupt documents are skipped, matching list_projects(), but the errors are
// returned alongside so the caller can log them.
func (s *Store) List() ([]Doc, error) {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		names = append(names, entry.Name())
	}
	sort.Strings(names)
	out := make([]Doc, 0, len(names))
	var errs []error
	for _, name := range names {
		raw, err := os.ReadFile(filepath.Join(s.dir, name))
		if err != nil {
			errs = append(errs, err)
			continue
		}
		doc := Doc{}
		if err := json.Unmarshal(raw, &doc); err != nil {
			errs = append(errs, fmt.Errorf("state: decode %s: %w", name, err))
			continue
		}
		out = append(out, doc)
	}
	return out, errors.Join(errs...)
}

// Delete removes a project document. A missing document is not an error.
func (s *Store) Delete(slug string) error {
	path, err := s.path(slug)
	if err != nil {
		return err
	}
	lock := s.lockFor(slug)
	lock.Lock()
	defer lock.Unlock()
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// Event writes an append-only event document, mirroring save_event():
// <eventDir>/<slug>/<kind>-<unix>.json.
func (s *Store) Event(kind, slug string, payload any) (string, error) {
	if !domain.ValidSlug(slug) {
		return "", fmt.Errorf("state: invalid slug %q", slug)
	}
	if strings.ContainsAny(kind, `/\`) || kind == "" {
		return "", fmt.Errorf("state: invalid event kind %q", kind)
	}
	dir := filepath.Join(s.eventDir, slug)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return "", err
	}
	name := fmt.Sprintf("%s-%d.json", kind, time.Now().Unix())
	path := filepath.Join(dir, name)
	return path, writeAtomic(path, payload)
}

// Ready verifies the state directory accepts writes. It never touches a
// project document.
func (s *Store) Ready() error {
	f, err := os.CreateTemp(s.dir, ".ready-*")
	if err != nil {
		return err
	}
	name := f.Name()
	if _, err := f.WriteString("ok"); err != nil {
		f.Close()
		os.Remove(name)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(name)
		return err
	}
	return os.Remove(name)
}

func writeAtomic(path string, payload any) error {
	raw, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	cleanup := func() {
		f.Close()
		os.Remove(tmp)
	}
	if err := f.Chmod(0o600); err != nil {
		cleanup()
		return err
	}
	if _, err := f.Write(raw); err != nil {
		cleanup()
		return err
	}
	if err := f.Sync(); err != nil {
		cleanup()
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}
