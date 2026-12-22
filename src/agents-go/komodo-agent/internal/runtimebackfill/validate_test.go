package runtimebackfill

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var validCounts = map[string]int{
	"project_base_state":        2,
	"project_base_revisions":    3,
	"project_preview_state":     2,
	"publication_runtimes":      3,
	"stage_production_releases": 2,
	"project_member_terminals":  2,
}

func loadValidRawAndDataset(t *testing.T) (*RawExport, *Dataset) {
	t.Helper()
	raw, err := ReadExportFile("testdata/export_valid.json")
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	ds, err := LoadExport("testdata/export_valid.json", "testdata/export_valid.manifest.json", nil)
	if err != nil {
		t.Fatalf("load fixture: %v", err)
	}
	return raw, ds
}

func cloneRaw(t *testing.T, raw *RawExport) *RawExport {
	t.Helper()
	data, err := json.Marshal(raw)
	if err != nil {
		t.Fatalf("marshal raw: %v", err)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var out RawExport
	if err := dec.Decode(&out); err != nil {
		t.Fatalf("decode raw clone: %v", err)
	}
	return &out
}

func copyRow(row map[string]any) map[string]any {
	out := make(map[string]any, len(row))
	for k, v := range row {
		out[k] = v
	}
	return out
}

func requireValidationError(t *testing.T, raw *RawExport, wants ...string) *ValidationError {
	t.Helper()
	_, err := BuildDataset(nil, raw)
	if err == nil {
		t.Fatalf("expected validation error, got nil")
	}
	var ve *ValidationError
	if !errors.As(err, &ve) {
		t.Fatalf("error type = %T (%v), want *ValidationError", err, err)
	}
	msg := err.Error()
	for _, want := range wants {
		if !strings.Contains(msg, want) {
			t.Errorf("error %q does not contain %q", msg, want)
		}
	}
	return ve
}

func TestLoadValidExportFixture(t *testing.T) {
	raw, ds := loadValidRawAndDataset(t)
	if raw.Source.Kind != "sqlite" || !raw.Source.ReadOnly {
		t.Fatalf("source = %+v", raw.Source)
	}
	if ds.TotalRows() != 14 {
		t.Fatalf("total rows = %d, want 14", ds.TotalRows())
	}
	for name, want := range validCounts {
		if ds.Counts[name] != want {
			t.Errorf("%s count = %d, want %d", name, ds.Counts[name], want)
		}
		if !ds.Present[name] {
			t.Errorf("%s present = false", name)
		}
		if len(ds.Digests[name]) != 64 {
			t.Errorf("%s digest = %q", name, ds.Digests[name])
		}
	}
	for name, cols := range ds.Columns {
		if len(cols) == 0 {
			t.Errorf("%s has empty columns", name)
		}
	}
	if !containsString(ds.Columns["publication_runtimes"], "commit_sha") {
		t.Errorf("publication_runtimes columns = %v, want dropped commit_sha preserved in export", ds.Columns["publication_runtimes"])
	}
	if len(ds.BaseStates) != 2 || len(ds.BaseRevisions) != 3 || len(ds.PreviewStates) != 2 ||
		len(ds.PublicationRuntimes) != 3 || len(ds.ProductionReleases) != 2 || len(ds.MemberTerminals) != 2 {
		t.Fatalf("typed row counts mismatch: %d %d %d %d %d %d",
			len(ds.BaseStates), len(ds.BaseRevisions), len(ds.PreviewStates),
			len(ds.PublicationRuntimes), len(ds.ProductionReleases), len(ds.MemberTerminals))
	}

	demo := ds.BaseStates[0]
	if demo.Project != "demo" || demo.PublicNumber != 1001 || demo.CurrentRevision != 2 ||
		demo.RuntimeTemplate != "node22" || demo.PHPVersion != "8.3" || demo.UpdatedBy != "portal" {
		t.Errorf("demo base state = %+v", demo)
	}
	rev := ds.BaseRevisions[1]
	if rev.Project != "demo" || rev.Revision != 2 || rev.ImageID != "sha256:aaa" || rev.CreatedBy != "portal" {
		t.Errorf("demo revision = %+v", rev)
	}
	pv := ds.PreviewStates[0]
	if pv.Project != "demo" || pv.StackID != "stack-preview-1" || pv.StackName != "cloudif-p1001-w1-preview" ||
		pv.GitBranch != "feature/demo" || pv.EnvironmentRevision != 4 || pv.GitSyncStatus != "ok" {
		t.Errorf("demo preview = %+v", pv)
	}
	if !strings.Contains(pv.StartupJSON, `"entrypoint"`) {
		t.Errorf("demo startup_json = %q", pv.StartupJSON)
	}
	pr := ds.PublicationRuntimes[0]
	wantTS := time.Date(2026, 12, 13, 15, 0, 0, 0, time.UTC) // 12:00-0300
	if pr.Project != "demo" || pr.DeployNumber != 7 || pr.IsActive != 1 || !pr.UpdatedAt.Equal(wantTS) || !pr.CreatedAt.Equal(wantTS) {
		t.Errorf("demo publication runtime = %+v", pr)
	}
	if pr.Image != "" || pr.ImageID != "" {
		t.Errorf("publication target-only defaults not applied: %+v", pr)
	}
	rel := ds.ProductionReleases[0]
	if rel.PublicationNumber != 3 || rel.CandidateNumber != 7 || rel.DeployNumber != 7 || rel.Status != "ready" || rel.IsActive != 1 {
		t.Errorf("demo production release = %+v", rel)
	}
	if !rel.CreatedAt.Equal(time.Date(2026, 12, 13, 15, 5, 0, 0, time.UTC)) {
		t.Errorf("release created_at = %v", rel.CreatedAt)
	}
	term := ds.MemberTerminals[0]
	if term.Project != "demo" || term.Username != "alice" || term.StackID != "stack-w1" ||
		term.Terminal != "t-1" || !strings.Contains(term.TargetJSON, `"stack":"stack-w1"`) ||
		!term.UpdatedAt.Equal(time.Date(2026, 12, 13, 15, 15, 0, 0, time.UTC)) {
		t.Errorf("demo member terminal = %+v", term)
	}
	bob := ds.MemberTerminals[1]
	if bob.Terminal != "t-2" || !strings.Contains(bob.TargetJSON, `"stack":"stack-w2"`) ||
		!bob.UpdatedAt.Equal(time.Date(2026, 12, 13, 12, 20, 0, 0, time.UTC)) {
		t.Errorf("bob terminal = %+v", bob)
	}
}

func TestLegacyMinimalDefaultsAndAbsentTable(t *testing.T) {
	ds, err := LoadExport("testdata/export_legacy_minimal.json", "", nil)
	if err != nil {
		t.Fatalf("load minimal fixture: %v", err)
	}
	wantCounts := map[string]int{
		"project_base_state":        1,
		"project_base_revisions":    1,
		"project_preview_state":     1,
		"publication_runtimes":      0,
		"stage_production_releases": 1,
		"project_member_terminals":  1,
	}
	for name, want := range wantCounts {
		if ds.Counts[name] != want {
			t.Errorf("%s count = %d, want %d", name, ds.Counts[name], want)
		}
	}
	if ds.Present["publication_runtimes"] {
		t.Error("publication_runtimes present = true, want false")
	}
	if ds.TotalRows() != 5 {
		t.Fatalf("total rows = %d, want 5", ds.TotalRows())
	}

	base := ds.BaseStates[0]
	if base.Project != "legacy" || base.CurrentRevision != 0 || base.CurrentImage != "" ||
		base.RuntimeTemplate != "" || base.PHPVersion != "" || base.UpdatedBy != "" {
		t.Errorf("base defaults = %+v", base)
	}
	rev := ds.BaseRevisions[0]
	if rev.RuntimeTemplate != "" || rev.PHPVersion != "" || rev.CreatedBy != "" {
		t.Errorf("revision defaults = %+v", rev)
	}
	pv := ds.PreviewStates[0]
	if pv.Generation != 1 || pv.StartupJSON != "{}" || pv.GitSyncStatus != "unknown" ||
		pv.Container != "" || pv.EnvironmentRevision != 0 || pv.StackID != "" ||
		pv.StackName != "" || pv.GitBranch != "" || pv.UpdatedBy != "" {
		t.Errorf("preview defaults = %+v", pv)
	}
	rel := ds.ProductionReleases[0]
	if rel.Status != "" || rel.IsActive != 0 {
		t.Errorf("release defaults = %+v", rel)
	}
	term := ds.MemberTerminals[0]
	if term.Username != "carol" || term.StackID != "stack-legacy" || term.Terminal != "" || term.TargetJSON != "{}" {
		t.Errorf("terminal = %+v", term)
	}
}

func TestValidationRejectsUnknownAndMissingTables(t *testing.T) {
	_, ds := loadValidRawAndDataset(t)
	_ = ds

	raw, err := ReadExportFile("testdata/export_valid.json")
	if err != nil {
		t.Fatal(err)
	}
	raw.Tables["bogus"] = RawTable{Present: true, Columns: []string{}, RowCount: 0, Rows: []map[string]any{}}
	requireValidationError(t, raw, `unknown table "bogus"`)

	raw2, err := ReadExportFile("testdata/export_valid.json")
	if err != nil {
		t.Fatal(err)
	}
	delete(raw2.Tables, "project_base_state")
	requireValidationError(t, raw2, `missing table "project_base_state"`)
}

func TestValidationRejectsDuplicateSourceKey(t *testing.T) {
	raw, err := ReadExportFile("testdata/export_valid.json")
	if err != nil {
		t.Fatal(err)
	}
	rt := raw.Tables["publication_runtimes"]
	dup := copyRow(rt.Rows[0])
	dup["public_number"] = json.Number("999")
	rt.Rows = append(rt.Rows, dup)
	rt.RowCount = len(rt.Rows)
	raw.Tables["publication_runtimes"] = rt

	requireValidationError(t, raw,
		"publication_runtimes: duplicate source primary key",
		"(project, deploy_number)=(demo, 7)",
		"rows 0 and 3",
	)
}

func TestValidationRejectsDuplicateTargetKey(t *testing.T) {
	raw, err := ReadExportFile("testdata/export_valid.json")
	if err != nil {
		t.Fatal(err)
	}
	rt := raw.Tables["project_member_terminals"]
	dup := copyRow(rt.Rows[0])
	dup["terminal"] = "t-9"
	rt.Rows = append(rt.Rows, dup)
	rt.RowCount = len(rt.Rows)
	raw.Tables["project_member_terminals"] = rt

	requireValidationError(t, raw,
		"project_member_terminals: duplicate source primary key",
		"(project, username, stack_id)=(demo, alice, stack-w1)",
	)
}

func TestValidationRejectsColumnProblems(t *testing.T) {
	t.Run("missing required value", func(t *testing.T) {
		raw, _ := ReadExportFile("testdata/export_valid.json")
		rt := raw.Tables["project_base_state"]
		delete(rt.Rows[0], "workspace_container")
		raw.Tables["project_base_state"] = rt
		requireValidationError(t, raw, `project_base_state row 0: missing required column "workspace_container"`)
	})
	t.Run("unknown row column", func(t *testing.T) {
		raw, _ := ReadExportFile("testdata/export_valid.json")
		rt := raw.Tables["project_base_state"]
		rt.Rows[0]["bogus"] = "x"
		raw.Tables["project_base_state"] = rt
		requireValidationError(t, raw, `project_base_state row 0: unknown column "bogus"`)
	})
	t.Run("row column not declared", func(t *testing.T) {
		raw, _ := ReadExportFile("testdata/export_valid.json")
		rt := raw.Tables["project_base_state"]
		rt.Columns = removeString(rt.Columns, "current_image")
		raw.Tables["project_base_state"] = rt
		requireValidationError(t, raw, `column "current_image" is not declared in table columns`)
	})
	t.Run("required column missing from columns", func(t *testing.T) {
		raw, _ := ReadExportFile("testdata/export_valid.json")
		rt := raw.Tables["project_base_state"]
		rt.Columns = removeString(rt.Columns, "updated_at")
		raw.Tables["project_base_state"] = rt
		requireValidationError(t, raw, `required column "updated_at" missing from columns`)
	})
	t.Run("unknown declared column", func(t *testing.T) {
		raw, _ := ReadExportFile("testdata/export_valid.json")
		rt := raw.Tables["project_base_state"]
		rt.Columns = append(rt.Columns, "legacy_marker")
		raw.Tables["project_base_state"] = rt
		requireValidationError(t, raw, `unknown column "legacy_marker" in columns`)
	})
	t.Run("duplicate declared column", func(t *testing.T) {
		raw, _ := ReadExportFile("testdata/export_valid.json")
		rt := raw.Tables["project_base_state"]
		rt.Columns = append(rt.Columns, "project")
		raw.Tables["project_base_state"] = rt
		requireValidationError(t, raw, `project_base_state: duplicate column "project" in columns`)
	})
	t.Run("row count mismatch", func(t *testing.T) {
		raw, _ := ReadExportFile("testdata/export_valid.json")
		rt := raw.Tables["project_base_state"]
		rt.RowCount = 3
		raw.Tables["project_base_state"] = rt
		requireValidationError(t, raw, "project_base_state: row_count=3 does not match rows=2")
	})
	t.Run("present false with rows", func(t *testing.T) {
		raw, _ := ReadExportFile("testdata/export_legacy_minimal.json")
		rt := raw.Tables["publication_runtimes"]
		rt.Rows = []map[string]any{{"project": "x", "public_number": json.Number("1"), "deploy_number": json.Number("1"), "updated_at": "2026-12-01T01:02:03-0300"}}
		rt.RowCount = 1
		raw.Tables["publication_runtimes"] = rt
		requireValidationError(t, raw, "publication_runtimes: present=false but carries columns/rows")
	})
}

func TestValidationRejectsBadValues(t *testing.T) {
	raw, _ := ReadExportFile("testdata/export_valid.json")
	base := raw.Tables["project_base_state"]
	base.Rows[0]["public_number"] = "1001"
	raw.Tables["project_base_state"] = base

	pub := raw.Tables["publication_runtimes"]
	pub.Rows[0]["updated_at"] = "not-a-time"
	raw.Tables["publication_runtimes"] = pub

	term := raw.Tables["project_member_terminals"]
	term.Rows[0]["stack_id"] = nil
	raw.Tables["project_member_terminals"] = term

	requireValidationError(t, raw,
		`project_base_state row 0 column "public_number": expected integer, got string`,
		`publication_runtimes row 0 column "updated_at": invalid timestamp "not-a-time"`,
		`project_member_terminals row 0 column "stack_id": null value`,
	)

	t.Run("integer range", func(t *testing.T) {
		raw2, _ := ReadExportFile("testdata/export_valid.json")
		rt := raw2.Tables["project_base_state"]
		rt.Rows[0]["public_number"] = json.Number("3000000000")
		raw2.Tables["project_base_state"] = rt
		requireValidationError(t, raw2, "outside PostgreSQL integer range")
	})
	t.Run("text type", func(t *testing.T) {
		raw2, _ := ReadExportFile("testdata/export_valid.json")
		rt := raw2.Tables["project_base_state"]
		rt.Rows[0]["project"] = json.Number("7")
		raw2.Tables["project_base_state"] = rt
		requireValidationError(t, raw2, `project_base_state row 0 column "project": expected text, got number`)
	})
}

func TestValidationRejectsBadEnvelope(t *testing.T) {
	raw, _ := ReadExportFile("testdata/export_valid.json")
	raw.Format = "cloudiff-runtime-backfill/v999"
	requireValidationError(t, raw, `export format = "cloudiff-runtime-backfill/v999"`)

	raw2, _ := ReadExportFile("testdata/export_valid.json")
	raw2.Source.ReadOnly = false
	requireValidationError(t, raw2, "must declare read_only=true")
}

func TestVerifyExportManifestMismatches(t *testing.T) {
	raw, ds := loadValidRawAndDataset(t)
	em := BuildExportManifest(ds)
	if err := VerifyExportManifest(nil, raw, ds, em); err != nil {
		t.Fatalf("baseline manifest verification failed: %v", err)
	}
	if em.Format != ExportManifestFormat || em.ExportFormat != Format || len(em.Tables) != 6 {
		t.Fatalf("unexpected manifest shape: %+v", em)
	}

	cases := []struct {
		name   string
		mutate func(*ExportManifest)
		want   string
	}{
		{
			name: "row_count",
			mutate: func(em *ExportManifest) {
				mt := em.Tables["project_base_state"]
				mt.RowCount++
				em.Tables["project_base_state"] = mt
			},
			want: "project_base_state: manifest row_count=3",
		},
		{
			name: "columns",
			mutate: func(em *ExportManifest) {
				mt := em.Tables["project_base_state"]
				mt.Columns = removeString(mt.Columns, "updated_by")
				em.Tables["project_base_state"] = mt
			},
			want: "project_base_state: manifest columns=",
		},
		{
			name: "sha256",
			mutate: func(em *ExportManifest) {
				mt := em.Tables["project_base_state"]
				mt.SHA256 = strings.Repeat("0", 64)
				em.Tables["project_base_state"] = mt
			},
			want: "project_base_state: manifest sha256=",
		},
		{
			name: "malformed_sha",
			mutate: func(em *ExportManifest) {
				mt := em.Tables["project_base_state"]
				mt.SHA256 = "short"
				em.Tables["project_base_state"] = mt
			},
			want: "project_base_state: manifest sha256 is missing or malformed",
		},
		{
			name:   "format",
			mutate: func(em *ExportManifest) { em.Format = "wrong" },
			want:   `manifest format = "wrong"`,
		},
		{
			name:   "export_format",
			mutate: func(em *ExportManifest) { em.ExportFormat = "wrong" },
			want:   `manifest export_format = "wrong"`,
		},
		{
			name:   "missing_table",
			mutate: func(em *ExportManifest) { delete(em.Tables, "project_member_terminals") },
			want:   `manifest is missing table "project_member_terminals"`,
		},
		{
			name: "unknown_table",
			mutate: func(em *ExportManifest) {
				em.Tables["extra"] = ExportManifestTable{Present: true}
			},
			want: `manifest contains unknown table "extra"`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			em2 := BuildExportManifest(ds)
			tc.mutate(em2)
			err := VerifyExportManifest(nil, raw, ds, em2)
			if err == nil {
				t.Fatalf("expected verification error")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q does not contain %q", err.Error(), tc.want)
			}
		})
	}
}

func TestTamperedExportDetectedByManifest(t *testing.T) {
	raw, ds := loadValidRawAndDataset(t)
	em := BuildExportManifest(ds)

	tampered := cloneRaw(t, raw)
	rt := tampered.Tables["project_base_state"]
	rt.Rows[0]["updated_by"] = "tampered"
	tampered.Tables["project_base_state"] = rt

	ds2, err := BuildDataset(nil, tampered)
	if err != nil {
		t.Fatalf("tampered export still structurally valid: %v", err)
	}
	if ds2.Digests["project_base_state"] == ds.Digests["project_base_state"] {
		t.Fatal("digest did not change after tampering")
	}
	err = VerifyExportManifest(nil, tampered, ds2, em)
	if err == nil || !strings.Contains(err.Error(), "project_base_state: manifest sha256") {
		t.Fatalf("expected digest mismatch, got %v", err)
	}
}

func TestDigestIsOrderIndependent(t *testing.T) {
	raw, ds := loadValidRawAndDataset(t)
	reordered := cloneRaw(t, raw)
	rt := reordered.Tables["project_base_revisions"]
	rows := rt.Rows
	for i, j := 0, len(rows)-1; i < j; i, j = i+1, j-1 {
		rows[i], rows[j] = rows[j], rows[i]
	}
	rt.Rows = rows
	reordered.Tables["project_base_revisions"] = rt

	ds2, err := BuildDataset(nil, reordered)
	if err != nil {
		t.Fatalf("reordered export invalid: %v", err)
	}
	for name, want := range ds.Digests {
		if ds2.Digests[name] != want {
			t.Errorf("%s digest changed after reordering: %s != %s", name, ds2.Digests[name], want)
		}
	}
}

func TestWriteExportRoundTrip(t *testing.T) {
	raw, ds := loadValidRawAndDataset(t)
	dir := t.TempDir()
	exportPath := filepath.Join(dir, "nested", "runtime-export.json")
	if err := WriteExportFiles(exportPath, "", raw, ds); err != nil {
		t.Fatalf("write export: %v", err)
	}
	manifestPath := DefaultExportManifestPath(exportPath)
	if manifestPath != filepath.Join(dir, "nested", "runtime-export.manifest.json") {
		t.Fatalf("manifest path = %s", manifestPath)
	}
	for _, p := range []string{exportPath, manifestPath} {
		st, err := os.Stat(p)
		if err != nil {
			t.Fatalf("stat %s: %v", p, err)
		}
		if st.Size() == 0 {
			t.Fatalf("%s is empty", p)
		}
	}
	ds2, err := LoadExport(exportPath, manifestPath, nil)
	if err != nil {
		t.Fatalf("reload export: %v", err)
	}
	if ds2.TotalRows() != ds.TotalRows() {
		t.Fatalf("reloaded rows = %d, want %d", ds2.TotalRows(), ds.TotalRows())
	}
	for name, want := range ds.Digests {
		if ds2.Digests[name] != want {
			t.Errorf("%s digest after round-trip = %s, want %s", name, ds2.Digests[name], want)
		}
	}
	if _, err := LoadExport(exportPath, "", nil); err != nil {
		t.Fatalf("reload export without manifest: %v", err)
	}
	if DefaultExportManifestPath("/tmp/export") != "/tmp/export.manifest.json" {
		t.Fatalf("non-json manifest path = %s", DefaultExportManifestPath("/tmp/export"))
	}
}

func TestReadExportFileRejectsUnknownField(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(path, []byte(`{"format":"x","tables":{},"unexpected":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadExportFile(path); err == nil || !strings.Contains(err.Error(), "unknown field") {
		t.Fatalf("expected unknown field error, got %v", err)
	}
}

func TestParseLegacyTimestampLayouts(t *testing.T) {
	cases := []struct {
		in   string
		want time.Time
	}{
		{"2026-12-13T12:00:00-0300", time.Date(2026, 12, 13, 15, 0, 0, 0, time.UTC)},
		{"2026-12-13T12:20:00+0000", time.Date(2026, 12, 13, 12, 20, 0, 0, time.UTC)},
		{"2026-12-13T12:00:00Z", time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)},
		{"2026-12-13T12:00:00-03:00", time.Date(2026, 12, 13, 15, 0, 0, 0, time.UTC)},
		{"2026-12-13 12:00:00", time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)},
	}
	for _, tc := range cases {
		got, err := parseLegacyTimestamp(tc.in)
		if err != nil {
			t.Fatalf("parse %q: %v", tc.in, err)
		}
		if !got.Equal(tc.want) {
			t.Errorf("parse %q = %v, want %v", tc.in, got, tc.want)
		}
	}
	if _, err := parseLegacyTimestamp(""); err == nil {
		t.Error("expected error for empty timestamp")
	}
	if _, err := parseLegacyTimestamp("13/12/2026"); err == nil {
		t.Error("expected error for unsupported timestamp")
	}
}

func containsString(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

func removeString(list []string, want string) []string {
	out := make([]string, 0, len(list))
	for _, s := range list {
		if s != want {
			out = append(out, s)
		}
	}
	return out
}
