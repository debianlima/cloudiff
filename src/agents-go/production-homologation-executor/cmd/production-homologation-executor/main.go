// Command production-homologation-executor runs the CloudIFF disposable
// homologation executor. It is a drop-in replacement for
// cloudif-production-homologation-executor.py on port 18217.
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"cloudiff.dev/agents/production-homologation-executor/internal/cli"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := cli.Run(ctx, os.Args[1:], cli.Options{}); err != nil {
		fmt.Fprintf(os.Stderr, "production-homologation-executor: %v\n", err)
		os.Exit(1)
	}
}
