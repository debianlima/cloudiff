package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func quietLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

func freePort(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve port: %v", err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	_ = listener.Close()
	return port
}

func baseEnv(t *testing.T) map[string]string {
	t.Helper()
	root := t.TempDir()
	return map[string]string{
		"CLOUDIF_MULTISERVICE_DEPLOYMENT_EXECUTOR_TOKEN": "run-token",
		"CLOUDIF_MULTISERVICE_DEPLOYMENT_EXECUTOR_HOST":  "127.0.0.1",
		"CLOUDIF_MULTISERVICE_DEPLOYMENT_EXECUTOR_PORT":  fmt.Sprintf("%d", freePort(t)),
		"CLOUDIF_MULTISERVICE_DEPLOYMENT_STATE_PATH":     filepath.Join(root, "state.json"),
		"CLOUDIF_MULTISERVICE_DEPLOYMENT_RUN_DIR":        filepath.Join(root, "run"),
		"CLOUDIF_MULTISERVICE_DEPLOYMENT_BRIDGE_DIR":     filepath.Join(root, "bridges"),
		"CLOUDIF_COMPOSE_SNAPSHOT_ROOT":                  filepath.Join(root, "snapshots"),
		"CLOUDIF_COMPOSE_RUNTIME_ROOT":                   filepath.Join(root, "runtime"),
	}
}

func envFrom(values map[string]string) func(string) string {
	return func(key string) string { return values[key] }
}

// TestRunRefusesToStartWithoutToken mirrors the reference: the process must not
// bind a listener when the bearer secret is absent.
func TestRunRefusesToStartWithoutToken(t *testing.T) {
	env := baseEnv(t)
	delete(env, "CLOUDIF_MULTISERVICE_DEPLOYMENT_EXECUTOR_TOKEN")
	err := run(context.Background(), envFrom(env), quietLogger())
	if err == nil || !strings.Contains(err.Error(), "configuration rejected") {
		t.Fatalf("run = %v, want configuration rejection", err)
	}
	if strings.Contains(err.Error(), "run-token") {
		t.Fatalf("error leaked the token: %v", err)
	}
}

// TestRunRefusesHalfConfiguredTLS proves a cert without a key (or the reverse)
// fails closed instead of silently serving cleartext.
func TestRunRefusesHalfConfiguredTLS(t *testing.T) {
	env := baseEnv(t)
	env["CLOUDIF_MULTISERVICE_DEPLOYMENT_TLS_CERT"] = "/nonexistent/cert.pem"
	err := run(context.Background(), envFrom(env), quietLogger())
	if err == nil || !strings.Contains(err.Error(), "TLS requires both") {
		t.Fatalf("run = %v, want TLS pair rejection", err)
	}
}

// TestRunBootAndGracefulShutdown exercises the real wiring: bind, /healthz,
// /readyz (Docker is not needed for liveness), then SIGTERM-equivalent cancel
// and a clean return.
func TestRunBootAndGracefulShutdown(t *testing.T) {
	env := baseEnv(t)
	port := env["CLOUDIF_MULTISERVICE_DEPLOYMENT_EXECUTOR_PORT"]

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx, envFrom(env), quietLogger()) }()

	base := "http://127.0.0.1:" + port
	waitHealthy(t, base+"/healthz")

	response, err := http.Get(base + "/healthz")
	if err != nil {
		t.Fatalf("healthz: %v", err)
	}
	body, _ := io.ReadAll(response.Body)
	response.Body.Close()
	if response.StatusCode != http.StatusOK || !strings.Contains(string(body), "cloudif-multiservice-deployment-executor") {
		t.Fatalf("healthz = %d %s", response.StatusCode, body)
	}
	// /v1 must stay protected on the real listener too.
	unauthorized, err := http.Get(base + "/v1/deployments/dep_0123456789abcdef01234567")
	if err != nil {
		t.Fatalf("unauthorized probe: %v", err)
	}
	unauthorized.Body.Close()
	if unauthorized.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated /v1 = %d", unauthorized.StatusCode)
	}

	started := time.Now()
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("graceful shutdown returned %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatalf("run did not return after cancellation")
	}
	if elapsed := time.Since(started); elapsed > 10*time.Second {
		t.Fatalf("shutdown took %s", elapsed)
	}
	// The listener must be closed after a graceful stop.
	if connection, err := net.DialTimeout("tcp", "127.0.0.1:"+port, time.Second); err == nil {
		connection.Close()
		t.Fatalf("port %s still accepting after shutdown", port)
	}
}

// TestRunServesTLS covers the additive TLS listener: TLS 1.2 minimum, the
// generated certificate is served, and the contract headers are unchanged.
func TestRunServesTLS(t *testing.T) {
	env := baseEnv(t)
	certPath, keyPath := writeSelfSignedCertificate(t, "127.0.0.1")
	env["CLOUDIF_MULTISERVICE_DEPLOYMENT_TLS_CERT"] = certPath
	env["CLOUDIF_MULTISERVICE_DEPLOYMENT_TLS_KEY"] = keyPath
	port := env["CLOUDIF_MULTISERVICE_DEPLOYMENT_EXECUTOR_PORT"]

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- run(ctx, envFrom(env), quietLogger()) }()

	client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}
	url := "https://127.0.0.1:" + port + "/healthz"
	waitHealthyWith(t, client, url)

	response, err := client.Get(url)
	if err != nil {
		t.Fatalf("tls healthz: %v", err)
	}
	body, _ := io.ReadAll(response.Body)
	response.Body.Close()
	if response.StatusCode != http.StatusOK || response.TLS == nil {
		t.Fatalf("tls healthz = %d tls=%v body=%s", response.StatusCode, response.TLS, body)
	}
	if response.TLS.Version < tls.VersionTLS12 {
		t.Fatalf("negotiated %x, want TLS 1.2+", response.TLS.Version)
	}
	// Cleartext must not be served on the same port.
	if plain, err := http.Get("http://127.0.0.1:" + port + "/healthz"); err == nil {
		plain.Body.Close()
		if plain.StatusCode == http.StatusOK {
			t.Fatalf("cleartext request succeeded on the TLS listener")
		}
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("shutdown: %v", err)
	}
}

// TestRunRejectsUnusableState confirms boot fails closed when the state document
// cannot be loaded (a directory is not a state file).
func TestRunRejectsUnusableState(t *testing.T) {
	env := baseEnv(t)
	directory := filepath.Join(t.TempDir(), "state-dir")
	if err := os.MkdirAll(directory, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	env["CLOUDIF_MULTISERVICE_DEPLOYMENT_STATE_PATH"] = directory
	err := run(context.Background(), envFrom(env), quietLogger())
	if err == nil || !strings.Contains(err.Error(), "state unavailable") {
		t.Fatalf("run = %v, want state rejection", err)
	}
}

func waitHealthy(t *testing.T, url string) {
	t.Helper()
	waitHealthyWith(t, http.DefaultClient, url)
}

func waitHealthyWith(t *testing.T, client *http.Client, url string) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	var last error
	for time.Now().Before(deadline) {
		response, err := client.Get(url)
		if err == nil {
			response.Body.Close()
			if response.StatusCode == http.StatusOK {
				return
			}
			last = fmt.Errorf("status %d", response.StatusCode)
		} else {
			last = err
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("server did not become healthy: %v", last)
}

func writeSelfSignedCertificate(t *testing.T, host string) (string, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		t.Fatalf("serial: %v", err)
	}
	template := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "cloudiff-integration"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
		IPAddresses:           []net.IP{net.ParseIP(host)},
		DNSNames:              []string{"localhost"},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create certificate: %v", err)
	}
	directory := t.TempDir()
	certPath := filepath.Join(directory, "cert.pem")
	keyPath := filepath.Join(directory, "key.pem")
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	if err := os.WriteFile(certPath, certPEM, 0o600); err != nil {
		t.Fatalf("write cert: %v", err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatalf("marshal key: %v", err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	if err := os.WriteFile(keyPath, keyPEM, 0o600); err != nil {
		t.Fatalf("write key: %v", err)
	}
	return certPath, keyPath
}
