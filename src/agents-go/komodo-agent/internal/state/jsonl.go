package state

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

// JSONL is an append-only local audit sink. It is explicitly NOT a source of
// truth: it exists so the agent can start and expose an honest local audit
// trail when PostgreSQL is not configured. /readyz and /agent/routes report
// authoritative=false for this backend.
type JSONL struct {
	path     string
	maxBytes int64

	mu     sync.Mutex
	file   *os.File
	size   int64
	nextID int64
}

// OpenJSONL opens (creating if needed) the audit file.
func OpenJSONL(path string, maxBytes int64) (*JSONL, error) {
	if path == "" {
		return nil, errors.New("jsonl audit path is empty")
	}
	if maxBytes <= 0 {
		maxBytes = 64 * 1024 * 1024
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("create audit dir: %w", err)
	}
	j := &JSONL{path: path, maxBytes: maxBytes}
	if err := j.scan(); err != nil {
		return nil, err
	}
	if err := j.open(); err != nil {
		return nil, err
	}
	return j, nil
}

func (j *JSONL) open() error {
	f, err := os.OpenFile(j.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("open audit file: %w", err)
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return fmt.Errorf("stat audit file: %w", err)
	}
	j.file = f
	j.size = info.Size()
	return nil
}

func (j *JSONL) scan() error {
	f, err := os.Open(j.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			j.nextID = 1
			return nil
		}
		return fmt.Errorf("read audit file: %w", err)
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 8*1024*1024)
	for sc.Scan() {
		var d Deployment
		if err := json.Unmarshal(sc.Bytes(), &d); err != nil {
			continue
		}
		if d.ID >= j.nextID {
			j.nextID = d.ID
		}
	}
	if err := sc.Err(); err != nil {
		return fmt.Errorf("scan audit file: %w", err)
	}
	j.nextID++
	if j.nextID < 1 {
		j.nextID = 1
	}
	return nil
}

// Mode implements Store.
func (j *JSONL) Mode() string { return "jsonl" }

// Authoritative implements Store.
func (j *JSONL) Authoritative() bool { return false }

// Ping implements Store.
func (j *JSONL) Ping(context.Context) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.file == nil {
		return errors.New("jsonl audit file is closed")
	}
	return nil
}

// ListDeployments implements Store.
func (j *JSONL) ListDeployments(ctx context.Context, project string, limit int) ([]Deployment, error) {
	limit = ClampLimit(limit)
	j.mu.Lock()
	defer j.mu.Unlock()

	f, err := os.Open(j.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []Deployment{}, nil
		}
		return nil, fmt.Errorf("open audit for read: %w", err)
	}
	defer f.Close()

	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 8*1024*1024)
	ring := make([]Deployment, 0, limit)
	corrupt := 0
	total := 0
	for sc.Scan() {
		total++
		if total%1024 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		var d Deployment
		if err := json.Unmarshal(sc.Bytes(), &d); err != nil {
			corrupt++
			continue
		}
		if project != "" && d.Project != project {
			continue
		}
		ring = append(ring, d)
		if len(ring) > limit {
			ring = ring[1:]
		}
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("scan audit for read: %w", err)
	}
	if total > 0 && corrupt == total {
		return nil, errors.New("audit file contains no decodable rows")
	}
	out := make([]Deployment, len(ring))
	for i := range ring {
		out[len(ring)-1-i] = ring[i]
	}
	return out, nil
}

// GetIntegration implements Store. JSONL cannot serve project bindings.
func (j *JSONL) GetIntegration(context.Context, string) (Integration, error) {
	return Integration{}, ErrUnsupported
}

// AppendDeployment implements Store.
func (j *JSONL) AppendDeployment(_ context.Context, d Deployment) (int64, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.file == nil {
		return 0, errors.New("jsonl audit file is closed")
	}
	d.ID = j.nextID
	if d.CreatedAt == "" {
		d.CreatedAt = Now()
	}
	line, err := json.Marshal(d)
	if err != nil {
		return 0, fmt.Errorf("encode audit row: %w", err)
	}
	line = append(line, '\n')
	if j.size+int64(len(line)) > j.maxBytes {
		if err := j.rotate(); err != nil {
			return 0, err
		}
	}
	n, err := j.file.Write(line)
	if err != nil {
		return 0, fmt.Errorf("append audit row: %w", err)
	}
	j.size += int64(n)
	if err := j.file.Sync(); err != nil {
		return 0, fmt.Errorf("sync audit row: %w", err)
	}
	j.nextID++
	return d.ID, nil
}

func (j *JSONL) rotate() error {
	if j.file != nil {
		_ = j.file.Close()
	}
	rotated := j.path + ".1"
	_ = os.Remove(rotated)
	if err := os.Rename(j.path, rotated); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("rotate audit: %w", err)
	}
	j.size = 0
	return j.open()
}

// Close implements Store.
func (j *JSONL) Close() error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.file == nil {
		return nil
	}
	err := j.file.Close()
	j.file = nil
	return err
}
