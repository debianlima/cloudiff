// Command labload measures request latency against a base URL and reports
// percentiles. It is the p99 gate for the cutover: it runs from the lab host,
// uses keep-alive connections and never fails the measurement on HTTP errors
// (they are counted separately).
package main

import (
	"crypto/tls"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"sync"
	"time"
)

func main() {
	base := flag.String("url", "http://127.0.0.1:18220/health", "target URL")
	token := flag.String("token", "", "bearer token (empty for unauthenticated routes)")
	concurrency := flag.Int("c", 32, "concurrent workers")
	total := flag.Int("n", 10000, "total requests")
	timeout := flag.Duration("timeout", 30*time.Second, "per-request timeout")
	flag.Parse()

	tr := &http.Transport{
		MaxIdleConns:        *concurrency * 2,
		MaxIdleConnsPerHost: *concurrency * 2,
		IdleConnTimeout:     30 * time.Second,
		TLSClientConfig:     &tls.Config{InsecureSkipVerify: true},
	}
	client := &http.Client{Transport: tr, Timeout: *timeout}

	var (
		mu       sync.Mutex
		latency  = make([]time.Duration, 0, *total)
		statuses = map[int]int{}
		failures int
		slow     int // requests that took longer than one second
	)

	jobs := make(chan int)
	var wg sync.WaitGroup
	start := time.Now()
	for w := 0; w < *concurrency; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range jobs {
				req, err := http.NewRequest(http.MethodGet, *base, nil)
				if err != nil {
					mu.Lock()
					failures++
					mu.Unlock()
					continue
				}
				if *token != "" {
					req.Header.Set("Authorization", "Bearer "+*token)
				}
				t0 := time.Now()
				resp, err := client.Do(req)
				d := time.Since(t0)
				mu.Lock()
				if err != nil {
					failures++
				} else {
					io.Copy(io.Discard, resp.Body)
					resp.Body.Close()
					statuses[resp.StatusCode]++
					latency = append(latency, d)
					if d > time.Second {
						slow++
					}
				}
				mu.Unlock()
			}
		}()
	}
	for i := 0; i < *total; i++ {
		jobs <- i
	}
	close(jobs)
	wg.Wait()
	elapsed := time.Since(start)

	sort.Slice(latency, func(i, j int) bool { return latency[i] < latency[j] })
	pct := func(p float64) time.Duration {
		if len(latency) == 0 {
			return 0
		}
		idx := int(float64(len(latency)-1) * p)
		return latency[idx]
	}
	rps := float64(len(latency)) / elapsed.Seconds()
	fmt.Printf("url=%s concurrency=%d requests=%d ok=%d failures=%d elapsed=%s rps=%.1f\n",
		*base, *concurrency, *total, len(latency), failures, elapsed.Round(time.Millisecond), rps)
	fmt.Printf("p50=%s p90=%s p99=%s p99.9=%s max=%s over_1s=%d (%.2f%%)\n",
		pct(0.50).Round(time.Microsecond), pct(0.90).Round(time.Microsecond),
		pct(0.99).Round(time.Microsecond), pct(0.999).Round(time.Microsecond),
		pct(1).Round(time.Microsecond), slow, 100*float64(slow)/float64(max(1, len(latency))))
	for code, n := range statuses {
		fmt.Printf("status_%d=%d\n", code, n)
	}
	if failures > 0 {
		os.Exit(1)
	}
}
