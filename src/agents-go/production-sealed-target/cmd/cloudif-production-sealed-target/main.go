// Command cloudif-production-sealed-target serves the CloudIFF sealed
// production target on TCP/18218. It has no effects, no Docker access, no
// database and no credentials: it answers with the sealed state document and
// refuses everything else.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"runtime"
	"syscall"

	"cloudiff.local/agents/production-sealed-target/internal/sealed"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "cloudif-production-sealed-target: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := sealed.ConfigFromEnv(os.Getenv)
	if err != nil {
		return err
	}

	fs := flag.NewFlagSet("cloudif-production-sealed-target", flag.ExitOnError)
	cfg.RegisterFlags(fs)
	showVersion := fs.Bool("version", false, "print version and exit")
	if err := fs.Parse(os.Args[1:]); err != nil {
		return err
	}
	if *showVersion {
		fmt.Printf("cloudif-production-sealed-target %s (%s)\n", sealed.Version, runtime.Version())
		return nil
	}
	if err := cfg.Validate(); err != nil {
		return err
	}

	log := slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	srv, err := sealed.New(cfg, log)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return srv.ListenAndServe(ctx)
}
