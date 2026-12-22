// Command labweb is the lab candidate image: a non-root HTTP server on :8080
// that returns one fixed body. It exists so the executor's hardened
// docker create, internal digest probe and alias switch can be exercised
// against a real daemon.
package main

import (
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"time"
)

func main() {
	addr := flag.String("listen", ":8080", "listen address")
	flag.Parse()

	body := os.Getenv("LAB_BODY")
	if body == "" {
		body = "lab-body\n"
	}
	// A start delay makes the internal probe fail while the container is up,
	// which is how the deploy-revert path is driven.
	if raw := os.Getenv("LAB_START_DELAY_MS"); raw != "" {
		if d, err := time.ParseDuration(raw + "ms"); err == nil {
			time.Sleep(d)
		}
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		fmt.Fprint(w, body)
	})
	log.Printf("labweb listening on %s (uid=%d, body=%q)", *addr, os.Getuid(), body)
	srv := &http.Server{Addr: *addr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	if err := srv.ListenAndServe(); err != nil {
		log.Fatal(err)
	}
}
