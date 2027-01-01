// Command production-public-executor is the Go implementation of the CloudIFF
// production-public blue-green executor (port 18220).
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"syscall"
	"time"

	"github.com/debianlima/cloudiff/agents/production-public-executor/internal/config"
	"github.com/debianlima/cloudiff/agents/production-public-executor/internal/docker"
	"github.com/debianlima/cloudiff/agents/production-public-executor/internal/executor"
	"github.com/debianlima/cloudiff/agents/production-public-executor/internal/httpapi"
	"github.com/debianlima/cloudiff/agents/production-public-executor/internal/probe"
	"github.com/debianlima/cloudiff/agents/production-public-executor/internal/state"
)

// version is injected with -ldflags "-X main.version=...".
var version = "dev"

func main() {
	if err := run(); err != nil {
		slog.Error("fatal", "error", err)
		os.Exit(1)
	}
}

func run() error {
	showVersion := flag.Bool("version", false, "print version and exit")
	flag.Parse()
	if *showVersion {
		fmt.Println(version)
		return nil
	}

	cfg, err := config.Load(os.Getenv)
	if err != nil {
		return fmt.Errorf("configuration: %w", err)
	}
	logger := slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: cfg.LogLevel}))
	slog.SetDefault(logger)

	store := state.NewStore(cfg.StateDir)
	ledger, err := store.LoadWith(state.LoadOptions{AllowEmpty: cfg.StateAllowEmpty})
	if err != nil {
		if errors.Is(err, state.ErrLedgerMissing) {
			return fmt.Errorf("load state: %w (%s=1 only for a genuine first deploy)", err, config.EnvStateAllowEmpty)
		}
		return fmt.Errorf("load state: %w", err)
	}
	logger.Info("state loaded",
		"state_dir", cfg.StateDir,
		"ledger", store.Path(),
		"releases", len(ledger.Releases),
		"current_release_id", ledger.CurrentReleaseID,
		"allow_empty", cfg.StateAllowEmpty,
	)
	rt := docker.NewCLI(cfg.DockerBin, cfg.DockerCommandTimeout)
	prober := probe.New(cfg.MaxResponseBytes)
	svc := executor.New(cfg, rt, prober, store, ledger, logger)

	root, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Reconciliation is best effort: Docker may still be starting even with
	// systemd ordering. The readiness probe keeps traffic away until it works.
	if report, err := svc.Reconcile(root); err != nil {
		logger.Warn("startup reconcile failed", "error", err)
	} else {
		logger.Info("startup reconcile complete",
			"containers", report.Containers,
			"releases", report.Releases,
			"pending", report.Pending,
			"finalized", report.Finalized,
			"repaired", report.Repaired,
			"cleaned", report.Cleaned,
			"alias_present", report.AliasPresent,
		)
	}

	metrics := httpapi.NewMetrics(version, runtime.Version())
	api := httpapi.New(httpapi.Options{
		Service:     svc,
		Token:       cfg.Token,
		ProjectSlug: cfg.ProjectSlug,
		Logger:      logger,
		MaxBody:     cfg.MaxRequestBodyBytes,
		Metrics:     metrics,
		Version:     version,
	})
	handler := withOperationTimeout(api, cfg.OperationTimeout)

	server := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      cfg.OperationTimeout + 30*time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    64 << 10,
		ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelWarn),
	}

	go svc.RunMaintenance(root, cfg.ReadinessInterval)

	errCh := make(chan error, 1)
	go func() {
		logger.Info("listening",
			"addr", cfg.ListenAddr,
			"project_slug", cfg.ProjectSlug,
			"state_dir", cfg.StateDir,
			"version", version,
		)
		errCh <- server.ListenAndServe()
	}()

	select {
	case <-root.Done():
		logger.Info("shutdown requested")
	case err := <-errCh:
		if !errors.Is(err, http.ErrServerClosed) {
			return fmt.Errorf("http server: %w", err)
		}
		return nil
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
	defer cancel()
	if err := server.Shutdown(shutdownCtx); err != nil {
		_ = server.Close()
		return fmt.Errorf("graceful shutdown: %w", err)
	}
	logger.Info("stopped")
	return nil
}

// withOperationTimeout bounds mutations but deliberately detaches from the
// client connection: a dropped kubectl/curl must not abort a half-completed
// blue-green switch.
func withOperationTimeout(next http.Handler, timeout time.Duration) http.Handler {
	if timeout <= 0 {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			next.ServeHTTP(w, r)
			return
		}
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), timeout)
		defer cancel()
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}
