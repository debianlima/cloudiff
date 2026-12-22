// Lab-only fixture for the real-Docker equivalence harness.
//
// It is the candidate the executors smoke-test: it answers
// GET /__cloudif_health on :8080 with a fixed body, exactly like a
// homologation artifact. It is never shipped to production.
package main

import (
	"log"
	"net/http"
	"os"
	"strconv"
	"time"
)

func main() {
	body := os.Getenv("HEALTH_BODY")
	if body == "" {
		body = `{"ok":true}`
	}
	// SLEEP_SECONDS simulates a slow-starting artifact, used by the
	// shutdown/cancellation scenarios. The contract waits 2 s before the
	// pre-switch smoke, so a value above 2 makes the deploy fail there.
	if raw := os.Getenv("SLEEP_SECONDS"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			time.Sleep(time.Duration(n) * time.Second)
		}
	}
	http.HandleFunc("/__cloudif_health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(body))
	})
	if err := http.ListenAndServe(":8080", nil); err != nil {
		log.Fatal(err)
	}
}
