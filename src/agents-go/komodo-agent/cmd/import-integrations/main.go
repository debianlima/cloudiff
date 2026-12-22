// Command import-integrations performs the one-shot legacy integrations
// backfill into PostgreSQL. It reads only a JSON export produced by the
// operator; it never opens the legacy SQLite file and never runs DDL.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"cloudiff.local/agents/komodo-agent/internal/state"

	_ "github.com/jackc/pgx/v5/stdlib"
)

func main() {
	var (
		path   = flag.String("json", "", "JSON array of integrations exported from the legacy SQLite")
		dsn    = flag.String("dsn", "", "PostgreSQL DSN")
		driver = flag.String("driver", "pgx", "database/sql driver")
		apply  = flag.Bool("apply", false, "write the rows; without it, validate only")
	)
	flag.Parse()
	if strings.TrimSpace(*path) == "" || strings.TrimSpace(*dsn) == "" {
		fmt.Fprintln(os.Stderr, "import-integrations: -json and -dsn are required")
		os.Exit(2)
	}
	raw, err := os.ReadFile(*path)
	if err != nil {
		fmt.Fprintln(os.Stderr, "import-integrations: read export:", err)
		os.Exit(2)
	}
	var rows []state.Integration
	if err := json.Unmarshal(raw, &rows); err != nil {
		fmt.Fprintln(os.Stderr, "import-integrations: decode export:", err)
		os.Exit(2)
	}
	seen := map[string]bool{}
	for i, row := range rows {
		if strings.TrimSpace(row.Project) == "" {
			fmt.Fprintf(os.Stderr, "import-integrations: row %d has empty project\n", i)
			os.Exit(2)
		}
		if seen[row.Project] {
			fmt.Fprintf(os.Stderr, "import-integrations: duplicate project %q\n", row.Project)
			os.Exit(2)
		}
		seen[row.Project] = true
	}
	if !*apply {
		fmt.Printf("validated %d integrations; use -apply to write\n", len(rows))
		return
	}
	store, err := state.OpenPostgres(*driver, *dsn)
	if err != nil {
		fmt.Fprintln(os.Stderr, "import-integrations: open postgres:", err)
		os.Exit(3)
	}
	defer store.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	for _, row := range rows {
		if err := store.UpsertIntegration(ctx, row); err != nil {
			fmt.Fprintf(os.Stderr, "import-integrations: upsert %q: %v\n", row.Project, err)
			os.Exit(4)
		}
	}
	fmt.Printf("upserted %d integrations\n", len(rows))
}
