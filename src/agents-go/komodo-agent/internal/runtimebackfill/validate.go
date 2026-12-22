package runtimebackfill

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"
)

// ValidationError carries every validation problem found in an export.
type ValidationError struct {
	Problems []string
}

func (e *ValidationError) Error() string {
	return "validation failed: " + strings.Join(e.Problems, "; ")
}

const maxReportedProblems = 200

type problemList struct {
	items []string
}

func (p *problemList) addf(format string, args ...any) {
	if len(p.items) >= maxReportedProblems {
		return
	}
	p.items = append(p.items, fmt.Sprintf(format, args...))
}

func (p *problemList) err() error {
	if len(p.items) == 0 {
		return nil
	}
	items := p.items
	if len(items) == maxReportedProblems {
		items = append(append([]string{}, items...), "additional problems omitted after 200 entries")
	}
	return &ValidationError{Problems: items}
}

type normRow map[string]any

// ReadExportFile decodes the versioned JSON export without touching SQLite.
func ReadExportFile(path string) (*RawExport, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read export: %w", err)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	dec.DisallowUnknownFields()
	var raw RawExport
	if err := dec.Decode(&raw); err != nil {
		return nil, fmt.Errorf("decode export: %w", err)
	}
	if err := ensureJSONEOF(dec); err != nil {
		return nil, fmt.Errorf("decode export: %w", err)
	}
	return &raw, nil
}

// BuildDataset validates a raw export against the mapping manifest and returns
// typed rows, per-table counts and row digests. No PostgreSQL connection is
// used here, so it is also the dry-run path.
func BuildDataset(m *Manifest, raw *RawExport) (*Dataset, error) {
	if m == nil {
		m = DefaultManifest()
	}
	if raw == nil {
		return nil, fmt.Errorf("nil export")
	}
	probs := &problemList{}
	if raw.Format != Format {
		probs.addf("export format = %q, want %q", raw.Format, Format)
	}
	if raw.Source.Kind == "sqlite" && !raw.Source.ReadOnly {
		probs.addf("export source kind=sqlite must declare read_only=true")
	}
	if raw.Tables == nil {
		probs.addf("export has no tables object")
	}
	for name := range raw.Tables {
		if _, ok := m.Table(name); !ok {
			probs.addf("unknown table %q in export", name)
		}
	}

	ds := &Dataset{
		Manifest:    m,
		GeneratedAt: raw.GeneratedAt,
		Source:      raw.Source,
		Present:     map[string]bool{},
		Columns:     map[string][]string{},
		Counts:      map[string]int{},
		Digests:     map[string]string{},
	}

	for i := range m.Tables {
		spec := &m.Tables[i]
		rt, ok := raw.Tables[spec.Name]
		if !ok {
			probs.addf("missing table %q in export", spec.Name)
			ds.Present[spec.Name] = false
			ds.Columns[spec.Name] = []string{}
			ds.Counts[spec.Name] = 0
			ds.Digests[spec.Name] = tableDigest(spec, nil)
			continue
		}
		res := validateTable(spec, rt)
		for _, p := range res.problems {
			probs.addf("%s", p)
		}
		ds.Present[spec.Name] = res.present
		ds.Columns[spec.Name] = res.columns
		ds.Counts[spec.Name] = res.count
		ds.Digests[spec.Name] = res.digest
		if len(res.problems) == 0 {
			appendTypedRows(ds, spec, res.rows)
		}
	}

	if err := probs.err(); err != nil {
		return nil, err
	}
	return ds, nil
}

type tableValidation struct {
	present  bool
	columns  []string
	count    int
	digest   string
	rows     []normRow
	problems []string
}

func validateTable(spec *Table, rt RawTable) tableValidation {
	res := tableValidation{present: rt.Present, count: len(rt.Rows), columns: []string{}}
	var probs []string
	add := func(format string, args ...any) {
		if len(probs) < maxReportedProblems {
			probs = append(probs, fmt.Sprintf(format, args...))
		}
	}

	if !rt.Present {
		if rt.RowCount != 0 || len(rt.Rows) != 0 || len(rt.Columns) != 0 {
			add("%s: present=false but carries columns/rows (row_count=%d, rows=%d, columns=%d)",
				spec.Name, rt.RowCount, len(rt.Rows), len(rt.Columns))
		}
		res.digest = tableDigest(spec, nil)
		res.problems = probs
		return res
	}

	if rt.RowCount < 0 {
		add("%s: row_count=%d is negative", spec.Name, rt.RowCount)
	}
	if rt.RowCount != len(rt.Rows) {
		add("%s: row_count=%d does not match rows=%d", spec.Name, rt.RowCount, len(rt.Rows))
	}

	declared := map[string]bool{}
	res.columns = append([]string{}, rt.Columns...)
	for _, col := range rt.Columns {
		if col == "" {
			add("%s: empty column name in columns", spec.Name)
			continue
		}
		if declared[col] {
			add("%s: duplicate column %q in columns", spec.Name, col)
			continue
		}
		declared[col] = true
		if !spec.allowedSources[col] {
			add("%s: unknown column %q in columns", spec.Name, col)
		}
	}
	for _, src := range spec.SourceColumns() {
		if spec.RequiredSource(src) && !declared[src] {
			add("%s: required column %q missing from columns", spec.Name, src)
		}
	}

	normRows := make([]normRow, 0, len(rt.Rows))
	for idx, rawRow := range rt.Rows {
		if rawRow == nil {
			add("%s row %d: row is null", spec.Name, idx)
			continue
		}
		rowProblems := 0
		for key := range rawRow {
			if !spec.allowedSources[key] {
				add("%s row %d: unknown column %q", spec.Name, idx, key)
				rowProblems++
				continue
			}
			if !declared[key] {
				add("%s row %d: column %q is not declared in table columns", spec.Name, idx, key)
				rowProblems++
			}
		}

		norm := make(normRow, len(spec.SourceColumns()))
		for _, src := range spec.SourceColumns() {
			value, ok := rawRow[src]
			if !ok {
				def, hasDefault := spec.DefaultForSource(src)
				if !hasDefault {
					add("%s row %d: missing required column %q", spec.Name, idx, src)
					rowProblems++
					continue
				}
				norm[src] = def
				continue
			}
			if value == nil {
				add("%s row %d column %q: null value (legacy columns are NOT NULL)", spec.Name, idx, src)
				rowProblems++
				continue
			}
			normalized, err := normalizeValue(spec, src, value)
			if err != nil {
				add("%s row %d column %q: %v", spec.Name, idx, src, err)
				rowProblems++
				continue
			}
			norm[src] = normalized
		}
		// Dropped legacy columns are accepted (they are declared) and ignored.
		if rowProblems == 0 {
			normRows = append(normRows, norm)
		}
	}

	if len(probs) == 0 {
		checkDuplicateKeys(spec, normRows, add)
	}

	res.rows = normRows
	res.digest = tableDigest(spec, normRows)
	res.problems = probs
	return res
}

func checkDuplicateKeys(spec *Table, rows []normRow, add func(string, ...any)) {
	check := func(cols []string, label string, fromSource bool) {
		seen := map[string]int{}
		for idx, row := range rows {
			values := make([]any, len(cols))
			for i, col := range cols {
				src := col
				if !fromSource {
					mapped, ok := spec.SourceForTarget(col)
					if !ok {
						add("%s: manifest target key column %q has no legacy source", spec.Name, col)
						return
					}
					src = mapped
				}
				values[i] = row[src]
			}
			key := canonicalRowKey(values)
			if first, dup := seen[key]; dup {
				add("%s: duplicate %s %s at rows %d and %d", spec.Name, label, displayKey(cols, values), first, idx)
				continue
			}
			seen[key] = idx
		}
	}
	check(spec.SourcePrimaryKey, "source primary key", true)
	if !sameStringSlice(spec.SourcePrimaryKey, spec.TargetPrimaryKey) {
		check(spec.TargetPrimaryKey, "target primary key (target PK is narrower; resolve before importing)", false)
	}
}

func sameStringSlice(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func normalizeValue(spec *Table, col string, raw any) (any, error) {
	switch spec.SourceType(col) {
	case "text":
		s, ok := raw.(string)
		if !ok {
			return nil, fmt.Errorf("expected text, got %s", jsonTypeName(raw))
		}
		return s, nil
	case "int":
		n, err := toInt64(raw)
		if err != nil {
			return nil, err
		}
		if err := checkIntegerRange(n); err != nil {
			return nil, err
		}
		return n, nil
	case "timestamp":
		s, ok := raw.(string)
		if !ok {
			return nil, fmt.Errorf("expected timestamp string, got %s", jsonTypeName(raw))
		}
		ts, err := parseLegacyTimestamp(s)
		if err != nil {
			return nil, err
		}
		return ts, nil
	default:
		return nil, fmt.Errorf("unknown column type %q", spec.SourceType(col))
	}
}

func jsonTypeName(raw any) string {
	switch raw.(type) {
	case nil:
		return "null"
	case string:
		return "string"
	case bool:
		return "boolean"
	case json.Number, float64, int, int64:
		return "number"
	case []any:
		return "array"
	case map[string]any:
		return "object"
	default:
		return fmt.Sprintf("%T", raw)
	}
}

// tableDigest hashes normalized rows ordered by source primary key. It covers
// every mapped legacy column (including defaults applied for missing optional
// columns) and is stable across export/import.
func tableDigest(spec *Table, rows []normRow) string {
	h := sha256.New()
	sorted := sortNormRows(spec, rows)
	cols := spec.SourceColumns()
	for _, row := range sorted {
		for _, col := range cols {
			value := canonicalValue(row[col])
			fmt.Fprintf(h, "%s=%d:%s\n", col, len(value), value)
		}
		h.Write([]byte{0x1e})
	}
	return hex.EncodeToString(h.Sum(nil))
}

func appendTypedRows(ds *Dataset, spec *Table, rows []normRow) {
	switch spec.Name {
	case "project_base_state":
		for _, r := range rows {
			ds.BaseStates = append(ds.BaseStates, BaseState{
				Project:            textValue(r, "project"),
				PublicNumber:       intValue(r, "public_number"),
				WorkspaceContainer: textValue(r, "workspace_container"),
				CurrentRevision:    intValue(r, "current_revision"),
				CurrentImage:       textValue(r, "current_image"),
				CurrentImageID:     textValue(r, "current_image_id"),
				RuntimeTemplate:    textValue(r, "runtime_template"),
				PHPVersion:         textValue(r, "php_version"),
				UpdatedAt:          textValue(r, "updated_at"),
				UpdatedBy:          textValue(r, "updated_by"),
			})
		}
	case "project_base_revisions":
		for _, r := range rows {
			ds.BaseRevisions = append(ds.BaseRevisions, BaseRevision{
				Project:         textValue(r, "project"),
				Revision:        intValue(r, "revision"),
				Image:           textValue(r, "image"),
				ImageID:         textValue(r, "image_id"),
				RuntimeTemplate: textValue(r, "runtime_template"),
				PHPVersion:      textValue(r, "php_version"),
				CreatedAt:       textValue(r, "created_at"),
				CreatedBy:       textValue(r, "created_by"),
			})
		}
	case "project_preview_state":
		for _, r := range rows {
			ds.PreviewStates = append(ds.PreviewStates, PreviewState{
				Project:             textValue(r, "project"),
				PublicNumber:        intValue(r, "public_number"),
				Generation:          intValue(r, "generation"),
				Container:           textValue(r, "container"),
				SourceImage:         textValue(r, "source_image"),
				SourceImageID:       textValue(r, "source_image_id"),
				StartupJSON:         textValue(r, "startup_json"),
				WorkspacePath:       textValue(r, "workspace_path"),
				Status:              textValue(r, "status"),
				GitSyncStatus:       textValue(r, "git_sync_status"),
				GitSyncMessage:      textValue(r, "git_sync_message"),
				GitHead:             textValue(r, "git_head"),
				EnvironmentRevision: intValue(r, "environment_revision"),
				EnvironmentDigest:   textValue(r, "environment_digest"),
				UpdatedAt:           textValue(r, "updated_at"),
				UpdatedBy:           textValue(r, "updated_by"),
				StackID:             textValue(r, "stack_id"),
				StackName:           textValue(r, "stack_name"),
				GitBranch:           textValue(r, "git_branch"),
			})
		}
	case "publication_runtimes":
		for _, r := range rows {
			ds.PublicationRuntimes = append(ds.PublicationRuntimes, PublicationRuntime{
				Project:      textValue(r, "project"),
				PublicNumber: intValue(r, "public_number"),
				DeployNumber: intValue(r, "deploy_number"),
				StackID:      textValue(r, "stack_id"),
				StackName:    textValue(r, "stack_name"),
				Container:    textValue(r, "container"),
				Image:        targetText(spec, r, "image"),
				ImageID:      targetText(spec, r, "image_id"),
				Status:       textValue(r, "status"),
				IsActive:     intValue(r, "is_active"),
				CreatedAt:    targetTime(spec, r, "created_at"),
				UpdatedAt:    targetTime(spec, r, "updated_at"),
			})
		}
	case "stage_production_releases":
		for _, r := range rows {
			ds.ProductionReleases = append(ds.ProductionReleases, ProductionRelease{
				Project:           textValue(r, "project"),
				PublicNumber:      intValue(r, "public_number"),
				PublicationNumber: intValue(r, "publication_number"),
				CandidateNumber:   intValue(r, "candidate_number"),
				DeployNumber:      intValue(r, "deploy_number"),
				Image:             textValue(r, "image"),
				ImageID:           textValue(r, "image_id"),
				Container:         textValue(r, "container"),
				Status:            textValue(r, "status"),
				IsActive:          intValue(r, "is_active"),
				CreatedAt:         targetTime(spec, r, "created_at"),
				UpdatedAt:         targetTime(spec, r, "updated_at"),
			})
		}
	case "project_member_terminals":
		for _, r := range rows {
			ds.MemberTerminals = append(ds.MemberTerminals, MemberTerminal{
				Project:    textValue(r, "project"),
				Username:   textValue(r, "username"),
				StackID:    textValue(r, "stack_id"),
				Terminal:   textValue(r, "terminal"),
				TargetJSON: textValue(r, "target_json"),
				UpdatedAt:  targetTime(spec, r, "updated_at"),
			})
		}
	}
}

func textValue(r normRow, col string) string {
	s, _ := r[col].(string)
	return s
}

func intValue(r normRow, col string) int64 {
	n, _ := r[col].(int64)
	return n
}

func timeValue(r normRow, col string) time.Time {
	t, _ := r[col].(time.Time)
	return t
}

func targetValue(spec *Table, r normRow, target string) any {
	if src, ok := spec.SourceForTarget(target); ok {
		return r[src]
	}
	if v, ok := spec.DefaultForTarget(target); ok {
		return v
	}
	return nil
}

func targetText(spec *Table, r normRow, target string) string {
	s, _ := targetValue(spec, r, target).(string)
	return s
}

func targetTime(spec *Table, r normRow, target string) time.Time {
	t, _ := targetValue(spec, r, target).(time.Time)
	return t
}
