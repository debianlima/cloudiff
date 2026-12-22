// Command artifact-executor serves the CloudIFF artifact build/scan API on the
// legacy port 18216 with the frozen v1 contract plus healthz/readyz/metrics.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/cloudiff/artifact-executor/internal/artifact"
	"github.com/cloudiff/artifact-executor/internal/config"
)

// version is injected at build time with -ldflags "-X main.version=...".
var version = "dev"

func main() {
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(logger)

	options, err := config.Load()
	if err != nil {
		logger.Error("configuration rejected", "error", err)
		os.Exit(2)
	}
	engine, err := artifact.NewEngine(options, artifact.Dependencies{Logger: logger})
	if err != nil {
		logger.Error("engine rejected", "error", err)
		os.Exit(2)
	}

	readHeader, read, write, idle := artifact.ServerTimeouts()
	server := &http.Server{
		Addr:              fmt.Sprintf("%s:%d", options.Bind, options.Port),
		Handler:           engine.Handler(),
		ReadHeaderTimeout: readHeader,
		ReadTimeout:       read,
		WriteTimeout:      write,
		IdleTimeout:       idle,
		MaxHeaderBytes:    16 * 1024,
		ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelWarn),
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	serveErr := make(chan error, 1)
	go func() {
		logger.Info("artifact-executor listening", "addr", server.Addr, "version", version)
		serveErr <- server.ListenAndServe()
	}()

	select {
	case <-ctx.Done():
		logger.Info("shutdown requested")
	case err := <-serveErr:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("serve failed", "error", err)
			os.Exit(1)
		}
		return
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), options.ShutdownTimeout)
	defer cancel()
	if err := server.Shutdown(shutdownCtx); err != nil {
		logger.Error("graceful shutdown failed", "error", err)
		_ = server.Close()
		os.Exit(1)
	}
	select {
	case <-serveErr:
	case <-time.After(2 * time.Second):
	}
	logger.Info("artifact-executor stopped")
}
