package preview

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"
)

// HTTPProbe builds the default health prober: request 127.0.0.1:<port><path>
// every second until deadline; any HTTP status below 500 counts as ready, as
// in the reference executor.
func HTTPProbe(deadline time.Duration) func(ctx context.Context, port int, path string) Health {
	if deadline <= 0 {
		deadline = 75 * time.Second
	}
	client := &http.Client{Timeout: 3 * time.Second}
	return func(ctx context.Context, port int, path string) Health {
		end := time.Now().Add(deadline)
		var last any = "not_started"
		for time.Now().Before(end) {
			if ctx.Err() != nil {
				return Health{OK: false, Status: "context_canceled", Path: path}
			}
			request, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d%s", port, path), nil)
			if err != nil {
				last = "request_error"
			} else {
				request.Header.Set("User-Agent", "CloudIFF-preview-health")
				response, err := client.Do(request)
				if err != nil {
					last = "connection_error"
				} else {
					status := response.StatusCode
					_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 4096))
					_ = response.Body.Close()
					if status < 500 {
						return Health{OK: true, Status: status, Path: path}
					}
					last = "http_" + strconv.Itoa(status)
				}
			}
			select {
			case <-time.After(time.Second):
			case <-ctx.Done():
				return Health{OK: false, Status: "context_canceled", Path: path}
			}
		}
		return Health{OK: false, Status: last, Path: path}
	}
}
