package probe

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

func serverPort(t *testing.T, srv *httptest.Server) string {
	t.Helper()
	_, port, err := net.SplitHostPort(strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatalf("split: %v", err)
	}
	return port
}

func TestSmokeHashesBodyAndStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			t.Errorf("path = %q", r.URL.Path)
		}
		_, _ = w.Write([]byte("canary-body"))
	}))
	defer srv.Close()
	port, _ := strconv.Atoi(serverPort(t, srv))

	p := New(Config{Timeout: time.Second, Port: port})
	res, err := p.Smoke(context.Background(), "127.0.0.1")
	if err != nil {
		t.Fatalf("Smoke: %v", err)
	}
	sum := sha256.Sum256([]byte("canary-body"))
	if res.Status != 200 || res.SHA256 != hex.EncodeToString(sum[:]) || res.Size != 11 {
		t.Fatalf("result = %+v", res)
	}
}

func TestSmokeFollowsRedirects(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/final", http.StatusFound)
	})
	mux.HandleFunc("/final", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("ok"))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	port, _ := strconv.Atoi(serverPort(t, srv))
	res, err := New(Config{Timeout: time.Second, Port: port}).Smoke(context.Background(), "127.0.0.1")
	if err != nil {
		t.Fatalf("Smoke: %v", err)
	}
	if res.Status != 200 || res.Size != 2 {
		t.Fatalf("result = %+v", res)
	}
}

func TestSmokeHTTPErrorOn5xx(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte("bad"))
	}))
	defer srv.Close()
	port, _ := strconv.Atoi(serverPort(t, srv))
	_, err := New(Config{Timeout: time.Second, Port: port}).Smoke(context.Background(), "127.0.0.1")
	var hs *HTTPStatusError
	if !errors.As(err, &hs) || hs.Status != 502 {
		t.Fatalf("err = %v, want HTTPStatusError 502", err)
	}
}

func TestSmokeUnexpectedStatusOnNon200Success(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	port, _ := strconv.Atoi(serverPort(t, srv))
	_, err := New(Config{Timeout: time.Second, Port: port}).Smoke(context.Background(), "127.0.0.1")
	if !errors.Is(err, ErrUnexpectedStatus) {
		t.Fatalf("err = %v, want ErrUnexpectedStatus", err)
	}
}

func TestSmokeTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(300 * time.Millisecond)
		_, _ = w.Write([]byte("late"))
	}))
	defer srv.Close()
	port, _ := strconv.Atoi(serverPort(t, srv))
	_, err := New(Config{Timeout: 30 * time.Millisecond, Port: port}).Smoke(context.Background(), "127.0.0.1")
	if !errors.Is(err, ErrTimeout) {
		t.Fatalf("err = %v, want ErrTimeout", err)
	}
}

func TestSmokeConnectionRefused(t *testing.T) {
	// Grab a free port and close it so nothing is listening.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	_, err = New(Config{Timeout: 500 * time.Millisecond, Port: port}).Smoke(context.Background(), "127.0.0.1")
	if err == nil {
		t.Fatal("Smoke reached a closed port")
	}
}
