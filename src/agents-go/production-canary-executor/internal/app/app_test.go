package app

import (
	"context"
	"io"
	"net"
	"net/http"
	"testing"
	"time"
)

func TestRunDrainsInflightRequestsOnCancel(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		<-release
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "done")
	})

	a := New(DefaultConfig(), handler)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := "http://" + ln.Addr().String() + "/"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() { done <- a.Run(ctx, ln) }()

	// Detached client so the request is a real in-flight connection.
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 5 * time.Second}
	respCh := make(chan string, 1)
	go func() {
		resp, err := client.Get(addr)
		if err != nil {
			respCh <- "error: " + err.Error()
			return
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		respCh <- string(raw)
	}()
	<-entered
	cancel()

	select {
	case err := <-done:
		t.Fatalf("Run returned before draining the in-flight request: %v", err)
	case <-time.After(150 * time.Millisecond):
	}

	close(release)
	if got := <-respCh; got != "done" {
		t.Fatalf("in-flight response = %q, want done", got)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after the drain")
	}

	if _, err := client.Get(addr); err == nil {
		t.Fatal("server still accepts connections after shutdown")
	}
}

func TestRunReturnsServeError(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_ = ln.Close()
	a := New(DefaultConfig(), http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	if err := a.Run(context.Background(), ln); err == nil {
		t.Fatal("Run accepted a closed listener")
	}
}

func TestHandlerExposed(t *testing.T) {
	a := New(DefaultConfig(), http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	if a.Handler() == nil {
		t.Fatal("Handler() = nil")
	}
}
