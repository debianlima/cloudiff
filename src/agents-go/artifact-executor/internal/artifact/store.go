package artifact

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Record is the persisted build state.
type Record struct {
	BuildID     string
	ProjectSlug string
	Status      string // running | succeeded | blocked | failed
	CreatedAt   int64
	UpdatedAt   int64
	// Result is the compact result JSON, nil while running.
	Result json.RawMessage
	Log    string
}

// Store persists artifact build state. The Go executor deliberately does not
// create a SQLite database (ADR-0001 / contract: sqlite_allowed=false); the
// default implementation writes immutable evidence files.
type Store interface {
	Get(ctx context.Context, buildID string) (Record, bool, error)
	Reserve(ctx context.Context, buildID, projectSlug string, now time.Time) error
	Finish(ctx context.Context, buildID, status string, result any, logText string, now time.Time) error
}

type fileRecord struct {
	BuildID     string          `json:"build_id"`
	ProjectSlug string          `json:"project_slug"`
	Status      string          `json:"status"`
	CreatedAt   int64           `json:"created_at"`
	UpdatedAt   int64           `json:"updated_at"`
	Result      json.RawMessage `json:"result_json"`
	Log         string          `json:"log"`
}

// buildStatuses are the four states the Python executor persisted. Anything
// else is rejected before an evidence file is written.
var buildStatuses = map[string]struct{}{
	"running": {}, "succeeded": {}, "blocked": {}, "failed": {},
}

// FileStore stores one JSON document per build under <root>/results.
type FileStore struct {
	Root string
	mu   sync.Mutex
}

func NewFileStore(root string) *FileStore { return &FileStore{Root: root} }

func (s *FileStore) path(buildID string) string {
	return filepath.Join(s.Root, "results", buildID+".json")
}

func (s *FileStore) Get(_ context.Context, buildID string) (Record, bool, error) {
	if !uuidRe.MatchString(buildID) {
		return Record{}, false, fmt.Errorf("invalid build_id %q", buildID)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	raw, err := os.ReadFile(s.path(buildID))
	if err != nil {
		if os.IsNotExist(err) {
			return Record{}, false, nil
		}
		return Record{}, false, err
	}
	var doc fileRecord
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&doc); err != nil {
		return Record{}, false, fmt.Errorf("store_corrupt: %w", err)
	}
	result := doc.Result
	if len(bytes.TrimSpace(result)) == 0 || bytes.Equal(bytes.TrimSpace(result), []byte("null")) {
		result = nil
	}
	return Record{
		BuildID: doc.BuildID, ProjectSlug: doc.ProjectSlug, Status: doc.Status,
		CreatedAt: doc.CreatedAt, UpdatedAt: doc.UpdatedAt, Result: result, Log: doc.Log,
	}, true, nil
}

func (s *FileStore) Reserve(_ context.Context, buildID, projectSlug string, now time.Time) error {
	if !uuidRe.MatchString(buildID) {
		return fmt.Errorf("invalid build_id %q", buildID)
	}
	if !slugRe.MatchString(projectSlug) {
		return fmt.Errorf("invalid project_slug %q", projectSlug)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	doc := fileRecord{
		BuildID: buildID, ProjectSlug: projectSlug, Status: "running",
		CreatedAt: now.Unix(), UpdatedAt: now.Unix(), Result: nil, Log: "reserved\n",
	}
	raw, err := marshalJSON(doc)
	if err != nil {
		return err
	}
	return atomicWrite(s.path(buildID), raw, 0o600)
}

func (s *FileStore) Finish(_ context.Context, buildID, status string, result any, logText string, now time.Time) error {
	if !uuidRe.MatchString(buildID) {
		return fmt.Errorf("invalid build_id %q", buildID)
	}
	if _, ok := buildStatuses[status]; !ok {
		return fmt.Errorf("invalid status %q for %s", status, buildID)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	doc := fileRecord{BuildID: buildID, Status: status, CreatedAt: now.Unix(), UpdatedAt: now.Unix(), Log: logText}
	if existing, err := os.ReadFile(s.path(buildID)); err == nil {
		var previous fileRecord
		if err := json.Unmarshal(existing, &previous); err == nil {
			doc.ProjectSlug = previous.ProjectSlug
			doc.CreatedAt = previous.CreatedAt
		}
	}
	if result != nil {
		raw, err := marshalJSON(result)
		if err != nil {
			return err
		}
		doc.Result = raw
	}
	raw, err := marshalJSON(doc)
	if err != nil {
		return err
	}
	return atomicWrite(s.path(buildID), raw, 0o600)
}

// Records lists every persisted evidence document. Files that do not map to a
// 36-character build id are ignored so an operator note in the directory cannot
// break a migration. The result is ordered by created_at and then build_id.
func (s *FileStore) Records(_ context.Context) ([]Record, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entries, err := os.ReadDir(filepath.Join(s.Root, "results"))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	records := make([]Record, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := strings.TrimSuffix(entry.Name(), ".json")
		if name == entry.Name() || !uuidRe.MatchString(name) {
			continue
		}
		raw, err := os.ReadFile(s.path(name))
		if err != nil {
			return nil, err
		}
		var doc fileRecord
		if err := json.Unmarshal(raw, &doc); err != nil {
			return nil, fmt.Errorf("store_corrupt: %s: %w", name, err)
		}
		if doc.BuildID != name {
			return nil, fmt.Errorf("store_corrupt: %s: build_id %q does not match the file name", name, doc.BuildID)
		}
		if _, ok := buildStatuses[doc.Status]; !ok {
			return nil, fmt.Errorf("store_corrupt: %s: invalid status %q", name, doc.Status)
		}
		if len(bytes.TrimSpace(doc.Result)) > 0 && !json.Valid(doc.Result) {
			return nil, fmt.Errorf("store_corrupt: %s: invalid result_json", name)
		}
		record := Record{
			BuildID: doc.BuildID, ProjectSlug: doc.ProjectSlug, Status: doc.Status,
			CreatedAt: doc.CreatedAt, UpdatedAt: doc.UpdatedAt, Log: doc.Log,
		}
		if len(bytes.TrimSpace(doc.Result)) > 0 && !bytes.Equal(bytes.TrimSpace(doc.Result), []byte("null")) {
			record.Result = doc.Result
		}
		records = append(records, record)
	}
	sort.Slice(records, func(i, j int) bool {
		if records[i].CreatedAt != records[j].CreatedAt {
			return records[i].CreatedAt < records[j].CreatedAt
		}
		return records[i].BuildID < records[j].BuildID
	})
	return records, nil
}

// ImportRecord restores one record verbatim, as exported by the Python SQLite
// executor. It validates identity, status and result JSON, never calls Docker
// and never leaves a partially written file. With overwrite=false an existing
// evidence file is kept and the second return value is false.
func (s *FileStore) ImportRecord(_ context.Context, record Record, overwrite bool) (bool, error) {
	if !uuidRe.MatchString(record.BuildID) {
		return false, fmt.Errorf("invalid build_id %q", record.BuildID)
	}
	if _, ok := buildStatuses[record.Status]; !ok {
		return false, fmt.Errorf("invalid status %q for %s", record.Status, record.BuildID)
	}
	if len(bytes.TrimSpace(record.Result)) > 0 && !json.Valid(record.Result) {
		return false, fmt.Errorf("invalid result_json for %s", record.BuildID)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !overwrite {
		if _, err := os.Stat(s.path(record.BuildID)); err == nil {
			return false, nil
		}
	}
	doc := fileRecord{
		BuildID: record.BuildID, ProjectSlug: record.ProjectSlug, Status: record.Status,
		CreatedAt: record.CreatedAt, UpdatedAt: record.UpdatedAt, Log: record.Log,
	}
	if len(bytes.TrimSpace(record.Result)) > 0 {
		doc.Result = record.Result
	}
	raw, err := marshalJSON(doc)
	if err != nil {
		return false, err
	}
	if err := atomicWrite(s.path(record.BuildID), raw, 0o600); err != nil {
		return false, err
	}
	return true, nil
}

// MemoryStore is an in-memory Store for tests and single-shot runs.
type MemoryStore struct {
	mu      sync.Mutex
	records map[string]Record
}

func NewMemoryStore() *MemoryStore { return &MemoryStore{records: map[string]Record{}} }

func (s *MemoryStore) Get(_ context.Context, buildID string) (Record, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	record, found := s.records[buildID]
	return record, found, nil
}

func (s *MemoryStore) Reserve(_ context.Context, buildID, projectSlug string, now time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.records[buildID] = Record{
		BuildID: buildID, ProjectSlug: projectSlug, Status: "running",
		CreatedAt: now.Unix(), UpdatedAt: now.Unix(), Result: nil, Log: "reserved\n",
	}
	return nil
}

func (s *MemoryStore) Finish(_ context.Context, buildID, status string, result any, logText string, now time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	record := s.records[buildID]
	record.BuildID = buildID
	record.Status = status
	record.UpdatedAt = now.Unix()
	record.Log = logText
	if record.CreatedAt == 0 {
		record.CreatedAt = now.Unix()
	}
	if result != nil {
		raw, err := marshalJSON(result)
		if err != nil {
			return err
		}
		record.Result = raw
	}
	s.records[buildID] = record
	return nil
}
