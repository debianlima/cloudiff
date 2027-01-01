package runtimebackfill

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// DefaultExportManifestPath derives the conventional manifest path next to an
// export: <name>.json -> <name>.manifest.json.
func DefaultExportManifestPath(exportPath string) string {
	lower := strings.ToLower(exportPath)
	if strings.HasSuffix(lower, ".json") {
		return exportPath[:len(exportPath)-len(".json")] + ".manifest.json"
	}
	return exportPath + ".manifest.json"
}

// BuildExportManifest captures counts, columns and row digests of a validated
// dataset.
func BuildExportManifest(ds *Dataset) *ExportManifest {
	em := &ExportManifest{
		Format:       ExportManifestFormat,
		ExportFormat: Format,
		GeneratedAt:  ds.GeneratedAt,
		Source:       ds.Source,
		Tables:       make(map[string]ExportManifestTable, len(expectedTables)),
	}
	for _, name := range expectedTables {
		cols := append([]string{}, ds.Columns[name]...)
		if cols == nil {
			cols = []string{}
		}
		em.Tables[name] = ExportManifestTable{
			Present:  ds.Present[name],
			Columns:  cols,
			RowCount: ds.Counts[name],
			SHA256:   ds.Digests[name],
		}
	}
	return em
}

// ReadExportManifestFile decodes an export manifest.
func ReadExportManifestFile(path string) (*ExportManifest, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read export manifest: %w", err)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	dec.DisallowUnknownFields()
	var em ExportManifest
	if err := dec.Decode(&em); err != nil {
		return nil, fmt.Errorf("decode export manifest: %w", err)
	}
	if err := ensureJSONEOF(dec); err != nil {
		return nil, fmt.Errorf("decode export manifest: %w", err)
	}
	return &em, nil
}

// VerifyExportManifest checks an export manifest against the raw export and
// the validated dataset (table set, present flags, columns, counts, digests).
func VerifyExportManifest(m *Manifest, raw *RawExport, ds *Dataset, em *ExportManifest) error {
	if m == nil {
		m = DefaultManifest()
	}
	probs := &problemList{}
	if raw == nil || ds == nil || em == nil {
		return fmt.Errorf("verify export manifest: nil input")
	}
	if em.Format != ExportManifestFormat {
		probs.addf("manifest format = %q, want %q", em.Format, ExportManifestFormat)
	}
	if em.ExportFormat != Format {
		probs.addf("manifest export_format = %q, want %q", em.ExportFormat, Format)
	}
	if em.Source.Kind != raw.Source.Kind || em.Source.ReadOnly != raw.Source.ReadOnly {
		probs.addf("manifest source (kind=%q read_only=%t) does not match export source (kind=%q read_only=%t)",
			em.Source.Kind, em.Source.ReadOnly, raw.Source.Kind, raw.Source.ReadOnly)
	}
	for name := range em.Tables {
		if _, ok := m.Table(name); !ok {
			probs.addf("manifest contains unknown table %q", name)
		}
	}
	for i := range m.Tables {
		spec := &m.Tables[i]
		mt, ok := em.Tables[spec.Name]
		if !ok {
			probs.addf("manifest is missing table %q", spec.Name)
			continue
		}
		rt, ok := raw.Tables[spec.Name]
		if !ok {
			probs.addf("manifest table %q has no matching export table", spec.Name)
			continue
		}
		if mt.Present != rt.Present {
			probs.addf("%s: manifest present=%t, export present=%t", spec.Name, mt.Present, rt.Present)
		}
		if mt.RowCount != len(rt.Rows) {
			probs.addf("%s: manifest row_count=%d, export rows=%d", spec.Name, mt.RowCount, len(rt.Rows))
		}
		if mt.RowCount != ds.Counts[spec.Name] {
			probs.addf("%s: manifest row_count=%d, validated rows=%d", spec.Name, mt.RowCount, ds.Counts[spec.Name])
		}

		// Columns must match the export declaration as a set (order is
		// presentation only, but duplicates are invalid).
		mCols := append([]string{}, mt.Columns...)
		rCols := append([]string{}, rt.Columns...)
		sort.Strings(mCols)
		sort.Strings(rCols)
		if !sameStringSlice(mCols, rCols) {
			probs.addf("%s: manifest columns=%v do not match export columns=%v", spec.Name, mt.Columns, rt.Columns)
		}
		for _, col := range mt.Columns {
			if !spec.allowedSources[col] {
				probs.addf("%s: manifest column %q is not accepted by the mapping", spec.Name, col)
			}
		}

		want := strings.ToLower(ds.Digests[spec.Name])
		got := strings.ToLower(strings.TrimSpace(mt.SHA256))
		if len(got) != 64 {
			probs.addf("%s: manifest sha256 is missing or malformed", spec.Name)
		} else if got != want {
			probs.addf("%s: manifest sha256=%s does not match export digest=%s", spec.Name, got, want)
		}
	}
	return probs.err()
}

// LoadExport reads the JSON export, validates it and optionally verifies the
// sibling manifest (counts, columns and digests).
func LoadExport(exportPath, manifestPath string, m *Manifest) (*Dataset, error) {
	raw, err := ReadExportFile(exportPath)
	if err != nil {
		return nil, err
	}
	ds, err := BuildDataset(m, raw)
	if err != nil {
		return nil, err
	}
	if manifestPath != "" {
		em, err := ReadExportManifestFile(manifestPath)
		if err != nil {
			return nil, err
		}
		if err := VerifyExportManifest(m, raw, ds, em); err != nil {
			return nil, err
		}
	}
	return ds, nil
}

// WriteExportFiles atomically writes the export JSON and its manifest. Files
// are created 0600 because the rows describe internal runtime state.
func WriteExportFiles(exportPath, manifestPath string, raw *RawExport, ds *Dataset) error {
	if raw == nil || ds == nil {
		return fmt.Errorf("write export: nil export or dataset")
	}
	if strings.TrimSpace(exportPath) == "" {
		return fmt.Errorf("write export: empty export path")
	}
	if strings.TrimSpace(manifestPath) == "" {
		manifestPath = DefaultExportManifestPath(exportPath)
	}
	exportBytes, err := json.MarshalIndent(raw, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal export: %w", err)
	}
	exportBytes = append(exportBytes, '\n')
	manifestBytes, err := json.MarshalIndent(BuildExportManifest(ds), "", "  ")
	if err != nil {
		return fmt.Errorf("marshal export manifest: %w", err)
	}
	manifestBytes = append(manifestBytes, '\n')

	if err := atomicWriteFile(exportPath, exportBytes); err != nil {
		return err
	}
	if err := atomicWriteFile(manifestPath, manifestBytes); err != nil {
		return err
	}
	return nil
}

func atomicWriteFile(path string, data []byte) error {
	dir := filepath.Dir(path)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return fmt.Errorf("create directory for %s: %w", path, err)
		}
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("create temp file for %s: %w", path, err)
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}
	if err := tmp.Chmod(0o600); err != nil {
		// Best effort on filesystems without POSIX modes (Windows); keep going.
		_ = err
	}
	if _, err := tmp.Write(data); err != nil {
		cleanup()
		return fmt.Errorf("write %s: %w", path, err)
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return fmt.Errorf("sync %s: %w", path, err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("close %s: %w", path, err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("replace %s: %w", path, err)
	}
	return nil
}
