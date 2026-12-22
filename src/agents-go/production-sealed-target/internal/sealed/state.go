package sealed

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"time"
)

// StateSource names where a status snapshot came from.
type StateSource string

const (
	// SourceFile means the document was read from the sealed state file.
	SourceFile StateSource = "file"
	// SourceFallback means the legacy in-memory default was used.
	SourceFallback StateSource = "fallback"
)

var (
	// ErrStateTooLarge means the state document exceeded maxStateBytes.
	ErrStateTooLarge = errors.New("sealed: state document exceeds size limit")
	// ErrStateInvalid means the state document is not valid JSON.
	ErrStateInvalid = errors.New("sealed: state document is not valid JSON")
)

// Snapshot is one read of the sealed state document.
type Snapshot struct {
	// Raw is the compact JSON document, safe to splice into a response.
	Raw []byte
	// Source records whether Raw came from the file or the fallback.
	Source StateSource
	// Err is non-nil when the file existed but could not be used. A missing
	// file is not an error: the sealed target starts sealed by design.
	Err error
}

// Store reads the sealed state document. It holds no state between reads and
// never writes.
type Store struct {
	path string
	now  func() time.Time
}

// NewStore returns a read-only store for path.
func NewStore(path string) *Store {
	return &Store{path: path, now: time.Now}
}

// Path returns the configured state document path.
func (s *Store) Path() string { return s.path }

// Read returns the current state document, falling back to the legacy default
// document exactly as the Python service did. Every failure path returns a
// usable snapshot; only Err records that the file was present and unusable.
func (s *Store) Read() Snapshot {
	f, err := os.Open(s.path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return s.fallback(nil)
		}
		return s.fallback(fmt.Errorf("open state: %w", err))
	}
	defer func() { _ = f.Close() }()

	raw, err := io.ReadAll(io.LimitReader(f, maxStateBytes+1))
	if err != nil {
		return s.fallback(fmt.Errorf("read state: %w", err))
	}
	if len(raw) > maxStateBytes {
		return s.fallback(ErrStateTooLarge)
	}
	if !json.Valid(raw) {
		return s.fallback(ErrStateInvalid)
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, raw); err != nil {
		return s.fallback(ErrStateInvalid)
	}
	return Snapshot{Raw: compact.Bytes(), Source: SourceFile}
}

// fallbackState mirrors, in order, the dict literal of the legacy service:
// project_slug, sealed, activation_allowed, production_effects_enabled,
// active_release_id, artifact_alias_attached, published_ports, created_at.
type fallbackState struct {
	ProjectSlug              string   `json:"project_slug"`
	Sealed                   bool     `json:"sealed"`
	ActivationAllowed        bool     `json:"activation_allowed"`
	ProductionEffectsEnabled bool     `json:"production_effects_enabled"`
	ActiveReleaseID          *string  `json:"active_release_id"`
	ArtifactAliasAttached    bool     `json:"artifact_alias_attached"`
	PublishedPorts           []string `json:"published_ports"`
	CreatedAt                int64    `json:"created_at"`
}

func (s *Store) fallback(cause error) Snapshot {
	doc := fallbackState{
		ProjectSlug:              ProjectSlug,
		Sealed:                   true,
		ActivationAllowed:        false,
		ProductionEffectsEnabled: false,
		ArtifactAliasAttached:    false,
		PublishedPorts:           []string{},
		CreatedAt:                s.now().Unix(),
	}
	raw, err := marshalJSON(doc)
	if err != nil {
		// Unreachable for this type, but a sealed target must never 500 on a
		// status read: answer with an empty object and report the cause.
		return Snapshot{Raw: []byte("{}"), Source: SourceFallback, Err: errors.Join(cause, err)}
	}
	return Snapshot{Raw: raw, Source: SourceFallback, Err: cause}
}

// marshalJSON encodes v without HTML escaping and without the trailing
// newline that json.Encoder adds, matching Python's json.dumps(separators).
func marshalJSON(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}
