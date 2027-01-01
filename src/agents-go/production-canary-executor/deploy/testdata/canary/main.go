// Command canary is the fixture workload used by the Linux/Docker gates.
//
// It is deliberately tiny and runs from `scratch` as uid 65532, so the canary
// executor can be exercised against a real daemon without any shell, package
// manager or writable filesystem in the image. The response body is baked in at
// build time with `-X main.body=...`; two builds with different bodies let the
// gate prove the "content not distinct" rule and the alias move.
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

// body is overridden at link time; keep a value so a plain `go build` works.
var body = "canary-fixture-v0"

func main() {
	// Runtime proof for the gate: the root filesystem must be read-only and the
	// /tmp tmpfs must be writable. The strings are asserted by
	// scripts/host-gate.sh (CLOUDIF_GATE_RUNTIME_PROBE=1); keep them stable.
	if f, err := os.Create("/canary-readonly-probe"); err == nil {
		_ = f.Close()
		log.Fatalf("rootfs_is_readonly=false: writing to / succeeded")
	} else {
		log.Printf("rootfs_is_readonly=true error=%v", err)
	}
	if f, err := os.Create("/tmp/canary-writable-probe"); err != nil {
		log.Fatalf("tmpfs_writable=false: %v", err)
	} else {
		_ = f.Close()
		_ = os.Remove("/tmp/canary-writable-probe")
		log.Printf("tmpfs_writable=true")
	}

	addr := os.Getenv("CANARY_ADDR")
	if addr == "" {
		addr = "0.0.0.0:8080"
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		fmt.Fprint(w, body)
	})
	mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"ok":true}`)
	})

	srv := &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       5 * time.Second,
		WriteTimeout:      5 * time.Second,
		IdleTimeout:       15 * time.Second,
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("canary fixture: %v", err)
	}
}
