// Command multiservice-deployment-executor runs the Go port of the CloudIFF
// multiservice deployment executor on port 18230.
//
// It keeps the wire contract of the Python agent (release
// t074-apponly-v2-20261205) and adds /healthz, /readyz and /metrics. No secret
// is logged; the bearer token is read once from the environment.
package main

import (
	"context"
	"crypto/tls"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"cloudiff.local/agents/multiservice-deployment-executor/internal/config"
	"cloudiff.local/agents/multiservice-deployment-executor/internal/dockercmd"
	"cloudiff.local/agents/multiservice-deployment-executor/internal/executor"
	"cloudiff.local/agents/multiservice-deployment-executor/internal/httpapi"
	"cloudiff.local/agents/multiservice-deployment-executor/internal/metrics"
	"cloudiff.local/agents/multiservice-deployment-executor/internal/state"
)

const shutdownGrace = 30 * time.Second

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Getenv, logger); err != nil {
		logger.Error("executor failed", "error", err)
		os.Exit(1)
	}
}

// run wires config -> state -> metrics -> engine -> boot recovery -> HTTP server
// and blocks until ctx is cancelled (SIGINT/SIGTERM in production) or the
// listener fails. It returns nil on a graceful shutdown, so tests can exercise
// the whole boot/shutdown path without spawning a process.
func run(ctx context.Context, getenv func(string) string, logger *slog.Logger) error {
	if logger == nil {
		logger = slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	}
	cfg, err := config.LoadFrom(getenv)
	if err != nil {
		return errors.New("configuration rejected: " + err.Error())
	}
	backend, closeBackend, err := openBackend(ctx, cfg, logger)
	if err != nil {
		return err
	}
	defer closeBackend()

	registry := metrics.New()
	engine := executor.New(cfg, backend, dockercmd.ExecRunner{}, registry)

	startupContext, cancelStartup := context.WithTimeout(ctx, 2*time.Minute)
	previewRecovery := engine.RecoverInterruptedPreviewSnapshots(startupContext)
	reconfigureRecovery := engine.RecoverInterruptedComposeReconfigurations(startupContext)
	cancelStartup()
	logger.Info("startup recovery complete",
		"preview", previewRecovery,
		"reconfigure", reconfigureRecovery,
	)

	api := httpapi.New(cfg, engine, registry, logger)
	server := &http.Server{
		Addr:              cfg.Addr(),
		Handler:           api.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      0, // deploys may legitimately take many minutes
		IdleTimeout:       120 * time.Second,
	}
	if cfg.TLSCert != "" {
		server.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	}

	listener, err := net.Listen("tcp", cfg.Addr())
	if err != nil {
		return errors.New("listen " + cfg.Addr() + ": " + err.Error())
	}
	serveErrors := make(chan error, 1)
	go func() {
		logger.Info("listening", "addr", cfg.Addr(), "state", backend.Mode(), "tls", cfg.TLSCert != "")
		var serveErr error
		if cfg.TLSCert != "" {
			serveErr = server.ServeTLS(listener, cfg.TLSCert, cfg.TLSKey)
		} else {
			serveErr = server.Serve(listener)
		}
		if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			serveErrors <- serveErr
			return
		}
		serveErrors <- nil
	}()

	select {
	case <-ctx.Done():
		logger.Info("shutdown requested", "grace", shutdownGrace.String())
	case serveErr := <-serveErrors:
		if serveErr != nil {
			_ = listener.Close()
			return errors.New("http server failed: " + serveErr.Error())
		}
		return nil
	}

	shutdownContext, cancel := context.WithTimeout(context.Background(), shutdownGrace)
	defer cancel()
	if err := server.Shutdown(shutdownContext); err != nil {
		logger.Error("graceful shutdown failed", "error", err)
		_ = server.Close()
		return errors.New("graceful shutdown: " + err.Error())
	}
	// Wait for Serve to return so the listener is definitely closed.
	if serveErr := <-serveErrors; serveErr != nil {
		return errors.New("http server failed: " + serveErr.Error())
	}
	logger.Info("shutdown complete")
	return nil
}

// openBackend selects the state backend: the shared Postgres schema when a DSN
// is configured, otherwise the atomic JSON document. The DSN itself is never
// logged because it carries the password.
func openBackend(ctx context.Context, cfg config.Config, logger *slog.Logger) (state.Backend, func(), error) {
	if cfg.StateDSN != "" {
		openContext, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		backend, err := state.OpenPostgres(openContext, cfg.StateDSN)
		if err != nil {
			return nil, nil, errors.New("state unavailable: " + err.Error())
		}
		logger.Info("state backend", "mode", backend.Mode())
		return backend, func() { _ = backend.Close() }, nil
	}
	store, err := state.Open(cfg.StatePath)
	if err != nil {
		return nil, nil, errors.New("state unavailable: " + err.Error())
	}
	return store, func() {}, nil
}
