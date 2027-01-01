// Command backfill-runtime performs the one-shot legacy runtime-state backfill
// into PostgreSQL (schema cloudiff_executor). It is the runtime-state analogue
// of cmd/import-integrations.
//
// Input modes:
//
//	-sqlite <legacy.db>  read the six runtime tables through `sqlite3 -readonly`
//	                     (PRAGMA query_only=ON), validate them and optionally
//	                     write a JSON export with -export
//	-json <export.json>  validate a JSON export (and its manifest) produced by
//	                     a previous run; never opens SQLite
//
// Without -apply the command is a dry-run: it only validates columns, row
// counts, duplicate keys and reads the export manifest. With -apply and -dsn
// the validated rows are written to PostgreSQL inside a single transaction
// using ON CONFLICT DO UPDATE (re-running is idempotent). The legacy SQLite
// file is never modified and the command never runs DDL.
//
// Exit codes: 0 ok; 2 usage/validation; 3 legacy read/export IO; 4 PostgreSQL
// open/ping; 5 PostgreSQL apply/commit.
package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"cloudiff.local/agents/komodo-agent/internal/runtimebackfill"

	_ "github.com/jackc/pgx/v5/stdlib"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// sqliteRunner is nil in production (ReadSQLite then uses ExecRunner); tests
// replace it to exercise -sqlite without a sqlite3 binary.
var sqliteRunner runtimebackfill.Runner

func run(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("backfill-runtime", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var (
		sqlitePath  = fs.String("sqlite", "", "legacy SQLite database (opened read-only; never mutated)")
		exportPath  = fs.String("export", "", "write the validated JSON export to this path (with -sqlite)")
		manifestOut = fs.String("manifest-out", "", "write the export manifest to this path (default: derived from -export)")
		jsonPath    = fs.String("json", "", "JSON export produced by a previous -sqlite/-export run")
		manifestIn  = fs.String("manifest", "", "export manifest to verify (default: <json>.manifest.json when present)")
		dsn         = fs.String("dsn", "", "PostgreSQL DSN (required with -apply)")
		driver      = fs.String("driver", "pgx", "database/sql driver")
		apply       = fs.Bool("apply", false, "write the rows in one transaction; without it, validate only")
		sqliteBin   = fs.String("sqlite-bin", "sqlite3", "sqlite3 binary used for the read-only export")
	)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 0 {
		fmt.Fprintf(stderr, "backfill-runtime: unexpected arguments: %s\n", strings.Join(fs.Args(), " "))
		return 2
	}

	sqlite := strings.TrimSpace(*sqlitePath)
	jsonIn := strings.TrimSpace(*jsonPath)
	manifest := strings.TrimSpace(*manifestIn)
	switch {
	case sqlite == "" && jsonIn == "":
		fmt.Fprintln(stderr, "backfill-runtime: one of -sqlite or -json is required")
		return 2
	case sqlite != "" && jsonIn != "":
		fmt.Fprintln(stderr, "backfill-runtime: -sqlite and -json are mutually exclusive")
		return 2
	case sqlite != "" && manifest != "":
		fmt.Fprintln(stderr, "backfill-runtime: -manifest is only valid with -json")
		return 2
	case sqlite != "" && *exportPath == "" && strings.TrimSpace(*manifestOut) != "":
		fmt.Fprintln(stderr, "backfill-runtime: -manifest-out requires -export")
		return 2
	}
	if sqlite != "" && strings.TrimSpace(*exportPath) != "" {
		outManifest := strings.TrimSpace(*manifestOut)
		if outManifest == "" {
			outManifest = runtimebackfill.DefaultExportManifestPath(strings.TrimSpace(*exportPath))
		}
		exp := strings.TrimSpace(*exportPath)
		if samePath(exp, sqlite) || samePath(outManifest, sqlite) {
			fmt.Fprintln(stderr, "backfill-runtime: export/manifest path must not be the legacy SQLite file")
			return 2
		}
		if samePath(exp, outManifest) {
			fmt.Fprintln(stderr, "backfill-runtime: -export and manifest path must differ")
			return 2
		}
	}

	m := runtimebackfill.DefaultManifest()
	readCtx, cancelRead := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancelRead()

	var (
		ds         *runtimebackfill.Dataset
		raw        *runtimebackfill.RawExport
		manifestOK bool
	)
	if sqlite != "" {
		var err error
		raw, err = runtimebackfill.ReadSQLite(readCtx, sqliteRunner, strings.TrimSpace(*sqliteBin), sqlite, m)
		if err != nil {
			fmt.Fprintln(stderr, "backfill-runtime: read legacy sqlite:", err)
			return 3
		}
		ds, err = runtimebackfill.BuildDataset(m, raw)
		if err != nil {
			printError(stderr, err)
			return 2
		}
		if exp := strings.TrimSpace(*exportPath); exp != "" {
			outManifest := strings.TrimSpace(*manifestOut)
			if outManifest == "" {
				outManifest = runtimebackfill.DefaultExportManifestPath(exp)
			}
			if err := runtimebackfill.WriteExportFiles(exp, outManifest, raw, ds); err != nil {
				fmt.Fprintln(stderr, "backfill-runtime: write export:", err)
				return 3
			}
			fmt.Fprintf(stdout, "exported %d rows to %s (manifest %s)\n", ds.TotalRows(), exp, outManifest)
		}
	} else {
		if manifest == "" {
			candidate := runtimebackfill.DefaultExportManifestPath(jsonIn)
			if st, err := os.Stat(candidate); err == nil && !st.IsDir() {
				manifest = candidate
			}
		}
		var err error
		ds, err = runtimebackfill.LoadExport(jsonIn, manifest, m)
		if err != nil {
			printError(stderr, err)
			return 2
		}
		manifestOK = manifest != ""
	}

	for i := range ds.Manifest.Tables {
		name := ds.Manifest.Tables[i].Name
		fmt.Fprintf(stdout, "%-28s %d rows\n", name, ds.Counts[name])
	}
	if manifestOK {
		fmt.Fprintf(stdout, "manifest verified: %s\n", manifest)
	}
	fmt.Fprintf(stdout, "validated %d rows across %d tables\n", ds.TotalRows(), len(ds.Manifest.Tables))

	if !*apply {
		fmt.Fprintln(stdout, "dry-run: no PostgreSQL write performed; use -apply with -dsn to write")
		return 0
	}
	targetDSN := strings.TrimSpace(*dsn)
	if targetDSN == "" {
		fmt.Fprintln(stderr, "backfill-runtime: -dsn is required with -apply")
		return 2
	}
	db, err := sql.Open(strings.TrimSpace(*driver), targetDSN)
	if err != nil {
		fmt.Fprintln(stderr, "backfill-runtime: open postgres:", err)
		return 4
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	pingCtx, cancelPing := context.WithTimeout(context.Background(), 5*time.Second)
	err = db.PingContext(pingCtx)
	cancelPing()
	if err != nil {
		fmt.Fprintln(stderr, "backfill-runtime: ping postgres:", err)
		return 4
	}
	applyCtx, cancelApply := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancelApply()
	if err := runtimebackfill.Apply(applyCtx, db, ds); err != nil {
		fmt.Fprintln(stderr, "backfill-runtime: apply:", err)
		return 5
	}
	fmt.Fprintf(stdout, "applied %d rows in one transaction\n", ds.TotalRows())
	return 0
}

func printError(w io.Writer, err error) {
	var ve *runtimebackfill.ValidationError
	if errors.As(err, &ve) {
		for _, problem := range ve.Problems {
			fmt.Fprintln(w, "backfill-runtime:", problem)
		}
		return
	}
	fmt.Fprintln(w, "backfill-runtime:", err)
}

func samePath(a, b string) bool {
	absA, errA := filepath.Abs(a)
	absB, errB := filepath.Abs(b)
	if errA != nil || errB != nil {
		return filepath.Clean(a) == filepath.Clean(b)
	}
	cleanA := filepath.Clean(absA)
	cleanB := filepath.Clean(absB)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(cleanA, cleanB)
	}
	return cleanA == cleanB
}
