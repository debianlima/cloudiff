package runtimebackfill

import (
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"
)

// ExportSource records provenance of an export. SQLite reads must be read-only.
type ExportSource struct {
	Kind          string `json:"kind"`
	Path          string `json:"path,omitempty"`
	ReadOnly      bool   `json:"read_only"`
	SQLiteVersion string `json:"sqlite_version,omitempty"`
}

// RawTable is one table inside the versioned JSON export. Column and RowCount
// are redundant on purpose so counts/columns can be validated on import.
type RawTable struct {
	Present  bool             `json:"present"`
	Columns  []string         `json:"columns"`
	RowCount int              `json:"row_count"`
	Rows     []map[string]any `json:"rows"`
}

// RawExport is the JSON document exchanged between the read-only SQLite export
// and the PostgreSQL import.
type RawExport struct {
	Format      string              `json:"format"`
	GeneratedAt string              `json:"generated_at,omitempty"`
	Source      ExportSource        `json:"source"`
	Tables      map[string]RawTable `json:"tables"`
}

// ExportManifestTable records the expected shape of one exported table.
type ExportManifestTable struct {
	Present  bool     `json:"present"`
	Columns  []string `json:"columns"`
	RowCount int      `json:"row_count"`
	SHA256   string   `json:"sha256"`
}

// ExportManifest is written next to the export so the apply step can detect
// truncated files, column drift and count mismatches before touching PostgreSQL.
type ExportManifest struct {
	Format       string                         `json:"format"`
	ExportFormat string                         `json:"export_format"`
	GeneratedAt  string                         `json:"generated_at,omitempty"`
	Source       ExportSource                   `json:"source"`
	Tables       map[string]ExportManifestTable `json:"tables"`
}

// Dataset is a validated export: typed rows plus counts, columns and digests.
type Dataset struct {
	Manifest    *Manifest
	GeneratedAt string
	Source      ExportSource
	Present     map[string]bool
	Columns     map[string][]string
	Counts      map[string]int
	Digests     map[string]string

	BaseStates          []BaseState
	BaseRevisions       []BaseRevision
	PreviewStates       []PreviewState
	PublicationRuntimes []PublicationRuntime
	ProductionReleases  []ProductionRelease
	MemberTerminals     []MemberTerminal
}

// TotalRows is the number of rows across all six tables.
func (d *Dataset) TotalRows() int {
	n := 0
	for _, count := range d.Counts {
		n += count
	}
	return n
}

// BaseState is a row of project_base_state.
type BaseState struct {
	Project            string
	PublicNumber       int64
	WorkspaceContainer string
	CurrentRevision    int64
	CurrentImage       string
	CurrentImageID     string
	RuntimeTemplate    string
	PHPVersion         string
	UpdatedAt          string
	UpdatedBy          string
}

// BaseRevision is a row of project_base_revisions.
type BaseRevision struct {
	Project         string
	Revision        int64
	Image           string
	ImageID         string
	RuntimeTemplate string
	PHPVersion      string
	CreatedAt       string
	CreatedBy       string
}

// PreviewState is a row of project_preview_state.
type PreviewState struct {
	Project             string
	PublicNumber        int64
	Generation          int64
	Container           string
	SourceImage         string
	SourceImageID       string
	StartupJSON         string
	WorkspacePath       string
	Status              string
	GitSyncStatus       string
	GitSyncMessage      string
	GitHead             string
	EnvironmentRevision int64
	EnvironmentDigest   string
	UpdatedAt           string
	UpdatedBy           string
	StackID             string
	StackName           string
	GitBranch           string
}

// PublicationRuntime is a row of publication_runtimes.
type PublicationRuntime struct {
	Project      string
	PublicNumber int64
	DeployNumber int64
	StackID      string
	StackName    string
	Container    string
	Image        string
	ImageID      string
	Status       string
	IsActive     int64
	CreatedAt    time.Time
	UpdatedAt    time.Time
}

// ProductionRelease is a row of stage_production_releases.
type ProductionRelease struct {
	Project           string
	PublicNumber      int64
	PublicationNumber int64
	CandidateNumber   int64
	DeployNumber      int64
	Image             string
	ImageID           string
	Container         string
	Status            string
	IsActive          int64
	CreatedAt         time.Time
	UpdatedAt         time.Time
}

// MemberTerminal is a row of project_member_terminals (sql/0004 columns).
type MemberTerminal struct {
	Project    string
	Username   string
	StackID    string
	Terminal   string
	TargetJSON string
	UpdatedAt  time.Time
}

// legacyTimestampLayouts are accepted legacy text timestamps. The first one is
// what the legacy agent writes with time.strftime("%Y-%m-%dT%H:%M:%S%z").
var legacyTimestampLayouts = []string{
	"2006-01-02T15:04:05-0700",
	time.RFC3339,
}

// parseLegacyTimestamp converts a legacy text timestamp into a time.Time.
// Naive "YYYY-MM-DD HH:MM:SS" strings are accepted as UTC, matching SQLite's
// datetime('now') format.
func parseLegacyTimestamp(s string) (time.Time, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, fmt.Errorf("empty timestamp")
	}
	for _, layout := range legacyTimestampLayouts {
		if ts, err := time.Parse(layout, s); err == nil {
			return ts.UTC(), nil
		}
	}
	if ts, err := time.ParseInLocation("2006-01-02 15:04:05", s, time.UTC); err == nil {
		return ts.UTC(), nil
	}
	return time.Time{}, fmt.Errorf("invalid timestamp %q (want YYYY-MM-DDTHH:MM:SS+ZZZZ)", s)
}

// toInt64 converts JSON/Go numeric values into int64 without accepting floats
// with a fractional part or numeric strings.
func toInt64(raw any) (int64, error) {
	switch v := raw.(type) {
	case json.Number:
		n, err := v.Int64()
		if err != nil {
			return 0, fmt.Errorf("expected integer, got %q", v.String())
		}
		return n, nil
	case int:
		return int64(v), nil
	case int8:
		return int64(v), nil
	case int16:
		return int64(v), nil
	case int32:
		return int64(v), nil
	case int64:
		return v, nil
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) || v != math.Trunc(v) {
			return 0, fmt.Errorf("expected integer, got %v", v)
		}
		if v < math.MinInt64 || v > math.MaxInt64 {
			return 0, fmt.Errorf("integer %v out of range", v)
		}
		return int64(v), nil
	default:
		return 0, fmt.Errorf("expected integer, got %T", raw)
	}
}

func checkIntegerRange(v int64) error {
	if v < math.MinInt32 || v > math.MaxInt32 {
		return fmt.Errorf("value %d outside PostgreSQL integer range", v)
	}
	return nil
}

func canonicalValue(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case int64:
		return strconv.FormatInt(x, 10)
	case int:
		return strconv.Itoa(x)
	case time.Time:
		return x.UTC().Format(time.RFC3339Nano)
	case nil:
		return ""
	default:
		return fmt.Sprint(x)
	}
}

// canonicalRowKey builds an unambiguous key from ordered column values.
func canonicalRowKey(values []any) string {
	var b strings.Builder
	for _, v := range values {
		s := canonicalValue(v)
		b.WriteString(strconv.Itoa(len(s)))
		b.WriteByte(':')
		b.WriteString(s)
		b.WriteByte('|')
	}
	return b.String()
}

func displayKey(cols []string, values []any) string {
	parts := make([]string, len(values))
	for i, v := range values {
		parts[i] = canonicalValue(v)
	}
	return "(" + strings.Join(cols, ", ") + ")=(" + strings.Join(parts, ", ") + ")"
}

// sortNormRows orders normalized rows by source primary key so row digests do
// not depend on the physical export order.
func sortNormRows(spec *Table, rows []normRow) []normRow {
	out := make([]normRow, len(rows))
	copy(out, rows)
	sort.SliceStable(out, func(i, j int) bool {
		a := normRowKey(spec, out[i])
		b := normRowKey(spec, out[j])
		return a < b
	})
	return out
}

func normRowKey(spec *Table, row normRow) string {
	values := make([]any, len(spec.SourcePrimaryKey))
	for i, col := range spec.SourcePrimaryKey {
		values[i] = row[col]
	}
	return canonicalRowKey(values)
}
