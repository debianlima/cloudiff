// Package cli wires the executable: serve, import-state and version.
package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strings"

	"cloudiff.dev/agents/production-homologation-executor/internal/config"
	"cloudiff.dev/agents/production-homologation-executor/internal/homologation"
	"cloudiff.dev/agents/production-homologation-executor/internal/httpapi"
	"cloudiff.dev/agents/production-homologation-executor/internal/metrics"
	"cloudiff.dev/agents/production-homologation-executor/internal/runtime"
	"cloudiff.dev/agents/production-homologation-executor/internal/state"
)

// Version is the build version reported by `version`, /metrics and logs.
const Version = "0.1.0"

const usage = `production-homologation-executor — CloudIFF disposable homologation executor

Usage:
  production-homologation-executor [serve]     run the HTTP service (default)
  production-homologation-executor version     print the version
  production-homologation-executor import-state [flags]
                                               convert legacy state.sqlite3 to state.json

Environment (serve):
  CLOUDIF_PRODUCTION_HOMOLOGATION_TOKEN   bearer token (required for protected routes)
  CLOUDIF_HOMOLOGATION_BIND               default 10.62.91.2:18217
  CLOUDIF_HOMOLOGATION_STATE_PATH         default /var/lib/cloudif/production-homologation/state.json
`

// Options injects process-level dependencies. Zero values use production
// defaults.
type Options struct {
	Getenv       func(string) string
	Stdout       io.Writer
	Stderr       io.Writer
	LegacyRunner state.SQLiteRunner
}

func (o Options) withDefaults() Options {
	if o.Getenv == nil {
		o.Getenv = os.Getenv
	}
	if o.Stdout == nil {
		o.Stdout = os.Stdout
	}
	if o.Stderr == nil {
		o.Stderr = os.Stderr
	}
	return o
}

// Run dispatches a command line. ctx is cancelled on SIGINT/SIGTERM by main.
func Run(ctx context.Context, args []string, opts Options) error {
	opts = opts.withDefaults()
	cmd := "serve"
	if len(args) > 0 {
		cmd = args[0]
	}
	switch cmd {
	case "serve":
		return serve(ctx, opts)
	case "version", "--version", "-version":
		_, err := fmt.Fprintf(opts.Stdout, "production-homologation-executor %s\n", Version)
		return err
	case "import-state":
		return importState(ctx, args[1:], opts)
	case "help", "--help", "-h":
		_, err := io.WriteString(opts.Stdout, usage)
		return err
	default:
		return fmt.Errorf("unknown command %q (try --help)", cmd)
	}
}

func newLogger(w io.Writer, level string) *slog.Logger {
	var lvl slog.Level
	switch strings.ToLower(level) {
	case "debug":
		lvl = slog.LevelDebug
	case "warn":
		lvl = slog.LevelWarn
	case "error":
		lvl = slog.LevelError
	default:
		lvl = slog.LevelInfo
	}
	return slog.New(slog.NewJSONHandler(w, &slog.HandlerOptions{Level: lvl}))
}

// warnShutdownBudget makes the shutdown/deploy budget mismatch visible in
// journald. With ShutdownTimeout below DeployTimeout, a `systemctl stop` that
// lands inside a deploy makes Shutdown return at its deadline while the alias
// switch is still running, which is exactly the window that can leave the
// publication network without an endpoint (MIGRATION.md §4).
func warnShutdownBudget(cfg config.Config, logger *slog.Logger) {
	if cfg.ShutdownTimeout < cfg.DeployTimeout {
		logger.Warn("shutdown budget below deploy budget: a stop during a deploy can abort the alias switch",
			"shutdown_timeout", cfg.ShutdownTimeout.String(),
			"deploy_timeout", cfg.DeployTimeout.String(),
			"fix", "raise CLOUDIF_HOMOLOGATION_SHUTDOWN_TIMEOUT or stop only in a quiet window",
		)
	}
}

func serve(ctx context.Context, opts Options) error {
	cfg, err := config.Load(opts.Getenv)
	if err != nil {
		return err
	}
	logger := newLogger(opts.Stderr, cfg.LogLevel)
	warnShutdownBudget(cfg, logger)
	if !cfg.TokenConfigured() {
		logger.Warn("no bearer token configured; protected routes will answer 401", "env", config.EnvToken)
	}

	store := state.NewFileStore(cfg.StatePath)
	initial, err := store.Load(ctx)
	if err != nil {
		return fmt.Errorf("load state: %w", err)
	}
	logger.Info("state loaded", "releases", len(initial.Releases), "current_release_id", derefID(initial.CurrentReleaseID))

	registry := metrics.New(Version)
	registry.SetReleases(len(initial.Releases))

	rt := runtime.NewDockerCLI(nil, runtime.Options{
		Binary:       cfg.DockerBin,
		Network:      cfg.Network,
		SmokePort:    cfg.SmokePort,
		Timeout:      cfg.DockerTimeout,
		SmokeTimeout: cfg.SmokeTimeout,
		OnOp:         registry.ObserveDockerOp,
	})
	svc, err := homologation.New(store, rt, homologation.Options{
		ProjectSlug:       cfg.ProjectSlug,
		Network:           cfg.Network,
		Alias:             cfg.Alias,
		DeployTimeout:     cfg.DeployTimeout,
		RollbackTimeout:   cfg.RollbackTimeout,
		SettleAfterStart:  cfg.SettleAfterStart,
		SettleAfterSwitch: cfg.SettleAfterSwitch,
		Metrics:           registry,
		Logger:            logger,
	})
	if err != nil {
		return err
	}
	srv, err := httpapi.New(httpapi.Options{
		Service:      svc,
		Token:        cfg.Token,
		ProjectSlug:  cfg.ProjectSlug,
		MaxBodyBytes: cfg.MaxBodyBytes,
		Metrics:      registry,
		Logger:       logger,
		ReadyTimeout: cfg.ReadyTimeout,
	})
	if err != nil {
		return err
	}

	ln, err := net.Listen("tcp", cfg.Bind)
	if err != nil {
		return fmt.Errorf("listen %s: %w", cfg.Bind, err)
	}
	logger.Info("listening", "bind", cfg.Bind, "config", cfg.Redacted())

	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(ln) }()

	select {
	case <-ctx.Done():
		logger.Info("shutdown requested")
	case err := <-serveErr:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			return fmt.Errorf("serve: %w", err)
		}
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("graceful shutdown: %w", err)
	}
	logger.Info("stopped")
	return nil
}

func derefID(id *int64) any {
	if id == nil {
		return nil
	}
	return *id
}

func importState(ctx context.Context, args []string, opts Options) error {
	fs := flag.NewFlagSet("import-state", flag.ContinueOnError)
	fs.SetOutput(opts.Stderr)
	from := fs.String("from", "/var/lib/cloudif/production-homologation/state.sqlite3", "legacy state.sqlite3 path (read-only)")
	to := fs.String("to", config.DefaultStatePath(), "destination state.json path")
	force := fs.Bool("force", false, "overwrite an existing state.json")
	sqliteBin := fs.String("sqlite-bin", "sqlite3", "sqlite3 binary used for the read-only export")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if !*force {
		if _, err := os.Stat(*to); err == nil {
			return fmt.Errorf("destination %s already exists; use --force to overwrite", *to)
		} else if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("stat destination %s: %w", *to, err)
		}
	}

	runner := opts.LegacyRunner
	if runner == nil {
		runner = state.ExecSQLiteRunner{Binary: *sqliteBin}
	}
	imported, err := state.ImportSQLite(ctx, runner, *from)
	if err != nil {
		return fmt.Errorf("import %s: %w", *from, err)
	}
	store := state.NewFileStore(*to)
	if err := store.Save(ctx, imported); err != nil {
		return fmt.Errorf("write %s: %w", *to, err)
	}
	_, err = fmt.Fprintf(opts.Stdout, "imported %d releases into %s (current_release_id=%v)\n",
		len(imported.Releases), *to, derefID(imported.CurrentReleaseID))
	return err
}
