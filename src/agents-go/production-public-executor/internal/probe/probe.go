// Package probe performs the internal and external HTTP health checks required
// by the blue-green switch. Errors are typed so the HTTP layer can reproduce
// the Python executor's error names (HTTPError, URLError).
package probe

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"
)

// Sample is the body digest returned by the Python `smoke` and `external`
// helpers: status, sha256 and size.
type Sample struct {
	Status int    `json:"status"`
	SHA256 string `json:"sha256"`
	Size   int    `json:"size"`
}

// StatusError is returned for non-2xx responses, matching urllib's HTTPError.
type StatusError struct {
	Code int
}

func (e *StatusError) Error() string { return fmt.Sprintf("unexpected HTTP status %d", e.Code) }

// TransportError is returned when the request cannot be completed, matching
// urllib's URLError.
type TransportError struct {
	Err error
}

func (e *TransportError) Error() string { return "http transport: " + e.Err.Error() }
func (e *TransportError) Unwrap() error { return e.Err }

// BodyTooLargeError is a hardening limit absent from the Python version.
type BodyTooLargeError struct {
	Limit int64
}

func (e *BodyTooLargeError) Error() string {
	return fmt.Sprintf("response body exceeds %d bytes", e.Limit)
}

// Prober probes one URL. timeout is applied inside Get.
type Prober interface {
	Get(ctx context.Context, rawURL string, timeout time.Duration) (Sample, error)
}

// HTTPProber is the production Prober.
type HTTPProber struct {
	Client  *http.Client
	MaxBody int64
}

// New returns a prober with redirects enabled (urllib behaviour), automatic
// compression disabled (so hashes cover the bytes on the wire) and a bounded
// body.
func New(maxBody int64) *HTTPProber {
	if maxBody <= 0 {
		maxBody = 32 << 20
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DisableCompression = true
	transport.MaxIdleConns = 8
	transport.MaxIdleConnsPerHost = 2
	transport.IdleConnTimeout = 60 * time.Second
	return &HTTPProber{
		Client: &http.Client{
			Transport: transport,
			// Match urllib's default redirect policy (up to 10).
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= 10 {
					return errors.New("stopped after 10 redirects")
				}
				return nil
			},
		},
		MaxBody: maxBody,
	}
}

// Get requests rawURL and hashes the body. Non-2xx responses produce
// StatusError, as urllib raises HTTPError before the caller can inspect the
// status.
func (p *HTTPProber) Get(ctx context.Context, rawURL string, timeout time.Duration) (Sample, error) {
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return Sample{}, &TransportError{Err: err}
	}
	req.Header.Set("User-Agent", "cloudif-production-public-executor-go/1")
	resp, err := p.Client.Do(req)
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return Sample{}, &TransportError{Err: fmt.Errorf("timeout: %w", ctx.Err())}
		}
		return Sample{}, &TransportError{Err: err}
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return Sample{}, &StatusError{Code: resp.StatusCode}
	}
	limit := p.MaxBody
	if limit <= 0 {
		limit = 32 << 20
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return Sample{}, &TransportError{Err: err}
	}
	if int64(len(body)) > limit {
		return Sample{}, &BodyTooLargeError{Limit: limit}
	}
	sum := sha256.Sum256(body)
	return Sample{Status: resp.StatusCode, SHA256: hex.EncodeToString(sum[:]), Size: len(body)}, nil
}
