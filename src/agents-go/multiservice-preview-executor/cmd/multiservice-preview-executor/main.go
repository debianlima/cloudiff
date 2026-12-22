// Command multiservice-preview-executor runs the Go rewrite of
// cloudif-multiservice-preview-executor on port 18227.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"cloudiff.local/agents/multiservice-preview-executor/internal/config"
	"cloudiff.local/agents/multiservice-preview-executor/internal/dockerapi"
	"cloudiff.local/agents/multiservice-preview-executor/internal/httpapi"
	"cloudiff.local/agents/multiservice-preview-executor/internal/metrics"
	"cloudiff.local/agents/multiservice-preview-executor/internal/preview"
	"cloudiff.local/agents/multiservice-preview-executor/internal/state"
)

const version = "0.1.0-go.1"

func main() {
	// Cutover scripts record the version of the exact binary they install; the
	// flag is operator-facing only and never touches the HTTP contract.
	showVersion := flag.Bool("version", false, "print the executor version and exit")
	flag.Parse()
	if *showVersion {
		fmt.Println("multiservice-preview-executor", version)
		return
	}
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "fatal:", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.LoadEnv()
	if err != nil {
		return err
	}
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo})).
		With("service", "multiservice-preview-executor", "version", version)
	for _, warning := range cfg.Warnings {
		logger.Warn(warning)
	}
	if cfg.Token == "" {
		logger.Warn("CLOUDIF_PREVIEW_EXECUTOR_TOKEN is empty; protected endpoints fail closed with 401")
	}

	eng, err := dockerapi.New(cfg.DockerHost)
	if err != nil {
		return err
	}
	defer func() { _ = eng.Close() }()

	store, err := state.NewFile(cfg.StatePath)
	if err != nil {
		return err
	}
	defer func() { _ = store.Close() }()

	registry := metrics.New(version, func() map[string]int {
		counts, err := store.Counts(context.Background())
		if err != nil {
			return nil
		}
		return counts
	})
	service := preview.New(eng, store, preview.Options{
		ProbeTimeout:  cfg.ProbeTimeout,
		Logger:        logger,
		StrictPayload: cfg.StrictPayload,
		BridgeRoot:    cfg.BridgeRoot,
		OnUnsupportedExtensions: func(fields []string) {
			for _, field := range fields {
				registry.UnsupportedField(field)
			}
			logger.Warn("preview payload carries u47 contract extensions this build does not implement",
				"fields", fields,
				"hint", "set CLOUDIF_PREVIEW_STRICT_PAYLOAD=1 to reject instead of ignoring")
		},
	})
	api := httpapi.New(httpapi.Options{
		Service:              service,
		Store:                store,
		Engine:               eng,
		Token:                cfg.Token,
		Metrics:              registry,
		Logger:               logger,
		Version:              version,
		MaxConcurrentCreates: cfg.MaxConcurrentCreates,
	})

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go service.RunExpiry(ctx, cfg.ExpireInterval, cfg.StateRetention)

	server := &http.Server{
		Addr:              net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port)),
		Handler:           api.Handler(),
		ReadHeaderTimeout: cfg.ReadHeaderTimeout,
		IdleTimeout:       60 * time.Second,
	}

	dockerHost := cfg.DockerHost
	if dockerHost == "" {
		dockerHost = "unix:///var/run/docker.sock"
	}
	logger.Info("listening",
		"host", cfg.Host,
		"port", cfg.Port,
		"state_path", cfg.StatePath,
		"docker_host", dockerHost,
		"bridge_root", cfg.BridgeRoot,
		"max_concurrent_creates", cfg.MaxConcurrentCreates,
		"strict_payload", cfg.StrictPayload,
		"token_configured", cfg.Token != "",
	)

	serverErrors := make(chan error, 1)
	go func() {
		serverErrors <- server.ListenAndServe()
	}()

	select {
	case err := <-serverErrors:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			return fmt.Errorf("http server: %w", err)
		}
		return nil
	case <-ctx.Done():
		logger.Info("shutdown requested")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
		defer cancel()
		if err := server.Shutdown(shutdownCtx); err != nil {
			return fmt.Errorf("http shutdown: %w", err)
		}
		return nil
	}
}
