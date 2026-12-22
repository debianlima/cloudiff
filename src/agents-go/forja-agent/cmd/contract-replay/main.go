// Command contract-replay records and replays the read-only HTTP contract.
//
// Recording (against the legacy Python agent, on the host, read-only):
//
//	contract-replay -base http://127.0.0.1:18095 -transcript testdata/contract-readonly.jsonl \
//	    -record /tmp/forja-python-contract.jsonl
//
// Replaying (against the Go agent):
//
//	contract-replay -base http://127.0.0.1:18095 -transcript /tmp/forja-python-contract.jsonl
//
// The token comes from -token, FORJA_AGENT_TOKEN or -token-file; it is never
// written to the transcript. Only GET/HEAD cases are accepted so a recording
// run cannot change production state.
package main

import (
	"context"
	"flag"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"cloudiff.local/agents/forja-agent/internal/replay"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "contract-replay: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	var (
		base       = flag.String("base", "http://127.0.0.1:18095", "base URL of the agent")
		transcript = flag.String("transcript", "testdata/contract-readonly.jsonl", "transcript to replay, or to record when -record is set")
		record     = flag.String("record", "", "write a recorded transcript to this path instead of checking")
		token      = flag.String("token", "", "agent token (default from FORJA_AGENT_TOKEN)")
		tokenFile  = flag.String("token-file", "", "file containing the agent token")
		timeout    = flag.Duration("timeout", 30*time.Second, "per-request timeout")
	)
	flag.Parse()

	cases, err := replay.Load(*transcript)
	if err != nil {
		return err
	}
	agentToken := strings.TrimSpace(*token)
	if agentToken == "" {
		agentToken = strings.TrimSpace(os.Getenv("FORJA_AGENT_TOKEN"))
	}
	if agentToken == "" && *tokenFile != "" {
		raw, err := os.ReadFile(*tokenFile)
		if err != nil {
			return fmt.Errorf("read token file: %w", err)
		}
		agentToken = strings.TrimSpace(string(raw))
	}
	runner := replay.Runner{BaseURL: *base, Token: agentToken, Client: &http.Client{Timeout: *timeout}}
	ctx := context.Background()

	if *record != "" {
		recorded := make([]replay.Case, 0, len(cases))
		for _, item := range cases {
			if item.Method != "GET" && item.Method != "HEAD" {
				return fmt.Errorf("case %q uses %s: only read-only cases can be recorded against a live agent", item.Name, item.Method)
			}
			status, body, err := runner.Do(ctx, item)
			if err != nil {
				return fmt.Errorf("case %q: %w", item.Name, err)
			}
			if status == 403 && item.Auth {
				return fmt.Errorf("case %q: 403; pass the agent token with -token or FORJA_AGENT_TOKEN", item.Name)
			}
			recorded = append(recorded, replay.Record(item, status, body))
			fmt.Printf("RECORD %s -> %d\n", item.Name, status)
		}
		if err := replay.Save(*record, recorded); err != nil {
			return err
		}
		fmt.Printf("wrote %d cases to %s\n", len(recorded), *record)
		return nil
	}

	failures := 0
	for _, item := range cases {
		status, body, err := runner.Do(ctx, item)
		if err != nil {
			failures++
			fmt.Printf("FAIL %s: %v\n", item.Name, err)
			continue
		}
		if err := replay.Check(item, status, body); err != nil {
			failures++
			fmt.Printf("FAIL %s: %v\n", item.Name, err)
			continue
		}
		fmt.Printf("PASS %s (%d)\n", item.Name, status)
	}
	if failures > 0 {
		return fmt.Errorf("%d of %d cases failed", failures, len(cases))
	}
	fmt.Printf("ok: %d cases matched %s\n", len(cases), *base)
	return nil
}
