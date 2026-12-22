package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// Store persists a ledger in <dir>/state.json using write-fsync-rename. It has
// no dependency on a database engine.
type Store struct {
	dir  string
	path string
}

// LegacyDatabaseName is the SQLite ledger written by the Python executor. Its
// presence next to a missing state.json means the import never ran.
const LegacyDatabaseName = "state.sqlite3"

// Sentinel errors callers use to add operator guidance.
var (
	// ErrLedgerMissing reports a missing state.json that the caller did not
	// allow (empty ledgers are a footgun during a cutover).
	ErrLedgerMissing = errors.New("state ledger is missing")
	// ErrLegacyLedgerUnmigrated reports a legacy SQLite ledger with no
	// imported state.json.
	ErrLegacyLedgerUnmigrated = errors.New("legacy SQLite ledger is not migrated")
)

// LoadOptions controls how LoadWith treats a missing ledger file.
type LoadOptions struct {
	// AllowEmpty permits a missing state.json (a genuine first boot).
	AllowEmpty bool
}

// NewStore returns a store rooted at dir. dir is created on first Save.
func NewStore(dir string) *Store {
	return &Store{dir: dir, path: filepath.Join(dir, "state.json")}
}

// Path returns the ledger file path.
func (s *Store) Path() string { return s.path }

// Load reads the ledger and accepts a missing file as an empty ledger. It is
// the lenient entry point used by tests and tooling; the service calls
// LoadWith so a misplaced STATE_DIR cannot silently serve an empty ledger.
func (s *Store) Load() (*Ledger, error) {
	return s.LoadWith(LoadOptions{AllowEmpty: true})
}

// LoadWith reads the ledger. A missing file is only tolerated when
// opts.AllowEmpty is set; a legacy SQLite ledger without an import is always an
// error, because starting empty would adopt the live alias container and
// renumber release history in the wrong directory.
func (s *Store) LoadWith(opts LoadOptions) (*Ledger, error) {
	b, err := os.ReadFile(s.path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return s.emptyLedger(opts)
		}
		return nil, fmt.Errorf("read %s: %w", s.path, err)
	}
	var l Ledger
	if err := json.Unmarshal(b, &l); err != nil {
		return nil, fmt.Errorf("decode %s: %w", s.path, err)
	}
	l.Normalize()
	if err := l.Validate(); err != nil {
		return nil, fmt.Errorf("validate %s: %w", s.path, err)
	}
	return &l, nil
}

// emptyLedger decides whether a missing state.json is a first boot or a
// configuration mistake.
func (s *Store) emptyLedger(opts LoadOptions) (*Ledger, error) {
	legacy := filepath.Join(s.dir, LegacyDatabaseName)
	if st, err := os.Stat(legacy); err == nil && !st.IsDir() {
		return nil, fmt.Errorf("%w: %s exists but %s does not; run state-migrate with -dir %s before starting the service",
			ErrLegacyLedgerUnmigrated, legacy, s.path, s.dir)
	}
	if !opts.AllowEmpty {
		return nil, fmt.Errorf("%w: %s not found in %s; import the legacy state with state-migrate -dir %s before starting the service",
			ErrLedgerMissing, filepath.Base(s.path), s.dir, s.dir)
	}
	return New(), nil
}

// Save writes the ledger atomically. The caller must not mutate the ledger
// concurrently with Save.
func (s *Store) Save(l *Ledger) error {
	if l == nil {
		return errors.New("ledger is nil")
	}
	if err := l.Validate(); err != nil {
		return fmt.Errorf("refusing to save invalid ledger: %w", err)
	}
	if err := os.MkdirAll(s.dir, 0o750); err != nil {
		return fmt.Errorf("create state dir: %w", err)
	}
	b, err := json.MarshalIndent(l, "", "  ")
	if err != nil {
		return fmt.Errorf("encode ledger: %w", err)
	}
	b = append(b, '\n')

	tmp, err := os.CreateTemp(s.dir, ".state-*.json")
	if err != nil {
		return fmt.Errorf("create temp ledger: %w", err)
	}
	tmpName := tmp.Name()
	defer func() {
		_ = os.Remove(tmpName)
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp ledger: %w", err)
	}
	if _, err := tmp.Write(b); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp ledger: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("fsync temp ledger: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp ledger: %w", err)
	}
	if err := os.Rename(tmpName, s.path); err != nil {
		return fmt.Errorf("replace ledger: %w", err)
	}
	syncDir(s.dir)
	return nil
}

// syncDir makes the rename durable on POSIX. Windows does not support opening
// a directory for fsync; a failure there is harmless for this service.
func syncDir(dir string) {
	d, err := os.Open(dir)
	if err != nil {
		return
	}
	defer d.Close()
	_ = d.Sync()
}
