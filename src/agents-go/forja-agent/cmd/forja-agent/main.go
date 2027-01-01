// Command forja-agent is the Go implementation of the CloudIFF forja-agent.
//
// It preserves the HTTP contract of the legacy Python agent on port 18095:
// same paths, status codes, JSON keys, authentication header and state
// documents. New operational endpoints (/healthz, /readyz, /metrics) are
// additive and documented in CONTRACT.md.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"cloudiff.local/agents/forja-agent/internal/agent"
	"cloudiff.local/agents/forja-agent/internal/config"
	"cloudiff.local/agents/forja-agent/internal/fileops"
	"cloudiff.local/agents/forja-agent/internal/forgejo"
	"cloudiff.local/agents/forja-agent/internal/gitcli"
	"cloudiff.local/agents/forja-agent/internal/httpapi"
	"cloudiff.local/agents/forja-agent/internal/identity"
	"cloudiff.local/agents/forja-agent/internal/komodo"
	"cloudiff.local/agents/forja-agent/internal/obs"
	"cloudiff.local/agents/forja-agent/internal/state"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "forja-agent: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	envFile := os.Getenv("FORJA_ENVFILE")
	if envFile == "" {
		envFile = config.DefaultEnvFile
	}
	var (
		addrFlag     = flag.String("addr", "", "TCP listen address (default from FORJA_AGENT_HOST/PORT)")
		stateFlag    = flag.String("state-dir", "", "project state directory (default from FORJA_STATE_DIR)")
		eventFlag    = flag.String("event-dir", "", "event directory (default from FORJA_EVENT_DIR)")
		artifactFlag = flag.String("artifact-dir", "", "artifact staging directory (default from FORJA_ARTIFACT_STAGE_DIR)")
		fileopsFlag  = flag.String("fileops-dir", "", "FileOps ledger directory (default from FORJA_FILEOPS_DIR)")
		logLevel     = flag.String("log-level", "info", "log level: debug|info|warn|error")
		showVersion  = flag.Bool("version", false, "print version and exit")
		envFlag      = flag.String("env-file", envFile, "environment file (default /etc/cloudif/forja-agent.env)")
	)
	flag.Parse()

	if *showVersion {
		fmt.Printf("forja-agent %s\n", config.Version)
		return nil
	}

	fileEnv, err := config.LoadEnvFile(*envFlag)
	if err != nil {
		return fmt.Errorf("read %s: %w", *envFlag, err)
	}
	cfg, err := config.FromEnv(fileEnv, os.Getenv)
	if err != nil {
		return err
	}
	if *addrFlag != "" {
		cfg.Addr = *addrFlag
	}
	if *stateFlag != "" {
		cfg.StateDir = *stateFlag
	}
	if *eventFlag != "" {
		cfg.EventDir = *eventFlag
	}
	if *artifactFlag != "" {
		cfg.ArtifactDir = *artifactFlag
	}
	if *fileopsFlag != "" {
		cfg.FileopsDir = *fileopsFlag
	}
	if err := cfg.Validate(); err != nil {
		return err
	}

	logger := obs.NewLogger(*logLevel)
	metrics := obs.NewMetrics(config.Version)

	if strings.TrimSpace(cfg.Token) == "" {
		logger.Warn("FORJA_AGENT_TOKEN is empty: every authenticated route will answer 403 invalid_token")
	}

	store, err := state.New(cfg.StateDir, cfg.EventDir)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(cfg.ArtifactDir, 0o750); err != nil {
		return fmt.Errorf("create artifact dir %s: %w", cfg.ArtifactDir, err)
	}
	ledger, err := fileops.New(cfg.FileopsDir, logger)
	if err != nil {
		return err
	}

	forgejoClient := forgejo.New(forgejo.Config{
		BaseURL:   cfg.Forgejo.URL,
		Token:     cfg.Forgejo.Token,
		UserAgent: cfg.UserAgent,
		// The per-request context enforces the route deadline (30s/2min/5min);
		// the client ceiling only exists to stop a stuck socket. The legacy
		// agent used 30s per call and 45-120s for contents writes.
		Timeout: 2 * time.Minute,
	})
	komodoClient := komodo.New(komodo.Config{
		BaseURL:    cfg.Komodo.URL,
		Token:      cfg.Komodo.Token,
		AgentURL:   cfg.Komodo.AgentURL,
		AgentToken: cfg.Komodo.AgentTok,
		UserAgent:  cfg.UserAgent,
		Timeout:    2 * time.Minute,
	})

	var directory identity.Directory
	var provisioner identity.Provisioner
	switch cfg.IdentityMode {
	case "docker-exec":
		directory = identity.DockerExec{Container: cfg.IdentityContainer}
		provisioner = identity.DockerProvisioner{}
	case "rest":
		// The REST adapter needs no docker socket. Membership reconciliation
		// still creates missing Forgejo users through the provisioner, so it
		// keeps the docker-exec provisioner until an admin-API path exists.
		directory = identity.NewREST(identity.RESTConfig{
			BaseURL: cfg.AuthentikURL, Token: cfg.AuthentikToken,
			UserAgent: cfg.UserAgent, Timeout: cfg.AuthentikTimeout,
		})
		provisioner = identity.DockerProvisioner{}
	default:
		directory = identity.Disabled{}
	}

	service := agent.New(agent.Deps{
		Config:        cfg,
		Store:         store,
		Fileops:       ledger,
		Git:           gitcli.Exec{Binary: cfg.GitBinary},
		Repos:         forgejoClient,
		Releases:      forgejoClient,
		Pulls:         forgejoClient,
		Files:         forgejoClient,
		Collaborators: forgejoClient,
		Archives:      forgejoClient,
		Komodo:        komodoClient,
		KomodoAgent:   komodoClient,
		Directory:     directory,
		Provisioner:   provisioner,
		Log:           logger,
		Metrics:       metrics,
	})

	server := httpapi.New(cfg, service, logger, metrics)
	httpServer := &http.Server{
		Addr:              cfg.Addr,
		Handler:           server.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    64 << 10,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	errCh := make(chan error, 1)
	go func() {
		logger.Info("forja-agent listening", "addr", cfg.Addr, "version", config.Version,
			"state_dir", cfg.StateDir, "identity_mode", cfg.IdentityMode)
		if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
	}

	logger.Info("shutdown requested; draining", "timeout", cfg.ShutdownTimeout.String())
	shutdownCtx, cancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
	defer cancel()
	if err := httpServer.Shutdown(shutdownCtx); err != nil {
		logger.Error("graceful shutdown failed", "error", err)
		_ = httpServer.Close()
		return err
	}
	logger.Info("forja-agent stopped")
	return nil
}
