package preview

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

const (
	stateFileVersion  = 1
	maxStateFileBytes = 16 << 20
)

// Store is the idempotency surface. The Python service used SQLite; the Go
// service deliberately does not create a new SQLite database. The interface
// keeps a future Postgres adapter (docs: cloudiff_executor schema) possible
// without changing the service.
type Store interface {
	Get(ctx context.Context, id string) (Preview, bool, error)
	Save(ctx context.Context, p Preview) error
	UpdateStatus(ctx context.Context, id, status string) error
	List(ctx context.Context) ([]Preview, error)
}

// MemoryStore is the default when no state file is configured. It survives no
// restart; MIGRATION.md makes the state file mandatory for cutover.
type MemoryStore struct {
	mu   sync.RWMutex
	data map[string]Preview
}

// NewMemoryStore returns an empty in-memory store.
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{data: map[string]Preview{}}
}

// Get returns a copy of one preview.
func (s *MemoryStore) Get(_ context.Context, id string) (Preview, bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	p, ok := s.data[id]
	return p, ok, nil
}

// Save upserts a preview.
func (s *MemoryStore) Save(_ context.Context, p Preview) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data[p.ID] = p
	return nil
}

// UpdateStatus sets the status of an existing preview. Missing rows are a
// no-op so remove stays idempotent.
func (s *MemoryStore) UpdateStatus(_ context.Context, id, status string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.data[id]
	if !ok {
		return nil
	}
	p.Status = status
	s.data[id] = p
	return nil
}

// List returns every preview sorted by id.
func (s *MemoryStore) List(_ context.Context) ([]Preview, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Preview, 0, len(s.data))
	for _, p := range s.data {
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// FileStore is a JSON snapshot with atomic replace. It is a cache of record
// identity, never the platform source of truth (Docker and the portal DB are).
type FileStore struct {
	mu   sync.Mutex
	path string
	data map[string]Preview
}

// OpenFileStore loads path, or returns an empty store when it does not exist.
func OpenFileStore(path string) (*FileStore, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil, errors.New("preview: empty state file path")
	}
	fs := &FileStore{path: path, data: map[string]Preview{}}
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fs, nil
		}
		return nil, fmt.Errorf("preview: read state file %s: %w", path, err)
	}
	if len(raw) > maxStateFileBytes {
		return nil, fmt.Errorf("preview: state file %s exceeds %d bytes", path, maxStateFileBytes)
	}
	var state stateFile
	if err := json.Unmarshal(raw, &state); err != nil {
		return nil, fmt.Errorf("preview: parse state file %s: %w", path, err)
	}
	for _, p := range state.Previews {
		if !PreviewIDPattern.MatchString(p.ID) {
			return nil, fmt.Errorf("preview: state file %s contains invalid preview id %q", path, p.ID)
		}
		if _, dup := fs.data[p.ID]; dup {
			return nil, fmt.Errorf("preview: state file %s contains duplicate preview id %q", path, p.ID)
		}
		fs.data[p.ID] = p
	}
	return fs, nil
}

// Get returns a copy of one preview.
func (s *FileStore) Get(_ context.Context, id string) (Preview, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.data[id]
	return p, ok, nil
}

// Save upserts and persists; a failed write is rolled back in memory.
func (s *FileStore) Save(_ context.Context, p Preview) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	prev, had := s.data[p.ID]
	s.data[p.ID] = p
	if err := s.persistLocked(); err != nil {
		if had {
			s.data[p.ID] = prev
		} else {
			delete(s.data, p.ID)
		}
		return err
	}
	return nil
}

// UpdateStatus updates and persists; a failed write is rolled back.
func (s *FileStore) UpdateStatus(_ context.Context, id, status string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.data[id]
	if !ok {
		return nil
	}
	prev := p
	p.Status = status
	s.data[id] = p
	if err := s.persistLocked(); err != nil {
		s.data[id] = prev
		return err
	}
	return nil
}

// List returns every preview sorted by id.
func (s *FileStore) List(_ context.Context) ([]Preview, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Preview, 0, len(s.data))
	for _, p := range s.data {
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// replaceAll swaps the whole snapshot and persists it with one atomic
// temp-file + rename. On any write error the in-memory snapshot and the file
// on disk are left exactly as they were.
func (s *FileStore) replaceAll(data map[string]Preview) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	prev := s.data
	s.data = data
	if err := s.persistLocked(); err != nil {
		s.data = prev
		return err
	}
	return nil
}

type stateFile struct {
	Version  int       `json:"version"`
	Previews []Preview `json:"previews"`
}

func (s *FileStore) persistLocked() error {
	state := stateFile{Version: stateFileVersion, Previews: make([]Preview, 0, len(s.data))}
	for _, p := range s.data {
		state.Previews = append(state.Previews, p)
	}
	sort.Slice(state.Previews, func(i, j int) bool { return state.Previews[i].ID < state.Previews[j].ID })
	encoded, err := json.Marshal(state)
	if err != nil {
		return fmt.Errorf("preview: encode state: %w", err)
	}

	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("preview: create state dir %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, ".previews-*.tmp")
	if err != nil {
		return fmt.Errorf("preview: create temp state: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := func() {
		tmp.Close()
		os.Remove(tmpName)
	}
	if err := tmp.Chmod(0o600); err != nil {
		cleanup()
		return fmt.Errorf("preview: chmod temp state: %w", err)
	}
	if _, err := tmp.Write(encoded); err != nil {
		cleanup()
		return fmt.Errorf("preview: write temp state: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return fmt.Errorf("preview: sync temp state: %w", err)
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return fmt.Errorf("preview: close temp state: %w", err)
	}
	if err := os.Rename(tmpName, s.path); err != nil {
		os.Remove(tmpName)
		return fmt.Errorf("preview: replace state file: %w", err)
	}
	return nil
}

// OpenStore selects the state backend: empty path means memory.
func OpenStore(path string) (Store, error) {
	if strings.TrimSpace(path) == "" {
		return NewMemoryStore(), nil
	}
	return OpenFileStore(path)
}

// LegacyRow is one row of the sqlite3 -json export of the legacy previews
// table. Nullable columns are pointers.
type LegacyRow struct {
	ID                    string  `json:"id"`
	ProjectSlug           *string `json:"project_slug"`
	ContainerName         *string `json:"container_name"`
	URL                   *string `json:"url"`
	CreatedAt             *int64  `json:"created_at"`
	ExpiresAt             *int64  `json:"expires_at"`
	Status                *string `json:"status"`
	SiteDigest            *string `json:"site_digest"`
	ArtifactImageID       *string `json:"artifact_image_id"`
	ImmutableSourceDigest *string `json:"immutable_source_digest"`
}

// LegacyExport is a decoded sqlite3 -json export plus the SHA-256 of the exact
// bytes that were read. The digest is written into cutover evidence.
type LegacyExport struct {
	Rows   []LegacyRow
	SHA256 string
}

// ImportOptions controls the one-shot cutover import. The zero value imports
// into an empty destination and refuses an existing non-empty state file.
type ImportOptions struct {
	Merge  bool
	Expect int
}

// ImportResult reports what an import wrote. Imported is the number of rows
// applied; Total is the destination record count after the import.
type ImportResult struct {
	Rows         int    `json:"rows"`
	Imported     int    `json:"imported"`
	Added        int    `json:"added"`
	Updated      int    `json:"updated"`
	Total        int    `json:"total"`
	ExportSHA256 string `json:"export_sha256"`
}

// LoadLegacyJSON reads the array produced by:
//
//	sqlite3 -json /var/lib/cloudif/preview-executor/previews.sqlite3 \
//	  'select * from previews;' > previews-export.json
func LoadLegacyJSON(path string) ([]LegacyRow, error) {
	export, err := LoadLegacyExport(path)
	if err != nil {
		return nil, err
	}
	return export.Rows, nil
}

// LoadLegacyExport reads and hashes a legacy export without writing anything.
func LoadLegacyExport(path string) (LegacyExport, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return LegacyExport{}, fmt.Errorf("preview: read legacy export %s: %w", path, err)
	}
	if len(raw) > maxStateFileBytes {
		return LegacyExport{}, fmt.Errorf("preview: legacy export %s exceeds %d bytes", path, maxStateFileBytes)
	}
	var rows []LegacyRow
	if err := json.Unmarshal(raw, &rows); err != nil {
		return LegacyExport{}, fmt.Errorf("preview: parse legacy export %s: %w", path, err)
	}
	sum := sha256.Sum256(raw)
	return LegacyExport{Rows: rows, SHA256: hex.EncodeToString(sum[:])}, nil
}

// Preview converts a legacy row into the Go record.
func (r LegacyRow) Preview() (Preview, error) {
	if !PreviewIDPattern.MatchString(strings.TrimSpace(r.ID)) {
		return Preview{}, fmt.Errorf("invalid preview id %q", r.ID)
	}
	p := Preview{
		ID:                    strings.TrimSpace(r.ID),
		ProjectSlug:           derefString(r.ProjectSlug),
		URL:                   derefString(r.URL),
		CreatedAt:             derefInt64(r.CreatedAt),
		ExpiresAt:             derefInt64(r.ExpiresAt),
		Status:                derefString(r.Status),
		SiteDigest:            derefString(r.SiteDigest),
		ArtifactImageID:       derefString(r.ArtifactImageID),
		ImmutableSourceDigest: derefString(r.ImmutableSourceDigest),
	}
	if p.ContainerName = derefString(r.ContainerName); p.ContainerName == "" {
		p.ContainerName = ContainerName(p.ID)
	}
	if p.URL == "" {
		p.URL = PreviewURL(DefaultPublicBaseURL, p.ID)
	}
	if p.Status == "" {
		p.Status = StatusActive
	}
	if p.SiteDigest == "" {
		p.SiteDigest = p.ImmutableSourceDigest
	}
	return p, nil
}

// ValidateLegacyRows checks an export without writing anything. Duplicate
// preview ids are rejected: a partially authoritative export must not be
// imported, and "last row wins" would silently drop history.
func ValidateLegacyRows(rows []LegacyRow) error {
	seen := make(map[string]int, len(rows))
	for i, row := range rows {
		p, err := row.Preview()
		if err != nil {
			return fmt.Errorf("preview: legacy row %d: %w", i, err)
		}
		if first, dup := seen[p.ID]; dup {
			return fmt.Errorf("preview: legacy row %d duplicates row %d (preview %s)", i, first, p.ID)
		}
		seen[p.ID] = i
	}
	return nil
}

// ImportLegacyFile applies a whole export to one JSON state file with a
// single atomic write. Either every row lands (and the destination is
// replaced atomically) or nothing changes. The destination must be empty
// unless opts.Merge is set.
func ImportLegacyFile(ctx context.Context, path string, export LegacyExport, opts ImportOptions) (ImportResult, error) {
	if opts.Expect < 0 {
		return ImportResult{}, errors.New("preview: import expect must be >= 0")
	}
	if err := ValidateLegacyRows(export.Rows); err != nil {
		return ImportResult{}, err
	}
	if opts.Expect > 0 && len(export.Rows) != opts.Expect {
		return ImportResult{}, fmt.Errorf("preview: legacy export has %d rows, expected %d", len(export.Rows), opts.Expect)
	}

	store, err := OpenFileStore(path)
	if err != nil {
		return ImportResult{}, err
	}
	if len(store.data) > 0 && !opts.Merge {
		return ImportResult{}, fmt.Errorf("preview: state file %s already holds %d previews; use -merge or a fresh -state", path, len(store.data))
	}

	next := make(map[string]Preview, len(store.data)+len(export.Rows))
	for id, p := range store.data {
		next[id] = p
	}
	added, updated := 0, 0
	for i, row := range export.Rows {
		p, err := row.Preview()
		if err != nil {
			// Unreachable after validation; kept as a defensive guard so a
			// future change cannot publish a partial snapshot.
			return ImportResult{}, fmt.Errorf("preview: legacy row %d: %w", i, err)
		}
		if _, exists := next[p.ID]; exists {
			updated++
		} else {
			added++
		}
		next[p.ID] = p
	}
	if err := store.replaceAll(next); err != nil {
		return ImportResult{}, err
	}
	return ImportResult{
		Rows:         len(export.Rows),
		Imported:     added + updated,
		Added:        added,
		Updated:      updated,
		Total:        len(next),
		ExportSHA256: export.SHA256,
	}, nil
}

// ImportLegacy writes every legacy row into dst and returns the count. It is
// the in-memory import path; cutover uses ImportLegacyFile for atomicity.
func ImportLegacy(ctx context.Context, rows []LegacyRow, dst Store) (int, error) {
	imported := 0
	for i, row := range rows {
		p, err := row.Preview()
		if err != nil {
			return imported, fmt.Errorf("preview: legacy row %d: %w", i, err)
		}
		if err := dst.Save(ctx, p); err != nil {
			return imported, fmt.Errorf("preview: import legacy row %d: %w", i, err)
		}
		imported++
	}
	return imported, nil
}

func derefString(p *string) string {
	if p == nil {
		return ""
	}
	return strings.TrimSpace(*p)
}

func derefInt64(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}
