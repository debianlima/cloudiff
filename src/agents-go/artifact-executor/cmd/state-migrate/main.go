// Command state-migrate imports the Python artifact executor's SQLite snapshot
// into the Go evidence store, or exports the Go evidence as SQL/JSON for
// rollback. It reads `sqlite3 -json` output and never opens SQLite, Docker or
// the network, so it is safe to run while the Python executor is stopped.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/cloudiff/artifact-executor/internal/artifact"
	"github.com/cloudiff/artifact-executor/internal/config"
	"github.com/cloudiff/artifact-executor/internal/legacy"
)

func main() {
	if err := run(os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "state-migrate:", err)
		os.Exit(1)
	}
}

func run(args []string, stdout, stderr io.Writer) error {
	flags := flag.NewFlagSet("state-migrate", flag.ContinueOnError)
	flags.SetOutput(stderr)
	rowsPath := flags.String("rows", "", "JSON file from: sqlite3 -json <db> 'select * from artifacts'")
	stateDir := flags.String("state", config.DefaultStateRoot, "state directory (evidence files under <dir>/results)")
	exportSQL := flags.Bool("export-sql", false, "print the evidence as SQL for the Python executor and exit")
	exportJSON := flags.Bool("export-json", false, "print the evidence as a sqlite3 -json snapshot and exit")
	dryRun := flags.Bool("dry-run", false, "validate the snapshot and print a summary without writing evidence")
	force := flags.Bool("force", false, "overwrite existing evidence files")
	flags.Usage = func() {
		fmt.Fprintf(stderr, "usage: state-migrate -rows <snapshot.json> [-state <dir>] [-dry-run] [-force]\n")
		fmt.Fprintf(stderr, "       state-migrate (-export-sql | -export-json) [-state <dir>]\n\n")
		flags.PrintDefaults()
	}
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *exportSQL && *exportJSON {
		return errors.New("-export-sql and -export-json are mutually exclusive")
	}
	store := artifact.NewFileStore(*stateDir)
	ctx := context.Background()

	if *exportSQL || *exportJSON {
		if *rowsPath != "" {
			return errors.New("-rows cannot be combined with an export flag")
		}
		records, err := store.Records(ctx)
		if err != nil {
			return err
		}
		if len(records) == 0 {
			return fmt.Errorf("no evidence under %s/results: refusing to export an empty snapshot that would clear the Python database", *stateDir)
		}
		summary := legacy.Summarize(records)
		fmt.Fprintf(stderr, "records=%d statuses=%s with_result=%d oldest=%d newest=%d\n",
			summary.Total, legacy.FormatStatuses(summary), summary.WithResult, summary.Oldest, summary.Newest)
		if *exportSQL {
			sql, err := legacy.ExportSQL(records)
			if err != nil {
				return err
			}
			_, err = io.WriteString(stdout, sql)
			return err
		}
		raw, err := legacy.ExportJSON(records)
		if err != nil {
			return err
		}
		_, err = stdout.Write(raw)
		return err
	}

	if *rowsPath == "" {
		return errors.New("-rows is required (or use -export-sql/-export-json)")
	}
	rows, err := legacy.LoadRows(*rowsPath)
	if err != nil {
		return err
	}
	records, err := legacy.Records(rows)
	if err != nil {
		return err
	}
	summary := legacy.Summarize(records)
	fmt.Fprintf(stdout, "rows=%d records=%d statuses=%s with_result=%d oldest=%d newest=%d dir=%s\n",
		len(rows), summary.Total, legacy.FormatStatuses(summary), summary.WithResult,
		summary.Oldest, summary.Newest, *stateDir)
	if *dryRun {
		fmt.Fprintln(stdout, "dry-run: no evidence written")
		return nil
	}

	written, kept := 0, 0
	for _, record := range records {
		changed, err := store.ImportRecord(ctx, record, *force)
		if err != nil {
			return fmt.Errorf("%s: %w", record.BuildID, err)
		}
		if changed {
			written++
		} else {
			kept++
		}
	}

	mismatches := 0
	for _, record := range records {
		stored, found, err := store.Get(ctx, record.BuildID)
		if err != nil {
			return err
		}
		if !found || !legacy.SameRecord(record, stored) {
			mismatches++
			if mismatches <= 5 {
				fmt.Fprintf(stderr, "verify mismatch: %s (use -force only after a backup)\n", record.BuildID)
			}
		}
	}
	fmt.Fprintf(stdout, "imported=%d kept=%d verified=%d mismatches=%d\n",
		written, kept, len(records)-mismatches, mismatches)
	if mismatches > 0 {
		return fmt.Errorf("%d records did not verify", mismatches)
	}
	return nil
}
