package shadow

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Sample is one shadow cycle in the append-only ledger. Hash chains the
// previous line into this one so a deleted, reordered or edited sample is
// detectable by shadow-gate.
type Sample struct {
	Seq              int       `json:"seq"`
	At               time.Time `json:"at"`
	RunID            string    `json:"run_id"`
	Pass             bool      `json:"pass"`
	CandidateVersion string    `json:"candidate_version"`
	DockerAPIVersion string    `json:"docker_api_version,omitempty"`
	Checks           []Check   `json:"checks"`
	PrevHash         string    `json:"prev_hash"`
	Hash             string    `json:"hash"`
}

// Ledger appends samples with fsync and a SHA-256 hash chain.
type Ledger struct {
	mu   sync.Mutex
	path string
	last Sample
	seq  int
}

// OpenLedger loads the tail of an existing ledger. A torn final line (process
// killed mid-write) is truncated; anything else that is not a complete,
// well-formed line is an error.
func OpenLedger(path string) (*Ledger, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil, errors.New("shadow: empty ledger path")
	}
	l := &Ledger{path: path}
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return l, nil
		}
		return nil, fmt.Errorf("shadow: read ledger %s: %w", path, err)
	}
	if len(raw) == 0 {
		return l, nil
	}

	complete := raw
	if raw[len(raw)-1] != '\n' {
		idx := strings.LastIndexByte(string(raw), '\n')
		if idx < 0 {
			// A single partial line: the run died before the first fsync.
			if err := os.Remove(path); err != nil {
				return nil, fmt.Errorf("shadow: drop partial ledger %s: %w", path, err)
			}
			return l, nil
		}
		complete = raw[:idx+1]
		if err := os.WriteFile(path, complete, 0o600); err != nil {
			return nil, fmt.Errorf("shadow: truncate partial ledger %s: %w", path, err)
		}
	}

	scanner := bufio.NewScanner(strings.NewReader(string(complete)))
	scanner.Buffer(make([]byte, 64<<10), 4<<20)
	line := 0
	for scanner.Scan() {
		line++
		var sample Sample
		if err := json.Unmarshal(scanner.Bytes(), &sample); err != nil {
			return nil, fmt.Errorf("shadow: ledger %s line %d: %w", path, line, err)
		}
		if sample.Seq != line {
			return nil, fmt.Errorf("shadow: ledger %s line %d has seq %d", path, line, sample.Seq)
		}
		if sample.PrevHash != l.last.Hash {
			return nil, fmt.Errorf("shadow: ledger %s line %d breaks the hash chain", path, line)
		}
		if sample.Hash != sample.computeHash() {
			return nil, fmt.Errorf("shadow: ledger %s line %d has an invalid hash", path, line)
		}
		l.last = sample
		l.seq = sample.Seq
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("shadow: ledger %s: %w", path, err)
	}
	return l, nil
}

// LastRunID returns the run id of the last sample already in the ledger, or
// the empty string for a fresh ledger. A restarted soak reuses it so the
// 24 h hash chain is not invalidated by a mixed run_id.
func (l *Ledger) LastRunID() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.last.RunID
}

// Append fills seq/prev/hash and writes one fsynced line.
func (l *Ledger) Append(sample Sample) error {
	l.mu.Lock()
	defer l.mu.Unlock()

	sample.Seq = l.seq + 1
	sample.PrevHash = l.last.Hash
	sample.Hash = sample.computeHash()
	encoded, err := json.Marshal(sample)
	if err != nil {
		return fmt.Errorf("shadow: encode sample: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(l.path), 0o750); err != nil {
		return fmt.Errorf("shadow: create ledger dir: %w", err)
	}
	file, err := os.OpenFile(l.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("shadow: open ledger: %w", err)
	}
	defer file.Close()
	if _, err := file.Write(append(encoded, '\n')); err != nil {
		return fmt.Errorf("shadow: append ledger: %w", err)
	}
	if err := file.Sync(); err != nil {
		return fmt.Errorf("shadow: sync ledger: %w", err)
	}
	l.last = sample
	l.seq = sample.Seq
	return nil
}

func (s Sample) computeHash() string {
	clone := s
	clone.Hash = ""
	encoded, _ := json.Marshal(clone)
	sum := sha256.Sum256(append([]byte(clone.PrevHash+"\n"), encoded...))
	return hex.EncodeToString(sum[:])
}

// ReadLedger returns every sample and verifies sequence and hash chain.
func ReadLedger(path string) ([]Sample, error) {
	ledger, err := OpenLedger(path)
	if err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	_ = ledger
	var samples []Sample
	scanner := bufio.NewScanner(strings.NewReader(string(raw)))
	scanner.Buffer(make([]byte, 64<<10), 4<<20)
	line := 0
	for scanner.Scan() {
		line++
		var sample Sample
		if err := json.Unmarshal(scanner.Bytes(), &sample); err != nil {
			return nil, fmt.Errorf("shadow: ledger %s line %d: %w", path, line, err)
		}
		if sample.Hash != sample.computeHash() {
			return nil, fmt.Errorf("shadow: ledger %s line %d has an invalid hash", path, line)
		}
		samples = append(samples, sample)
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return samples, nil
}
