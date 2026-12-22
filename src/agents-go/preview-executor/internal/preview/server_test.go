package preview

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"
)

func TestNewServerRejectsInvalidConfig(t *testing.T) {
	cfg := testConfig()
	cfg.Addr = "bad"
	if _, err := NewServer(cfg, discardLogger()); err == nil {
		t.Fatal("expected config error")
	}
}

func TestNewServerWiring(t *testing.T) {
	stub := newDockerStub()
	dockerSrv := httptest.NewServer(stub)
	defer dockerSrv.Close()

	cfg := testConfig()
	cfg.DockerEndpoint = dockerSrv.URL
	cfg.StateFile = filepath.Join(t.TempDir(), "previews.json")

	server, err := NewServer(cfg, discardLogger())
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	if server.Handler() == nil || server.Service() == nil {
		t.Fatal("server wiring incomplete")
	}

	recorder := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/readyz", nil)
	server.Handler().ServeHTTP(recorder, req)
	if recorder.Code != http.StatusOK {
		t.Fatalf("readyz status = %d body %s", recorder.Code, recorder.Body.String())
	}
}

func TestServerRunGracefulShutdown(t *testing.T) {
	stub := newDockerStub()
	dockerSrv := httptest.NewServer(stub)
	defer dockerSrv.Close()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("pick port: %v", err)
	}
	addr := listener.Addr().String()
	listener.Close()

	cfg := testConfig()
	cfg.Addr = addr
	cfg.DockerEndpoint = dockerSrv.URL
	cfg.StateFile = filepath.Join(t.TempDir(), "previews.json")
	cfg.ShutdownTimeout = 5 * time.Second

	server, err := NewServer(cfg, discardLogger())
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- server.Run(ctx) }()

	client := &http.Client{Timeout: time.Second}
	deadline := time.Now().Add(3 * time.Second)
	healthy := false
	for time.Now().Before(deadline) {
		resp, err := client.Get("http://" + addr + "/healthz")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				healthy = true
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !healthy {
		cancel()
		t.Fatal("server never became healthy")
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run returned %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("graceful shutdown timed out")
	}
}
