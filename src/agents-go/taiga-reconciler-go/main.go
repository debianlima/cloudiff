// Command taiga-reconciler is the Go port of the CloudIFF Python service
// cloudif-taiga-reconciler v0.4.1. It exposes the same HTTP contract on
// TAIGA_RECONCILER_HOST:TAIGA_RECONCILER_PORT and runs the same embedded
// Django scripts through `docker exec` into taiga-back.
//
// This port is a working tree deliverable only: nothing here deploys it,
// changes production units/pointers or removes the Python original.
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"cloudiff.local/agents/taiga-reconciler/internal/config"
	"cloudiff.local/agents/taiga-reconciler/internal/django"
	"cloudiff.local/agents/taiga-reconciler/internal/httpapi"
	"cloudiff.local/agents/taiga-reconciler/internal/reconciler"
)

// version can be overridden at build time with
// -ldflags "-X main.version=..."; the HTTP contract still reports 0.4.1.
var version = reconciler.Version

func main() {
	cfg, err := config.Load()
	if err != nil {
		if errors.Is(err, config.ErrMissingToken) {
			// Same message and exit status as `raise SystemExit('...')`.
			fmt.Fprintln(os.Stderr, "TAIGA_RECONCILER_TOKEN missing")
		} else {
			fmt.Fprintln(os.Stderr, err)
		}
		os.Exit(1)
	}

	runner := &django.DockerRunner{Binary: cfg.DockerBinary, Container: cfg.Container}
	service := reconciler.New(runner, reconciler.Timeouts{
		Reconcile: cfg.ReconcileTimeout,
		Grant:     cfg.GrantTimeout,
		Delete:    cfg.DeleteTimeout,
		Summary:   cfg.SummaryTimeout,
	})
	handler := httpapi.New(service, cfg.Token)

	addr := net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port))
	server := &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
		// No WriteTimeout: a Django subprocess may legitimately take up to
		// 120s, as in Python where no socket timeout is configured.
		MaxHeaderBytes: 64 * 1024,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	serveErr := make(chan error, 1)
	go func() {
		log.Printf("cloudif-taiga-reconciler %s listening on %s", version, addr)
		serveErr <- server.ListenAndServe()
	}()

	select {
	case <-ctx.Done():
		log.Printf("shutdown requested")
	case err := <-serveErr:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("listen failed: %v", err)
			os.Exit(1)
		}
		return
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
	defer cancel()
	if err := server.Shutdown(shutdownCtx); err != nil {
		log.Printf("graceful shutdown failed: %v", err)
		_ = server.Close()
		os.Exit(1)
	}
	<-serveErr
}
