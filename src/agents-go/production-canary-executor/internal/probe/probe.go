// Package probe performs the canary HTTP smoke check.
//
// Python (cloudif-production-canary-executor.py, lines 17-20):
//
//	urllib.request.urlopen('http://' + ip + ':8080/', timeout=10)
//	code = r.status; body = r.read()
//	if code != 200: raise RuntimeError('smoke_failed')
//	return {'status': code, 'sha256': sha256(body), 'size': len(body)}
//
// The Go implementation keeps the same observation (final status after
// redirects, sha256 and size of the body) and the same 10 s timeout.
package probe

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"time"
)

// DefaultPort is the port the canary container is expected to serve.
const DefaultPort = 8080

var (
	// ErrUnexpectedStatus means the target answered 2xx but not 200. The Python
	// original raises RuntimeError('smoke_failed') for that case.
	ErrUnexpectedStatus = errors.New("probe: unexpected status")
	// ErrTimeout means the request exceeded the configured timeout.
	ErrTimeout = errors.New("probe: timeout")
)

// HTTPStatusError mirrors urllib.error.HTTPError: a 4xx/5xx response, which
// urlopen raises before the body is available to the caller.
type HTTPStatusError struct {
	Status int
}

func (e *HTTPStatusError) Error() string {
	return fmt.Sprintf("probe: http status %d", e.Status)
}

// Result is the smoke observation. Field names match the Python dict.
type Result struct {
	Status int    `json:"status"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

// Prober is the port used by the executor service.
type Prober interface {
	Smoke(ctx context.Context, ip string) (Result, error)
}

// Config tunes the HTTP prober.
type Config struct {
	Timeout time.Duration
	Port    int
}

// HTTPProber is the production Prober.
type HTTPProber struct {
	client *http.Client
	port   int
}

// New builds an HTTPProber. Redirects are followed (urllib does the same) and
// no retry is performed: a canary smoke is a single observation.
func New(cfg Config) *HTTPProber {
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	port := cfg.Port
	if port == 0 {
		port = DefaultPort
	}
	return &HTTPProber{
		client: &http.Client{
			Timeout: timeout,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= 10 {
					return errors.New("probe: stopped after 10 redirects")
				}
				return nil
			},
		},
		port: port,
	}
}

// Smoke implements Prober.
func (p *HTTPProber) Smoke(ctx context.Context, ip string) (Result, error) {
	if ip == "" {
		return Result{}, fmt.Errorf("%w: empty address", ErrUnexpectedStatus)
	}
	url := "http://" + net.JoinHostPort(ip, strconv.Itoa(p.port)) + "/"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return Result{}, err
	}
	resp, err := p.client.Do(req)
	if err != nil {
		if isTimeout(err) {
			return Result{}, fmt.Errorf("%w: %v", ErrTimeout, err)
		}
		return Result{}, err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		// Drain a bounded amount so the connection can be reused, then report
		// the HTTP error (urllib raises before reading the body).
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		return Result{}, &HTTPStatusError{Status: resp.StatusCode}
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return Result{}, err
	}
	if resp.StatusCode != http.StatusOK {
		return Result{}, fmt.Errorf("%w: %d", ErrUnexpectedStatus, resp.StatusCode)
	}
	sum := sha256.Sum256(body)
	return Result{Status: resp.StatusCode, SHA256: hex.EncodeToString(sum[:]), Size: int64(len(body))}, nil
}

func isTimeout(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return true
	}
	return false
}
