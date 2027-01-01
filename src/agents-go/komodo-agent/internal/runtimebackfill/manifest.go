// Package runtimebackfill implements the one-shot backfill of the legacy
// SQLite runtime tables (base/preview/publication/terminals) into
// PostgreSQL schema cloudiff_executor.
//
// It never opens the legacy SQLite file for writing: the only SQLite access
// goes through `sqlite3 -readonly` with PRAGMA query_only=ON. The mapping
// The mapping between the legacy columns and the PostgreSQL 0003+0004 schema
// is declared in manifest.json (embedded below) so validation, export
// manifests and SQL upserts all share one source of truth.
package runtimebackfill

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
)

const (
	// MappingFormat identifies the static column mapping manifest.
	MappingFormat = "cloudiff-runtime-backfill/mapping-v1"
	// Format identifies the JSON export consumed/produced by this package.
	Format = "cloudiff-runtime-backfill/v1"
	// ExportManifestFormat identifies the per-export manifest with counts,
	// columns and row digests.
	ExportManifestFormat = "cloudiff-runtime-backfill/export-manifest-v1"
)

// expectedTables fixes the order used by export, validation and apply.
var expectedTables = []string{
	"project_base_state",
	"project_base_revisions",
	"project_preview_state",
	"publication_runtimes",
	"stage_production_releases",
	"project_member_terminals",
}

//go:embed manifest.json
var mappingManifestJSON []byte

// Manifest is the static mapping between the legacy SQLite tables and the
// cloudiff_executor tables created by sql/0003_project_runtime_state.sql.
type Manifest struct {
	Format       string  `json:"format"`
	SourceSchema string  `json:"source_schema"`
	TargetSchema string  `json:"target_schema"`
	Tables       []Table `json:"tables"`

	byName map[string]*Table
}

// Table describes one legacy table and its PostgreSQL target.
type Table struct {
	Name             string            `json:"name"`
	SourcePrimaryKey []string          `json:"source_primary_key"`
	TargetPrimaryKey []string          `json:"target_primary_key"`
	ConflictColumns  []string          `json:"conflict_columns"`
	UpdateColumns    []string          `json:"update_columns"`
	Columns          []Column          `json:"columns"`
	Defaults         map[string]string `json:"defaults,omitempty"`
	DroppedColumns   []DroppedColumn   `json:"dropped_columns,omitempty"`

	sourceColumns    []string
	allowedSources   map[string]bool
	mappedSources    map[string]bool
	targetColumns    []string
	targetToSource   map[string]string
	requiredSources  map[string]bool
	columnBySource   map[string][]Column
	defaultsByTarget map[string]any
}

// Column maps one legacy column to one target column. The same legacy column
// may feed more than one target column (for example updated_at also fills
// publication_runtimes.created_at).
type Column struct {
	Source   string `json:"source"`
	Target   string `json:"target"`
	Type     string `json:"type"` // text | int | timestamp
	Required bool   `json:"required"`
	Default  any    `json:"default,omitempty"`
	Note     string `json:"note,omitempty"`

	defaultValue any
}

// DroppedColumn is a legacy column intentionally not copied to PostgreSQL.
type DroppedColumn struct {
	Name   string `json:"name"`
	Reason string `json:"reason"`
}

var (
	defaultManifestOnce sync.Once
	defaultManifest     *Manifest
	defaultManifestErr  error
)

// DefaultManifest returns the embedded mapping manifest. The returned value is
// read-only and shared between callers.
func DefaultManifest() *Manifest {
	defaultManifestOnce.Do(func() {
		defaultManifest, defaultManifestErr = LoadMappingManifest(mappingManifestJSON)
	})
	if defaultManifestErr != nil {
		panic("runtimebackfill: embedded manifest is invalid: " + defaultManifestErr.Error())
	}
	return defaultManifest
}

// LoadMappingManifest decodes and validates a mapping manifest.
func LoadMappingManifest(data []byte) (*Manifest, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	dec.DisallowUnknownFields()
	var m Manifest
	if err := dec.Decode(&m); err != nil {
		return nil, fmt.Errorf("decode mapping manifest: %w", err)
	}
	if err := ensureJSONEOF(dec); err != nil {
		return nil, fmt.Errorf("decode mapping manifest: %w", err)
	}
	if err := m.finish(); err != nil {
		return nil, err
	}
	return &m, nil
}

func ensureJSONEOF(dec *json.Decoder) error {
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		if err == nil {
			return fmt.Errorf("unexpected trailing JSON value")
		}
		return err
	}
	return nil
}

func (m *Manifest) finish() error {
	if m.Format != MappingFormat {
		return fmt.Errorf("mapping manifest format = %q, want %q", m.Format, MappingFormat)
	}
	if strings.TrimSpace(m.TargetSchema) == "" {
		return fmt.Errorf("mapping manifest target_schema is empty")
	}
	if len(m.Tables) != len(expectedTables) {
		return fmt.Errorf("mapping manifest has %d tables, want %d", len(m.Tables), len(expectedTables))
	}
	m.byName = make(map[string]*Table, len(m.Tables))
	for i := range m.Tables {
		t := &m.Tables[i]
		if t.Name != expectedTables[i] {
			return fmt.Errorf("mapping manifest table[%d] = %q, want %q", i, t.Name, expectedTables[i])
		}
		if _, dup := m.byName[t.Name]; dup {
			return fmt.Errorf("mapping manifest duplicate table %q", t.Name)
		}
		if err := t.finish(); err != nil {
			return fmt.Errorf("mapping manifest table %s: %w", t.Name, err)
		}
		m.byName[t.Name] = t
	}
	return nil
}

func (t *Table) finish() error {
	if strings.TrimSpace(t.Name) == "" {
		return fmt.Errorf("empty table name")
	}
	if len(t.Columns) == 0 {
		return fmt.Errorf("no column mappings")
	}

	t.sourceColumns = nil
	t.mappedSources = map[string]bool{}
	t.allowedSources = map[string]bool{}
	t.requiredSources = map[string]bool{}
	t.columnBySource = map[string][]Column{}
	t.targetToSource = map[string]string{}
	t.targetColumns = nil
	t.defaultsByTarget = map[string]any{}
	seenTargets := map[string]bool{}
	seenDropped := map[string]bool{}

	for _, d := range t.DroppedColumns {
		if strings.TrimSpace(d.Name) == "" {
			return fmt.Errorf("dropped column with empty name")
		}
		if seenDropped[d.Name] {
			return fmt.Errorf("duplicate dropped column %q", d.Name)
		}
		seenDropped[d.Name] = true
	}

	for i := range t.Columns {
		c := &t.Columns[i]
		if strings.TrimSpace(c.Source) == "" || strings.TrimSpace(c.Target) == "" {
			return fmt.Errorf("column mapping %d has empty source/target", i)
		}
		switch c.Type {
		case "text", "int", "timestamp":
		default:
			return fmt.Errorf("column %s.%s has unknown type %q", c.Source, c.Target, c.Type)
		}
		if seenTargets[c.Target] {
			return fmt.Errorf("duplicate target column %q", c.Target)
		}
		seenTargets[c.Target] = true
		if c.Required {
			if c.Default != nil {
				return fmt.Errorf("required column %s.%s has a default", c.Source, c.Target)
			}
		} else {
			if c.Default == nil {
				return fmt.Errorf("optional column %s.%s has no default", c.Source, c.Target)
			}
			v, err := normalizeDefault(c.Type, c.Default)
			if err != nil {
				return fmt.Errorf("column %s.%s default: %w", c.Source, c.Target, err)
			}
			c.defaultValue = v
		}
		if _, ok := t.mappedSources[c.Source]; !ok {
			t.sourceColumns = append(t.sourceColumns, c.Source)
			t.mappedSources[c.Source] = true
		}
		t.allowedSources[c.Source] = true
		if c.Required {
			t.requiredSources[c.Source] = true
		}
		t.columnBySource[c.Source] = append(t.columnBySource[c.Source], *c)
		t.targetToSource[c.Target] = c.Source
		t.targetColumns = append(t.targetColumns, c.Target)
	}

	// The same legacy column may feed multiple targets; its type/required/
	// default must agree between mappings.
	for src, cols := range t.columnBySource {
		first := cols[0]
		for _, c := range cols[1:] {
			if c.Type != first.Type || c.Required != first.Required {
				return fmt.Errorf("conflicting mappings for source column %q", src)
			}
			if !c.Required {
				a, _ := json.Marshal(c.defaultValue)
				b, _ := json.Marshal(first.defaultValue)
				if !bytes.Equal(a, b) {
					return fmt.Errorf("conflicting defaults for source column %q", src)
				}
			}
		}
	}

	for name := range seenDropped {
		if t.mappedSources[name] {
			return fmt.Errorf("column %q is both mapped and dropped", name)
		}
		if !t.allowedSources[name] {
			t.allowedSources[name] = true
		}
	}

	// Target-only defaults (for columns the legacy table never had).
	defaultNames := make([]string, 0, len(t.Defaults))
	for name := range t.Defaults {
		defaultNames = append(defaultNames, name)
	}
	sort.Strings(defaultNames)
	for _, name := range defaultNames {
		if seenTargets[name] {
			return fmt.Errorf("default for target column %q that is already mapped", name)
		}
		seenTargets[name] = true
		t.targetColumns = append(t.targetColumns, name)
		t.defaultsByTarget[name] = t.Defaults[name]
	}

	if len(t.SourcePrimaryKey) == 0 {
		return fmt.Errorf("empty source_primary_key")
	}
	if err := checkColumnsExist("source primary key", t.SourcePrimaryKey, t.mappedSources); err != nil {
		return err
	}
	if len(t.TargetPrimaryKey) == 0 {
		return fmt.Errorf("empty target_primary_key")
	}
	if err := checkColumnsExist("target primary key", t.TargetPrimaryKey, seenTargets); err != nil {
		return err
	}
	for _, c := range t.TargetPrimaryKey {
		if _, ok := t.targetToSource[c]; !ok {
			return fmt.Errorf("target primary key column %q has no legacy source", c)
		}
	}
	if len(t.ConflictColumns) != len(t.TargetPrimaryKey) {
		return fmt.Errorf("conflict_columns must match target_primary_key")
	}
	for i := range t.TargetPrimaryKey {
		if t.ConflictColumns[i] != t.TargetPrimaryKey[i] {
			return fmt.Errorf("conflict_columns must match target_primary_key in order")
		}
	}

	wantUpdate := map[string]bool{}
	for _, c := range t.targetColumns {
		if !seenIn(t.ConflictColumns, c) {
			wantUpdate[c] = true
		}
	}
	seenUpdate := map[string]bool{}
	for _, c := range t.UpdateColumns {
		if c == "" {
			return fmt.Errorf("empty update column")
		}
		if seenUpdate[c] {
			return fmt.Errorf("duplicate update column %q", c)
		}
		if !seenTargets[c] {
			return fmt.Errorf("update column %q is not a target column", c)
		}
		if seenIn(t.ConflictColumns, c) {
			return fmt.Errorf("update column %q is part of the conflict key", c)
		}
		if !wantUpdate[c] {
			return fmt.Errorf("unexpected update column %q", c)
		}
		seenUpdate[c] = true
	}
	for c := range wantUpdate {
		if !seenUpdate[c] {
			return fmt.Errorf("target column %q is missing from update_columns", c)
		}
	}
	return nil
}

func checkColumnsExist(label string, cols []string, allowed map[string]bool) error {
	seen := map[string]bool{}
	for _, c := range cols {
		if c == "" {
			return fmt.Errorf("%s has empty column", label)
		}
		if seen[c] {
			return fmt.Errorf("%s repeats column %q", label, c)
		}
		if !allowed[c] {
			return fmt.Errorf("%s references unknown column %q", label, c)
		}
		seen[c] = true
	}
	return nil
}

func seenIn(list []string, value string) bool {
	for _, item := range list {
		if item == value {
			return true
		}
	}
	return false
}

func normalizeDefault(typ string, raw any) (any, error) {
	switch typ {
	case "text":
		s, ok := raw.(string)
		if !ok {
			return nil, fmt.Errorf("expected string, got %T", raw)
		}
		return s, nil
	case "int":
		n, err := toInt64(raw)
		if err != nil {
			return nil, err
		}
		return n, nil
	case "timestamp":
		return nil, fmt.Errorf("timestamp columns cannot have a default")
	default:
		return nil, fmt.Errorf("unknown type %q", typ)
	}
}

// Table returns the specification for name.
func (m *Manifest) Table(name string) (*Table, bool) {
	t, ok := m.byName[name]
	return t, ok
}

// SourceColumns returns the unique legacy columns that feed PostgreSQL, in
// manifest order.
func (t *Table) SourceColumns() []string {
	out := make([]string, len(t.sourceColumns))
	copy(out, t.sourceColumns)
	return out
}

// AllowedSourceColumns returns every legacy column accepted in an export:
// mapped columns plus intentionally dropped columns.
func (t *Table) AllowedSourceColumns() []string {
	out := make([]string, 0, len(t.allowedSources))
	for _, c := range t.sourceColumns {
		out = append(out, c)
	}
	for i := range t.DroppedColumns {
		out = append(out, t.DroppedColumns[i].Name)
	}
	return out
}

// TargetColumns returns every PostgreSQL column written by the backfill, in
// mapping order followed by target-only default columns.
func (t *Table) TargetColumns() []string {
	out := make([]string, len(t.targetColumns))
	copy(out, t.targetColumns)
	return out
}

// RequiredSource reports whether name must exist in every exported row.
func (t *Table) RequiredSource(name string) bool { return t.requiredSources[name] }

// IsTimestampSource reports whether name is parsed as a legacy text timestamp
// and written as timestamptz.
func (t *Table) IsTimestampSource(name string) bool {
	for _, c := range t.columnBySource[name] {
		if c.Type == "timestamp" {
			return true
		}
	}
	return false
}

// SourceType returns text, int or timestamp for a mapped source column.
func (t *Table) SourceType(name string) string {
	if cols := t.columnBySource[name]; len(cols) > 0 {
		return cols[0].Type
	}
	return ""
}

// DefaultForSource returns the default used when an optional legacy column is
// absent from a row.
func (t *Table) DefaultForSource(name string) (any, bool) {
	cols := t.columnBySource[name]
	if len(cols) == 0 || cols[0].Required {
		return nil, false
	}
	return cols[0].defaultValue, true
}

// DefaultForTarget returns the literal value for a target-only default column.
func (t *Table) DefaultForTarget(name string) (any, bool) {
	v, ok := t.defaultsByTarget[name]
	return v, ok
}

// SourceForTarget returns the legacy column that feeds a target column.
func (t *Table) SourceForTarget(name string) (string, bool) {
	src, ok := t.targetToSource[name]
	return src, ok
}

// IsTargetOnly reports whether a target column has no legacy source and uses
// a fixed default.
func (t *Table) IsTargetOnly(name string) bool {
	_, ok := t.defaultsByTarget[name]
	return ok
}
