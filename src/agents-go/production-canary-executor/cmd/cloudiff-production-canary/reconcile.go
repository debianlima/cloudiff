package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"time"

	"cloudiff.local/production-canary-executor/internal/config"
	"cloudiff.local/production-canary-executor/internal/dockerx"
	"cloudiff.local/production-canary-executor/internal/engine"
	"cloudiff.local/production-canary-executor/internal/logging"
	"cloudiff.local/production-canary-executor/internal/reconcile"
	"cloudiff.local/production-canary-executor/internal/state"
)

// reconcileReport is the machine-readable output of -reconcile.
type reconcileReport struct {
	reconcile.Plan
	DryRun  bool               `json:"dry_run"`
	Applied []reconcile.Action `json:"applied,omitempty"`
	Errors  []string           `json:"errors,omitempty"`
}

// runReconcile implements `cloudiff-production-canary -reconcile`.
//
// It is read-only unless -apply is passed. A missing ledger is not created and
// not treated as "everything is an orphan": it exits 0 with status=no_ledger,
// which keeps an ExecStartPre unit from blocking the first cutover boot.
func runReconcile(args []string) int {
	fs := flag.NewFlagSet("reconcile", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	apply := fs.Bool("apply", false, "execute the plan (default: dry run)")
	asJSON := fs.Bool("json", false, "print one JSON object on stdout")
	minAge := fs.Duration("min-age", 10*time.Minute, "do not remove orphans younger than this")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 0 {
		fmt.Fprintf(os.Stderr, "reconcile: unexpected arguments: %v\n", fs.Args())
		return 2
	}

	cfg, err := config.FromEnv(os.Getenv)
	if err != nil {
		fmt.Fprintf(os.Stderr, "reconcile: %v\n", err)
		return 2
	}

	var logger *slog.Logger
	if *asJSON {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	} else {
		logger = logging.New(cfg.LogLevel, os.Stderr)
	}

	raw, err := os.ReadFile(cfg.StatePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			plan := reconcile.Plan{
				Status:       "no_ledger",
				Network:      cfg.Network,
				Alias:        cfg.Alias,
				AliasHolders: []string{},
				Actions:      []reconcile.Action{},
			}
			reportReconcile(plan, reconcile.Result{}, *apply, *asJSON, os.Stdout)
			return 0
		}
		fmt.Fprintf(os.Stderr, "reconcile: read ledger %s: %v\n", cfg.StatePath, err)
		return 2
	}
	var snap state.Snapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		fmt.Fprintf(os.Stderr, "reconcile: parse ledger %s: %v\n", cfg.StatePath, err)
		return 2
	}
	if err := snap.Validate(); err != nil {
		fmt.Fprintf(os.Stderr, "reconcile: invalid ledger %s: %v\n", cfg.StatePath, err)
		return 2
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	client, err := dockerx.New(cfg.DockerHost)
	if err != nil {
		fmt.Fprintf(os.Stderr, "reconcile: %v\n", err)
		return 2
	}
	summaries, err := client.ListContainers(ctx, reconcile.Labels())
	if err != nil {
		fmt.Fprintf(os.Stderr, "reconcile: list containers: %v\n", err)
		return 2
	}
	live := make([]engine.ContainerInfo, 0, len(summaries))
	for _, s := range summaries {
		ictx, icancel := context.WithTimeout(ctx, 10*time.Second)
		info, err := client.ContainerInspect(ictx, s.ID)
		icancel()
		if err != nil {
			if errors.Is(err, engine.ErrNotFound) {
				// The container disappeared between list and inspect; it cannot
				// hold an alias any more.
				continue
			}
			fmt.Fprintf(os.Stderr, "reconcile: inspect %s: %v\n", s.Name, err)
			return 2
		}
		if info.Name == "" {
			info.Name = s.Name
		}
		if info.CreatedAt.IsZero() {
			info.CreatedAt = s.CreatedAt
		}
		live = append(live, info)
	}

	plan := reconcile.Build(snap, live, reconcile.Options{
		Network: cfg.Network,
		Alias:   cfg.Alias,
		MinAge:  *minAge,
		Now:     time.Now(),
	})
	var res reconcile.Result
	if *apply {
		res = reconcile.Apply(ctx, client, plan, logger)
	}
	reportReconcile(plan, res, *apply, *asJSON, os.Stdout)
	if len(res.Errors) > 0 {
		return 1
	}
	return 0
}

func reportReconcile(plan reconcile.Plan, res reconcile.Result, apply, asJSON bool, out io.Writer) {
	if asJSON {
		raw, _ := json.Marshal(reconcileReport{
			Plan:    plan,
			DryRun:  !apply,
			Applied: res.Applied,
			Errors:  res.Errors,
		})
		fmt.Fprintln(out, string(raw))
		return
	}
	fmt.Fprintf(out, "reconcile status=%s network=%s alias=%s current=%s holders=%d actions=%d\n",
		plan.Status, plan.Network, plan.Alias, plan.Current, len(plan.AliasHolders), len(plan.Actions))
	if len(plan.AliasHolders) > 0 {
		fmt.Fprintf(out, "  alias-holders: %v\n", plan.AliasHolders)
	}
	for _, a := range plan.Actions {
		fmt.Fprintf(out, "  ACTION %-24s container=%s destructive=%t %s\n", a.Kind, a.Container, a.Destructive, a.Detail)
	}
	if apply {
		fmt.Fprintf(out, "  applied=%d errors=%d\n", len(res.Applied), len(res.Errors))
		for _, e := range res.Errors {
			fmt.Fprintf(out, "  ERROR %s\n", e)
		}
		return
	}
	if plan.HasDestructive() {
		fmt.Fprintln(out, "  dry-run: pass -apply to execute the destructive actions")
	}
}
