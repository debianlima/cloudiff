// Command state-migrate imports the Python executor's SQLite snapshot into the
// Go ledger, or exports the ledger as SQL for rollback. It never talks to
// Docker or to the network.
package main

import (
	"flag"
	"fmt"
	"os"

	"github.com/debianlima/cloudiff/agents/production-public-executor/internal/config"
	"github.com/debianlima/cloudiff/agents/production-public-executor/internal/legacy"
	"github.com/debianlima/cloudiff/agents/production-public-executor/internal/state"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "state-migrate:", err)
		os.Exit(1)
	}
}

func run() error {
	releasesPath := flag.String("releases", "", "JSON file from: sqlite3 -json state.sqlite3 'select * from releases'")
	statePath := flag.String("state", "", "JSON file from: sqlite3 -json state.sqlite3 'select * from state' (optional)")
	dir := flag.String("dir", config.DefaultStateDir, "directory that will hold state.json")
	exportSQL := flag.Bool("export-sql", false, "print ledger as SQL for the Python executor and exit")
	dryRun := flag.Bool("dry-run", false, "validate and print a summary without writing state.json")
	force := flag.Bool("force", false, "overwrite an existing state.json")
	flag.Parse()

	store := state.NewStore(*dir)
	if *exportSQL {
		if _, err := os.Stat(store.Path()); err != nil {
			return fmt.Errorf("no ledger at %s: %w", store.Path(), err)
		}
		l, err := store.Load()
		if err != nil {
			return err
		}
		if len(l.Releases) == 0 && l.CurrentReleaseID == nil {
			return fmt.Errorf("ledger %s is empty; refusing to export SQL that would clear the Python database", store.Path())
		}
		sql, err := legacy.ExportSQL(l)
		if err != nil {
			return err
		}
		fmt.Print(sql)
		return nil
	}

	if *releasesPath == "" {
		return fmt.Errorf("-releases is required (or use -export-sql)")
	}
	releases, err := legacy.LoadReleases(*releasesPath)
	if err != nil {
		return err
	}
	var rows []legacy.StateRow
	if *statePath != "" {
		rows, err = legacy.LoadState(*statePath)
		if err != nil {
			return err
		}
	}
	l, err := legacy.BuildLedger(releases, rows)
	if err != nil {
		return err
	}
	current := "none"
	if l.CurrentReleaseID != nil {
		current = fmt.Sprintf("%d", *l.CurrentReleaseID)
	}
	fmt.Printf("releases=%d next_release_id=%d current_release_id=%s dir=%s\n",
		len(l.Releases), l.NextReleaseID, current, *dir)
	if *dryRun {
		fmt.Println("dry-run: state.json not written")
		return nil
	}
	if !*force {
		if _, err := os.Stat(store.Path()); err == nil {
			return fmt.Errorf("%s already exists; re-run with -force only after a backup", store.Path())
		}
	}
	if err := store.Save(l); err != nil {
		return err
	}
	fmt.Println("wrote", store.Path())
	return nil
}
