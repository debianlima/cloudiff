package runtimebackfill

import (
	"os"
	"regexp"
	"sort"
	"strings"
	"testing"
)

func TestDefaultManifestShape(t *testing.T) {
	m := DefaultManifest()
	if m.Format != MappingFormat {
		t.Fatalf("format = %q", m.Format)
	}
	if len(m.Tables) != len(expectedTables) {
		t.Fatalf("tables = %d, want %d", len(m.Tables), len(expectedTables))
	}
	for i, want := range expectedTables {
		if m.Tables[i].Name != want {
			t.Fatalf("table[%d] = %q, want %q", i, m.Tables[i].Name, want)
		}
		if _, ok := m.Table(want); !ok {
			t.Fatalf("Table(%q) not found", want)
		}
	}
}

func TestMappingManifestRejectsBadInput(t *testing.T) {
	if _, err := LoadMappingManifest([]byte(`{"format":"wrong"}`)); err == nil {
		t.Fatal("expected an error for a wrong format")
	}
	bad := strings.Replace(string(mappingManifestJSON), `"type": "text", "required": true`,
		`"type": "blob", "required": true`, 1)
	if _, err := LoadMappingManifest([]byte(bad)); err == nil {
		t.Fatal("expected an error for an unknown column type")
	}
}

func TestManifestMatchesTargetSchema0003(t *testing.T) {
	target := parseCreateTableColumns(t, "../../sql/0003_project_runtime_state.sql",
		`(?is)create table if not exists\s+cloudiff_executor\.([a-z_]+)\s*\((.*?)\n\);`)
	// sql/0004 adds the terminal descriptor columns to project_member_terminals.
	alterData, err := os.ReadFile("../../sql/0004_project_member_terminals.sql")
	if err != nil {
		t.Fatalf("read 0004: %v", err)
	}
	alterRE := regexp.MustCompile(`(?i)add column if not exists\s+([a-z_]+)`)
	for _, match := range alterRE.FindAllStringSubmatch(string(alterData), -1) {
		target["project_member_terminals"] = append(target["project_member_terminals"], match[1])
	}
	m := DefaultManifest()
	if len(target) != len(m.Tables) {
		t.Fatalf("0003 has %d tables, manifest has %d", len(target), len(m.Tables))
	}
	for i := range m.Tables {
		spec := &m.Tables[i]
		want, ok := target[spec.Name]
		if !ok {
			t.Fatalf("0003 does not define table %s", spec.Name)
		}
		if got := sortedCopy(spec.TargetColumns()); !equalStringSlices(got, sortedCopy(want)) {
			t.Errorf("%s target columns = %v, 0003+0004 columns = %v", spec.Name, got, sortedCopy(want))
		}
	}
}

func TestManifestMatchesLegacySchemaFixture(t *testing.T) {
	legacy := parseCreateTableColumns(t, "testdata/legacy_schema.sql",
		`(?is)create table if not exists\s+([a-z_]+)\s*\((.*?)\n\);`)
	m := DefaultManifest()
	if len(legacy) != len(m.Tables) {
		t.Fatalf("legacy fixture has %d tables, manifest has %d", len(legacy), len(m.Tables))
	}
	for i := range m.Tables {
		spec := &m.Tables[i]
		fixtureCols, ok := legacy[spec.Name]
		if !ok {
			t.Fatalf("legacy fixture does not define table %s", spec.Name)
		}
		allowed := spec.AllowedSourceColumns()
		if !equalStringSlices(sortedCopy(allowed), sortedCopy(fixtureCols)) {
			t.Errorf("%s allowed source columns = %v, legacy fixture columns = %v",
				spec.Name, sortedCopy(allowed), sortedCopy(fixtureCols))
		}
	}
}

func TestUpsertSQLMatchesManifest(t *testing.T) {
	m := DefaultManifest()
	if len(upsertStatements) != len(m.Tables) {
		t.Fatalf("upsert statements = %d, manifest tables = %d", len(upsertStatements), len(m.Tables))
	}
	reInsert := regexp.MustCompile(`(?is)insert into cloudiff_executor\.([a-z_]+)\s*\(([^)]*)\)`)
	reConflict := regexp.MustCompile(`(?is)on conflict\s*\(([^)]*)\)\s*do update set`)
	reUpdate := regexp.MustCompile(`(?i)([a-z_]+)=excluded\.`)
	reParam := regexp.MustCompile(`\$(\d+)`)

	for i := range m.Tables {
		spec := &m.Tables[i]
		query, ok := upsertStatements[spec.Name]
		if !ok {
			t.Fatalf("no upsert statement for %s", spec.Name)
		}
		ins := reInsert.FindStringSubmatch(query)
		if ins == nil {
			t.Fatalf("%s: insert header not found", spec.Name)
		}
		if ins[1] != spec.Name {
			t.Errorf("%s: insert targets %s", spec.Name, ins[1])
		}
		insertCols := splitColumns(ins[2])
		if !equalStringSlices(sortedCopy(insertCols), sortedCopy(spec.TargetColumns())) {
			t.Errorf("%s: insert columns = %v, manifest targets = %v", spec.Name, insertCols, spec.TargetColumns())
		}
		conf := reConflict.FindStringSubmatch(query)
		if conf == nil {
			t.Fatalf("%s: on conflict ... do update set not found", spec.Name)
		}
		if got := splitColumns(conf[1]); !equalStringSlices(got, spec.ConflictColumns) {
			t.Errorf("%s: conflict columns = %v, manifest = %v", spec.Name, got, spec.ConflictColumns)
		}
		var updateCols []string
		for _, match := range reUpdate.FindAllStringSubmatch(query, -1) {
			updateCols = append(updateCols, match[1])
		}
		if !equalStringSlices(sortedCopy(updateCols), sortedCopy(spec.UpdateColumns)) {
			t.Errorf("%s: update columns = %v, manifest = %v", spec.Name, updateCols, spec.UpdateColumns)
		}
		params := map[int]bool{}
		max := 0
		for _, match := range reParam.FindAllStringSubmatch(query, -1) {
			n := 0
			for _, ch := range match[1] {
				n = n*10 + int(ch-'0')
			}
			params[n] = true
			if n > max {
				max = n
			}
		}
		if max != len(insertCols) || len(params) != len(insertCols) {
			t.Errorf("%s: placeholder set max=%d count=%d, insert columns=%d", spec.Name, max, len(params), len(insertCols))
		}
	}
}

func parseCreateTableColumns(t *testing.T, path, pattern string) map[string][]string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	re := regexp.MustCompile(pattern)
	out := map[string][]string{}
	for _, match := range re.FindAllStringSubmatch(string(data), -1) {
		name, body := match[1], match[2]
		for _, line := range strings.Split(body, "\n") {
			line = strings.TrimSpace(line)
			if line == "" || strings.HasPrefix(line, "--") {
				continue
			}
			lower := strings.ToLower(line)
			if strings.HasPrefix(lower, "primary key") || strings.HasPrefix(lower, "constraint") ||
				strings.HasPrefix(lower, "create ") || lower == "commit;" || lower == "commit" {
				continue
			}
			fields := strings.Fields(line)
			if len(fields) == 0 {
				continue
			}
			col := strings.Trim(fields[0], `",`)
			if col == "" {
				continue
			}
			out[name] = append(out[name], col)
		}
	}
	return out
}

func splitColumns(s string) []string {
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

func sortedCopy(in []string) []string {
	out := append([]string{}, in...)
	sort.Strings(out)
	return out
}

func equalStringSlices(a, b []string) bool {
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
