package preview_test

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"cloudiff.local/agents/multiservice-preview-executor/internal/preview"
)

// backendPort lives in service_test.go: same package, same helper.

func TestHTTPProbeAcceptsStatusBelow500(t *testing.T) {
	seen := make(chan string, 1)
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen <- r.URL.Path + "|" + r.Header.Get("User-Agent")
		w.WriteHeader(http.StatusNotFound)
	}))
	defer backend.Close()

	health := preview.HTTPProbe(2*time.Second)(context.Background(), backendPort(t, backend.URL), "/health")
	if !health.OK || health.Status != http.StatusNotFound || health.Path != "/health" {
		t.Fatalf("404 must count as ready: %+v", health)
	}
	select {
	case got := <-seen:
		if got != "/health|CloudIFF-preview-health" {
			t.Fatalf("unexpected probe request: %q", got)
		}
	default:
		t.Fatalf("backend was never probed")
	}
}

func TestHTTPProbeReportsLastServerErrorAfterDeadline(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer backend.Close()

	health := preview.HTTPProbe(50*time.Millisecond)(context.Background(), backendPort(t, backend.URL), "/")
	if health.OK || health.Status != "http_503" || health.Path != "/" {
		t.Fatalf("503 must never be ready: %+v", health)
	}
}

func TestHTTPProbeReportsConnectionError(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	if err := listener.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	health := preview.HTTPProbe(50*time.Millisecond)(context.Background(), port, "/")
	if health.OK || health.Status != "connection_error" {
		t.Fatalf("closed port must report connection_error: %+v", health)
	}
}

func TestHTTPProbeHonorsCanceledContext(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer backend.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	health := preview.HTTPProbe(time.Second)(ctx, backendPort(t, backend.URL), "/")
	if health.OK || health.Status != "context_canceled" {
		t.Fatalf("canceled context must abort the probe: %+v", health)
	}
}
