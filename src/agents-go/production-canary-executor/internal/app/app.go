// Package app wires the HTTP server and its graceful shutdown.
package app

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"time"
)

// Config tunes the HTTP server. Defaults follow MIGRATION.md: a deploy can take
// up to MutationTimeout, so WriteTimeout must never be shorter.
type Config struct {
	ReadHeaderTimeout time.Duration
	ReadTimeout       time.Duration
	WriteTimeout      time.Duration
	IdleTimeout       time.Duration
	MaxHeaderBytes    int
	ShutdownTimeout   time.Duration
}

// DefaultConfig returns production-sane timeouts.
func DefaultConfig() Config {
	return Config{
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      150 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    16 << 10,
		ShutdownTimeout:   30 * time.Second,
	}
}

// App owns the http.Server lifecycle.
type App struct {
	cfg     Config
	handler http.Handler
	server  *http.Server
}

// New builds an App around handler.
func New(cfg Config, handler http.Handler) *App {
	d := DefaultConfig()
	if cfg.ReadHeaderTimeout > 0 {
		d.ReadHeaderTimeout = cfg.ReadHeaderTimeout
	}
	if cfg.ReadTimeout > 0 {
		d.ReadTimeout = cfg.ReadTimeout
	}
	if cfg.WriteTimeout > 0 {
		d.WriteTimeout = cfg.WriteTimeout
	}
	if cfg.IdleTimeout > 0 {
		d.IdleTimeout = cfg.IdleTimeout
	}
	if cfg.MaxHeaderBytes > 0 {
		d.MaxHeaderBytes = cfg.MaxHeaderBytes
	}
	if cfg.ShutdownTimeout > 0 {
		d.ShutdownTimeout = cfg.ShutdownTimeout
	}
	return &App{cfg: d, handler: handler}
}

// Handler returns the configured handler (useful in tests).
func (a *App) Handler() http.Handler { return a.handler }

// Run serves on ln until ctx is cancelled, then drains for ShutdownTimeout.
//
// SIGTERM handling lives in cmd: it cancels ctx. Shutdown stops accepting,
// waits for in-flight requests (a deploy in progress finishes and is recorded),
// and returns nil. A second signal is left to the caller, which exits.
func (a *App) Run(ctx context.Context, ln net.Listener) error {
	a.server = &http.Server{
		Handler:           a.handler,
		ReadHeaderTimeout: a.cfg.ReadHeaderTimeout,
		ReadTimeout:       a.cfg.ReadTimeout,
		WriteTimeout:      a.cfg.WriteTimeout,
		IdleTimeout:       a.cfg.IdleTimeout,
		MaxHeaderBytes:    a.cfg.MaxHeaderBytes,
	}
	errCh := make(chan error, 1)
	go func() {
		errCh <- a.server.Serve(ln)
	}()

	select {
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return fmt.Errorf("app: serve: %w", err)
	case <-ctx.Done():
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), a.cfg.ShutdownTimeout)
	defer cancel()
	if err := a.server.Shutdown(shutdownCtx); err != nil {
		// Drain deadline exceeded: close hard so systemd can restart.
		_ = a.server.Close()
		return fmt.Errorf("app: graceful shutdown: %w", err)
	}
	if err := <-errCh; err != nil && !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("app: serve: %w", err)
	}
	return nil
}
