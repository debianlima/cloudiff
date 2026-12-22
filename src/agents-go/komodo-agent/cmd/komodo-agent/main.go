// Command komodo-agent is the Go implementation of the CloudIFF komodo-agent
// contract (port 18098). It never touches production by itself: it serves the
// frozen HTTP surface, proxies the executor gateway, and answers explicitly for
// every route that is not ported yet.
package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"syscall"
	"time"

	"cloudiff.local/agents/komodo-agent/internal/api"
	"cloudiff.local/agents/komodo-agent/internal/config"
	"cloudiff.local/agents/komodo-agent/internal/docker"
	"cloudiff.local/agents/komodo-agent/internal/dockerops"
	"cloudiff.local/agents/komodo-agent/internal/forgejo"
	"cloudiff.local/agents/komodo-agent/internal/hostcmd"
	"cloudiff.local/agents/komodo-agent/internal/komodo"
	"cloudiff.local/agents/komodo-agent/internal/obs"
	"cloudiff.local/agents/komodo-agent/internal/state"
	"cloudiff.local/agents/komodo-agent/internal/version"

	_ "github.com/jackc/pgx/v5/stdlib"
)

func main() {
	os.Exit(run())
}

func run() int {
	showVersion := flag.Bool("version", false, "print version and exit")
	checkConfig := flag.Bool("check-config", false, "validate configuration, print a secret-free summary and exit")
	flag.Parse()

	if *showVersion {
		fmt.Printf("komodo-agent %s (contract %s, commit %s)\n", version.Version, version.Contract, version.Commit)
		return 0
	}

	cfg, warnings, err := config.Load()
	if err != nil {
		fmt.Fprintf(os.Stderr, "komodo-agent: configuration error: %v\n", err)
		return 2
	}

	if *checkConfig {
		summary := map[string]any{
			"ok":                 true,
			"version":            version.Version,
			"contract":           version.Contract,
			"bind":               net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port)),
			"auth_mode":          string(cfg.AuthMode),
			"agent_token":        cfg.AgentToken.Configured(),
			"publication_token":  cfg.PublicationToken.Configured(),
			"executor_token":     cfg.ExecutorToken.Configured(),
			"komodo_core_url":    cfg.Komodo.CoreURL,
			"komodo_auth_method": cfg.Komodo.AuthMethod(),
			"state_mode":         string(cfg.State.Mode),
			"state_driver":       cfg.State.Driver,
			"forgejo_url":        cfg.Forgejo.URL,
			"warnings":           warnings,
		}
		if cfg.AuthMode == config.AuthStrict && !cfg.AgentToken.Configured() {
			summary["ok"] = false
			summary["error"] = "KOMODO_AGENT_TOKEN is required in strict mode"
		}
		if cfg.AuthMode == config.AuthCompat {
			summary["ok"] = false
			summary["error"] = "KOMODO_AGENT_AUTH_MODE=compat is not allowed for production cutover; use strict"
		}
		if cfg.Komodo.AuthMethod() == "none" {
			summary["ok"] = false
			summary["error"] = "no Komodo credential configured (KOMODO_API_KEY/SECRET or KOMODO_API_TOKEN)"
		}
		if !cfg.PublicationToken.Configured() {
			summary["ok"] = false
			summary["error"] = "KOMODO_PUBLICATION_TOKEN is required for the admitted cutover set"
		}
		if !cfg.ExecutorToken.Configured() {
			summary["ok"] = false
			summary["error"] = "CLOUDIF_MULTISERVICE_DEPLOYMENT_EXECUTOR_TOKEN is required for the admitted cutover set"
		}
		needsPostgres := cfg.State.Mode == config.StatePostgres ||
			(cfg.State.Mode == config.StateAuto && cfg.State.DSN.Configured())
		if needsPostgres && !slices.Contains(sql.Drivers(), cfg.State.Driver) {
			summary["ok"] = false
			summary["error"] = "postgres driver is not linked into this build: " + cfg.State.Driver
			summary["postgres_driver_linked"] = false
		} else if needsPostgres {
			summary["postgres_driver_linked"] = true
		}
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(summary)
		if summary["ok"] == false {
			return 1
		}
		return 0
	}

	logger := obs.NewLogger(cfg.LogLevel, os.Stdout)
	metrics := obs.NewMetrics()

	for _, w := range warnings {
		logger.Warn("config_warning", "detail", w)
	}

	store, err := state.Open(string(cfg.State.Mode), cfg.State.DSN.Reveal(), cfg.State.Driver, cfg.State.AuditPath)
	if err != nil {
		logger.Error("state_open_failed", "mode", string(cfg.State.Mode), "error", obs.Redact(err.Error()))
		return 3
	}
	defer store.Close()

	dockerClient, derr := docker.NewFromEnv()
	if derr != nil {
		logger.Warn("docker_client_unavailable", "detail", obs.Redact(derr.Error()))
		dockerClient = nil
	}

	komodoClient := komodo.New(cfg.Komodo, metrics)
	forgejoClient := forgejo.New(cfg.Forgejo, metrics)

	hostRunner := hostcmd.Exec{}
	var dockerOps dockerops.DockerOps
	if ops, opsErr := dockerops.NewHost(dockerops.HostOptions{
		Runner: hostRunner,
		Policy: dockerops.DefaultPolicy(),
		Logger: logger,
	}); opsErr != nil {
		logger.Warn("docker_ops_unavailable", "detail", obs.Redact(opsErr.Error()))
	} else {
		dockerOps = ops
	}

	srvAPI := api.New(api.Deps{
		Config:    cfg,
		Logger:    logger,
		Metrics:   metrics,
		Komodo:    komodoClient,
		Forgejo:   forgejoClient,
		Docker:    dockerClient,
		DockerOps: dockerOps,
		Store:     store,
		Host:      hostRunner,
		Warnings:  warnings,
	})

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	srvAPI.StartBackground(ctx)

	httpServer := &http.Server{
		Addr:              net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port)),
		Handler:           srvAPI,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		// No WriteTimeout: the executor proxy legitimately holds responses for
		// up to 20 minutes.
		IdleTimeout:    120 * time.Second,
		MaxHeaderBytes: 1 << 20,
	}

	ln, err := net.Listen("tcp", httpServer.Addr)
	if err != nil {
		logger.Error("listen_failed", "addr", httpServer.Addr, "error", obs.Redact(err.Error()))
		return 4
	}

	logger.Info("agent_started",
		"service", "cloudif-komodo-agent",
		"implementation", "go",
		"version", version.Version,
		"contract", version.Contract,
		"bind", httpServer.Addr,
		"auth_mode", string(cfg.AuthMode),
		"state_mode", store.Mode(),
		"state_authoritative", store.Authoritative(),
		"komodo_auth_method", cfg.Komodo.AuthMethod(),
		"metrics_enabled", cfg.MetricsEnabled,
	)

	errCh := make(chan error, 1)
	go func() {
		if serveErr := httpServer.Serve(ln); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			errCh <- serveErr
		}
	}()

	select {
	case <-ctx.Done():
		logger.Info("shutdown_requested")
	case serveErr := <-errCh:
		logger.Error("serve_failed", "error", obs.Redact(serveErr.Error()))
		_ = store.Close()
		return 5
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), cfg.Limits.ShutdownTimeout)
	defer cancel()
	if err := httpServer.Shutdown(shutdownCtx); err != nil {
		logger.Error("shutdown_incomplete", "error", obs.Redact(err.Error()))
		_ = httpServer.Close()
	}
	logger.Info("agent_stopped")
	return 0
}
