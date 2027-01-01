package preview

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"
)

// Server assembles configuration, state, the Docker client and HTTP serving.
type Server struct {
	cfg     Config
	log     *slog.Logger
	metrics *Metrics
	service *Service
	handler http.Handler
	http    *http.Server
}

// NewServer validates cfg and builds every dependency. It does not listen;
// Run owns the listener and graceful shutdown.
func NewServer(cfg Config, logger *slog.Logger) (*Server, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if logger == nil {
		logger = slog.Default()
	}

	docker, err := NewDockerAPI(cfg.DockerEndpoint, cfg.DockerQueryTimeout, cfg.DockerCreateTimeout)
	if err != nil {
		return nil, err
	}
	store, err := OpenStore(cfg.StateFile)
	if err != nil {
		return nil, err
	}
	metrics := newMetrics()
	service := NewService(cfg, docker, store, metrics, logger)

	s := &Server{
		cfg:     cfg,
		log:     logger,
		metrics: metrics,
		service: service,
		handler: newHandler(cfg, service, metrics, logger),
	}
	s.http = &http.Server{
		Addr:              cfg.Addr,
		Handler:           s.handler,
		ReadHeaderTimeout: cfg.ReadHeaderTimeout,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      2*cfg.DockerCreateTimeout + 10*time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}
	return s, nil
}

// Handler exposes the HTTP handler for tests and for embedding.
func (s *Server) Handler() http.Handler { return s.handler }

// Service exposes the use cases for tests and for tooling.
func (s *Server) Service() *Service { return s.service }

// Run listens until ctx is canceled, then drains in-flight requests for the
// configured shutdown timeout.
func (s *Server) Run(ctx context.Context) error {
	errCh := make(chan error, 1)
	go func() {
		err := s.http.ListenAndServe()
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		errCh <- err
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		s.log.Info("shutdown requested", "timeout", s.cfg.ShutdownTimeout.String())
		shutdownCtx, cancel := context.WithTimeout(context.Background(), s.cfg.ShutdownTimeout)
		defer cancel()
		if err := s.http.Shutdown(shutdownCtx); err != nil {
			_ = s.http.Close()
			return fmt.Errorf("preview: graceful shutdown: %w", err)
		}
		return nil
	}
}
