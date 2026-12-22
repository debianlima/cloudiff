package probe

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestGetHashesAndSizesBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("hello"))
	}))
	defer srv.Close()

	got, err := New(1024).Get(context.Background(), srv.URL, time.Second)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	sum := sha256.Sum256([]byte("hello"))
	if got.SHA256 != hex.EncodeToString(sum[:]) {
		t.Fatalf("sha = %s", got.SHA256)
	}
	if got.Size != 5 || got.Status != 200 {
		t.Fatalf("unexpected sample: %+v", got)
	}
}

func TestGetReturnsStatusErrorForNon2xx(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "nope", http.StatusBadGateway)
	}))
	defer srv.Close()

	_, err := New(1024).Get(context.Background(), srv.URL, time.Second)
	var se *StatusError
	if !errors.As(err, &se) {
		t.Fatalf("err = %v, want StatusError", err)
	}
	if se.Code != http.StatusBadGateway {
		t.Fatalf("code = %d", se.Code)
	}
}

func TestGetFollowsRedirectLikeUrllib(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("final"))
	}))
	defer target.Close()
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer redirect.Close()

	got, err := New(1024).Get(context.Background(), redirect.URL, time.Second)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Size != 5 {
		t.Fatalf("size = %d", got.Size)
	}
}

func TestGetRejectsOversizedBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("0123456789"))
	}))
	defer srv.Close()

	_, err := New(4).Get(context.Background(), srv.URL, time.Second)
	var bl *BodyTooLargeError
	if !errors.As(err, &bl) {
		t.Fatalf("err = %v, want BodyTooLargeError", err)
	}
}

func TestGetTransportErrorOnClosedServer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	url := srv.URL
	srv.Close()

	_, err := New(1024).Get(context.Background(), url, time.Second)
	var te *TransportError
	if !errors.As(err, &te) {
		t.Fatalf("err = %v, want TransportError", err)
	}
}

func TestGetRespectsTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(200 * time.Millisecond)
		_, _ = w.Write([]byte("late"))
	}))
	defer srv.Close()

	_, err := New(1024).Get(context.Background(), srv.URL, 20*time.Millisecond)
	var te *TransportError
	if !errors.As(err, &te) {
		t.Fatalf("err = %v, want TransportError", err)
	}
}
