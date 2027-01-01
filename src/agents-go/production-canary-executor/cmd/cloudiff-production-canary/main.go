// Command cloudiff-production-canary is the Go replacement for
// cloudif-production-canary-executor.py on forja:18219.
package main

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/signal"
	"syscall"
	"time"

	"cloudiff.local/production-canary-executor/internal/app"
	"cloudiff.local/production-canary-executor/internal/config"
	"cloudiff.local/production-canary-executor/internal/dockerx"
	"cloudiff.local/production-canary-executor/internal/executor"
	"cloudiff.local/production-canary-executor/internal/httpapi"
	"cloudiff.local/production-canary-executor/internal/logging"
	"cloudiff.local/production-canary-executor/internal/metrics"
	"cloudiff.local/production-canary-executor/internal/probe"
	"cloudiff.local/production-canary-executor/internal/state"
	"cloudiff.local/production-canary-executor/internal/version"
)

func main() {
	if len(os.Args) > 1 && (os.Args[1] == "-reconcile" || os.Args[1] == "--reconcile") {
		os.Exit(runReconcile(os.Args[2:]))
	}
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "cloudiff-production-canary: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.FromEnv(os.Getenv)
	if err != nil {
		return err
	}
	logger := logging.New(cfg.LogLevel, os.Stderr)
	executorCfg := executor.DefaultConfig()
	executorCfg.Slug = cfg.Slug
	executorCfg.Network = cfg.Network
	executorCfg.Alias = cfg.Alias
	executorCfg.SettleDelay = cfg.SettleDelay
	executorCfg.LockWait = cfg.LockWait
	executorCfg.MutationTimeout = cfg.MutationTimeout
	executorCfg.ProbeTimeout = cfg.ProbeTimeout

	engineClient, err := dockerx.New(cfg.DockerHost)
	if err != nil {
		return err
	}
	store, err := state.Open(cfg.StatePath)
	if err != nil {
		return err
	}
	prober := probe.New(probe.Config{Timeout: cfg.ProbeTimeout})
	registry := metrics.New(version.Version)

	svc, err := executor.New(executorCfg, executor.Deps{
		Engine:  engineClient,
		Prober:  prober,
		Store:   store,
		Metrics: registry,
		Logger:  logger,
	})
	if err != nil {
		return err
	}
	handler, err := httpapi.New(httpapi.Config{
		Token:        cfg.Token,
		MaxBodyBytes: cfg.MaxBodyBytes,
		ReadyTimeout: cfg.ReadyTimeout,
	}, httpapi.Deps{
		Service: svc,
		Store:   store,
		Engine:  engineClient,
		Metrics: registry,
		Logger:  logger,
	})
	if err != nil {
		return err
	}

	ln, err := net.Listen("tcp", cfg.Addr())
	if err != nil {
		return fmt.Errorf("listen %s: %w", cfg.Addr(), err)
	}

	startup := []any{
		"service", version.ServiceName,
		"version", version.Version,
		"commit", version.Commit,
		"addr", cfg.Addr(),
		"slug", cfg.Slug,
		"network", cfg.Network,
		"alias", cfg.Alias,
		"state", cfg.StatePath,
		"docker_host", cfg.DockerHost,
		"token_configured", cfg.Token != "",
	}
	if cfg.Token == "" {
		logger.Warn("CLOUDIF_PRODUCTION_CANARY_TOKEN is empty: every authenticated route will answer 401 (fail-closed)", startup...)
	} else {
		logger.Info("starting", startup...)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	runApp := app.New(app.Config{
		ReadHeaderTimeout: cfg.ReadHeaderTimeout,
		ReadTimeout:       cfg.ReadTimeout,
		WriteTimeout:      cfg.WriteTimeout,
		IdleTimeout:       cfg.IdleTimeout,
		MaxHeaderBytes:    cfg.MaxHeaderBytes,
		ShutdownTimeout:   cfg.ShutdownTimeout,
	}, handler)

	started := time.Now()
	done := make(chan error, 1)
	go func() { done <- runApp.Run(ctx, ln) }()

	// Run returns after the drain; log it before returning so journald has the
	// closing line even when the process exits immediately afterwards.
	err = <-done
	if err != nil {
		logger.Error("stopped_with_error", "error", logging.Redact(err.Error()))
		return err
	}
	logger.Info("stopped", "service", version.ServiceName, "uptime_seconds", time.Since(started).Seconds())
	return nil
}
