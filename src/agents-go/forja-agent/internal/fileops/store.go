// Package fileops persists the per-file commit/rollback ledger used by the
// legacy FileOps routes (/project/file/{history,commit,rollback,debug}).
//
// The Python agent kept this ledger in SQLite
// (/var/lib/cloudif/forja-agent/fileops.db, table file_events). ADR-0001 §10.3
// forbids new SQLite databases, and this module is stdlib-only, so the ledger
// is an append-only JSONL file per project:
//
//	<dir>/<slug>.jsonl
//
// Every line is one complete event, written with a single write followed by
// fsync, and IDs are assigned per project in ascending order so that the
// legacy `event_id` / `target_event_id` integers keep their meaning. A line
// torn by a crash is skipped on read (never repaired in place), which keeps
// the ledger append-only.
//
// Content is stored as base64 with an explicit presence flag. The Python
// column was TEXT and could not distinguish NULL from an empty file without
// the value itself; the flag removes that ambiguity and keeps binary files
// byte-exact for rollback.
//
// Migration from fileops.db is a one-time operator step:
// scripts/import-fileops.py rewrites the SQLite rows into this same format.
package fileops

import (
	"bufio"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"cloudiff.local/agents/forja-agent/internal/domain"
)

// Event is one row of the ledger. The field names of the wire view are the
// ones the Python agent returned from GET /project/file/history; the storage
// fields are additive and never leave this package.
type Event struct {
	ID           int64  `json:"id"`
	TS           string `json:"ts"`
	ProjectSlug  string `json:"project_slug"`
	Repo         string `json:"repo"`
	Branch       string `json:"branch"`
	Path         string `json:"path"`
	Action       string `json:"action"`
	Status       string `json:"status"`
	CommitSHA    string `json:"commit_sha"`
	BeforeSHA256 string `json:"before_sha256"`
	AfterSHA256  string `json:"after_sha256"`
	Message      string `json:"message"`
	Source       string `json:"source"`

	// Storage-only fields.
	BeforePresent    bool   `json:"before_present,omitempty"`
	BeforeContent64  string `json:"before_content_b64,omitempty"`
	AfterPresent     bool   `json:"after_present,omitempty"`
	AfterContent64   string `json:"after_content_b64,omitempty"`
	RawResponse      string `json:"raw_response,omitempty"`
	IdempotencyKey   string `json:"idempotency_key,omitempty"`
	RequestDigest    string `json:"request_digest,omitempty"`
	TargetEventID    int64  `json:"target_event_id,omitempty"`
	ForgejoStatusSet int    `json:"forgejo_status,omitempty"`
}

// Before returns the stored pre-image and whether it existed.
func (e Event) Before() ([]byte, bool, error) {
	return decodeContent(e.BeforePresent, e.BeforeContent64)
}

// After returns the stored post-image and whether it existed.
func (e Event) After() ([]byte, bool, error) {
	return decodeContent(e.AfterPresent, e.AfterContent64)
}

// View returns exactly the fields GET /project/file/history exposes. Content
// is deliberately absent: the Python SELECT did not include it.
func (e Event) View() map[string]any {
	return map[string]any{
		"id":            e.ID,
		"ts":            e.TS,
		"project_slug":  e.ProjectSlug,
		"repo":          e.Repo,
		"branch":        e.Branch,
		"path":          e.Path,
		"action":        e.Action,
		"status":        e.Status,
		"commit_sha":    e.CommitSHA,
		"before_sha256": e.BeforeSHA256,
		"after_sha256":  e.AfterSHA256,
		"message":       e.Message,
		"source":        e.Source,
	}
}

// DebugView is the event shape of GET /project/file/debug: the same fields
// plus a truncated raw response and no content.
func (e Event) DebugView() map[string]any {
	view := e.View()
	view["raw_response_preview"] = truncate(e.RawResponse, 1200)
	return view
}

// Store is the ledger root.
type Store struct {
	dir string
	log *slog.Logger

	mu    sync.Mutex
	locks map[string]*sync.Mutex
	next  map[string]int64
}

// New creates the directory and returns a store.
func New(dir string, log *slog.Logger) (*Store, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, errors.New("fileops: empty directory")
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, fmt.Errorf("fileops: create %s: %w", dir, err)
	}
	if log == nil {
		log = slog.Default()
	}
	return &Store{dir: dir, log: log, locks: map[string]*sync.Mutex{}, next: map[string]int64{}}, nil
}

// Dir exposes the ledger directory (readiness and tests).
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
		return "", fmt.Errorf("fileops: invalid slug %q", slug)
	}
	return filepath.Join(s.dir, slug+".jsonl"), nil
}

// Append assigns the next ID and durably appends the event.
func (s *Store) Append(slug string, event Event) (Event, error) {
	path, err := s.path(slug)
	if err != nil {
		return Event{}, err
	}
	lock := s.lockFor(slug)
	lock.Lock()
	defer lock.Unlock()

	id, err := s.nextIDLocked(slug, path)
	if err != nil {
		return Event{}, err
	}
	event.ID = id
	event.ProjectSlug = slug
	if event.TS == "" {
		event.TS = Now()
	}
	raw, err := json.Marshal(event)
	if err != nil {
		return Event{}, err
	}
	raw = append(raw, '\n')

	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o600)
	if err != nil {
		return Event{}, err
	}
	// A crash (kill -9) can leave a partial line without its trailing newline.
	// Start the next event on a fresh line so the torn fragment stays isolated
	// and the new event remains readable; the ledger is still append-only and
	// the torn line is never rewritten in place.
	prefixNewline := false
	if info, statErr := f.Stat(); statErr == nil && info.Size() > 0 {
		last := make([]byte, 1)
		if _, readErr := f.ReadAt(last, info.Size()-1); readErr == nil && last[0] != '\n' {
			prefixNewline = true
		}
	}
	if prefixNewline {
		raw = append([]byte{'\n'}, raw...)
	}
	if _, err := f.Write(raw); err != nil {
		f.Close()
		return Event{}, err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return Event{}, err
	}
	if err := f.Close(); err != nil {
		return Event{}, err
	}
	s.mu.Lock()
	s.next[slug] = id + 1
	s.mu.Unlock()
	return event, nil
}

func (s *Store) nextIDLocked(slug, path string) (int64, error) {
	s.mu.Lock()
	cached, ok := s.next[slug]
	s.mu.Unlock()
	if ok && cached > 0 {
		return cached, nil
	}
	events, err := s.read(slug, path)
	if err != nil {
		return 0, err
	}
	var max int64
	for _, event := range events {
		if event.ID > max {
			max = event.ID
		}
	}
	return max + 1, nil
}

// History returns the newest events first. When path is empty the Python
// query used 100 rows, otherwise 50; callers pass the limit.
func (s *Store) History(slug, path string, limit int) ([]Event, error) {
	full, err := s.path(slug)
	if err != nil {
		return nil, err
	}
	events, err := s.read(slug, full)
	if err != nil {
		return nil, err
	}
	out := make([]Event, 0, limit)
	for i := len(events) - 1; i >= 0 && len(out) < limit; i-- {
		if path != "" && events[i].Path != path {
			continue
		}
		out = append(out, events[i])
	}
	return out, nil
}

// Find returns one event by ID (optionally constrained to a path).
func (s *Store) Find(slug, path string, id int64) (Event, bool, error) {
	full, err := s.path(slug)
	if err != nil {
		return Event{}, false, err
	}
	events, err := s.read(slug, full)
	if err != nil {
		return Event{}, false, err
	}
	for _, event := range events {
		if event.ID != id {
			continue
		}
		if path != "" && event.Path != path {
			continue
		}
		return event, true, nil
	}
	return Event{}, false, nil
}

// Latest returns the newest event for a path whose status is in statuses.
func (s *Store) Latest(slug, path string, statuses ...string) (Event, bool, error) {
	full, err := s.path(slug)
	if err != nil {
		return Event{}, false, err
	}
	events, err := s.read(slug, full)
	if err != nil {
		return Event{}, false, err
	}
	allowed := map[string]struct{}{}
	for _, status := range statuses {
		allowed[status] = struct{}{}
	}
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].Path != path {
			continue
		}
		if _, ok := allowed[events[i].Status]; !ok {
			continue
		}
		return events[i], true, nil
	}
	return Event{}, false, nil
}

// ByIdempotencyKey finds a previously registered event with the same key.
func (s *Store) ByIdempotencyKey(slug, key string) (Event, bool, error) {
	if key == "" {
		return Event{}, false, nil
	}
	full, err := s.path(slug)
	if err != nil {
		return Event{}, false, err
	}
	events, err := s.read(slug, full)
	if err != nil {
		return Event{}, false, err
	}
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].IdempotencyKey == key {
			return events[i], true, nil
		}
	}
	return Event{}, false, nil
}

// Ready verifies the ledger directory accepts writes.
func (s *Store) Ready() error {
	f, err := os.CreateTemp(s.dir, ".ready-*")
	if err != nil {
		return err
	}
	name := f.Name()
	f.Close()
	return os.Remove(name)
}

func (s *Store) read(slug, path string) ([]Event, error) {
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	defer f.Close()

	events := []Event{}
	reader := bufio.NewReaderSize(f, 64*1024)
	line := 0
	for {
		raw, readErr := reader.ReadBytes('\n')
		if len(raw) > 0 {
			line++
			trimmed := strings.TrimSpace(string(raw))
			if trimmed != "" {
				event := Event{}
				if err := json.Unmarshal([]byte(trimmed), &event); err != nil {
					// A torn or hand-edited line is skipped; the ledger is
					// append-only and never rewritten in place.
					s.log.Warn("fileops: skipping unreadable ledger line",
						"project_slug", slug, "line", line, "error", err)
				} else {
					events = append(events, event)
				}
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				break
			}
			return nil, readErr
		}
	}
	sort.Slice(events, func(i, j int) bool { return events[i].ID < events[j].ID })
	return events, nil
}

// Now is the legacy _v118_now(): UTC, second precision, trailing Z.
func Now() string { return time.Now().UTC().Format("2006-01-02T15:04:05") + "Z" }

// EncodeContent prepares content for storage.
func EncodeContent(content []byte, present bool) (string, bool) {
	if !present {
		return "", false
	}
	return base64.StdEncoding.EncodeToString(content), true
}

func decodeContent(present bool, encoded string) ([]byte, bool, error) {
	if !present {
		return nil, false, nil
	}
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, false, fmt.Errorf("fileops: decode content: %w", err)
	}
	return raw, true, nil
}

func truncate(value string, limit int) string {
	if len(value) <= limit {
		return value
	}
	return value[:limit]
}
