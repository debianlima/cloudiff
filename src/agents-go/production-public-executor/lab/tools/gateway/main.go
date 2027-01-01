// Command labgateway emulates the CloudIFF publication gateway for the lab:
// it listens on :18150 and proxies every request to the container that holds
// the routing alias, resolving the alias through Docker's embedded DNS exactly
// like the real gateway does.
//
// Control endpoints (used only by the lab scripts):
//
//	GET /__lab/mode?m=normal|stale|slow|fail   set behaviour
//	GET /__lab/status                          JSON snapshot
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

type state struct {
	mode      string
	slowMS    int
	requests  int
	lastError string
}

func main() {
	addr := flag.String("listen", ":18150", "listen address")
	target := flag.String("target", "http://cloudif-production-active:8080", "upstream base URL")
	flag.Parse()

	var mu sync.Mutex
	st := state{mode: "normal", slowMS: 8000}

	// No upstream keep-alive: the alias must be resolved on every request so
	// the gateway routes to the container that holds it right now. A pooled
	// connection would keep serving the pre-switch container and make the
	// executor's digest gate see a stale body (lab artifact, documented).
	client := &http.Client{
		Timeout: 30 * time.Second,
		Transport: &http.Transport{
			DisableKeepAlives:   true,
			MaxIdleConnsPerHost: -1,
			DisableCompression:  true,
		},
	}
	proxy := func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		mode, slow := st.mode, st.slowMS
		st.requests++
		mu.Unlock()

		switch mode {
		case "fail":
			mu.Lock()
			st.lastError = "forced_fail"
			mu.Unlock()
			w.WriteHeader(http.StatusBadGateway)
			fmt.Fprint(w, "lab gateway forced failure\n")
			return
		case "stale":
			mu.Lock()
			st.lastError = "stale_body"
			mu.Unlock()
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			fmt.Fprint(w, "lab-stale-body\n")
			return
		case "slow":
			time.Sleep(time.Duration(slow) * time.Millisecond)
		}

		url := strings.TrimRight(*target, "/") + r.URL.Path
		req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, url, nil)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		resp, err := client.Do(req)
		if err != nil {
			mu.Lock()
			st.lastError = err.Error()
			mu.Unlock()
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(resp.StatusCode)
		w.Write(body)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/__lab/mode", func(w http.ResponseWriter, r *http.Request) {
		m := r.URL.Query().Get("m")
		switch m {
		case "normal", "stale", "slow", "fail":
		default:
			http.Error(w, "mode must be normal|stale|slow|fail", http.StatusBadRequest)
			return
		}
		mu.Lock()
		st.mode = m
		if raw := r.URL.Query().Get("ms"); raw != "" {
			if n, err := strconv.Atoi(raw); err == nil {
				st.slowMS = n
			}
		}
		cur := st.mode
		slow := st.slowMS
		mu.Unlock()
		fmt.Fprintf(w, "mode=%s slow_ms=%d\n", cur, slow)
	})
	mux.HandleFunc("/__lab/status", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"mode":       st.mode,
			"slow_ms":    st.slowMS,
			"requests":   st.requests,
			"last_error": st.lastError,
			"target":     *target,
			"pid":        os.Getpid(),
		})
	})
	mux.HandleFunc("/", proxy)

	log.Printf("labgateway listening on %s -> %s", *addr, *target)
	srv := &http.Server{Addr: *addr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	if err := srv.ListenAndServe(); err != nil {
		log.Fatal(err)
	}
}
