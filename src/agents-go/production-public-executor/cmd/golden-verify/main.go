// Command golden-verify checks a capture directory produced by
// scripts/golden-capture.sh against CONTRACT.md.
package main

import (
	"flag"
	"fmt"
	"os"

	"github.com/debianlima/cloudiff/agents/production-public-executor/internal/golden"
)

func main() {
	dir := flag.String("dir", "", "capture directory (required)")
	mode := flag.String("mode", golden.ModePython, "implementation that produced the capture: python or go")
	quiet := flag.Bool("quiet", false, "print only failures and the summary")
	flag.Parse()
	if *dir == "" {
		fmt.Fprintln(os.Stderr, "usage: golden-verify -dir DIR [-mode python|go] [-quiet]")
		os.Exit(2)
	}
	rep, err := golden.VerifyDir(*dir, *mode)
	if err != nil {
		fmt.Fprintf(os.Stderr, "golden-verify: %v\n", err)
		os.Exit(2)
	}
	passed := 0
	for _, c := range rep.Checks {
		if c.Passed {
			passed++
			if !*quiet {
				fmt.Printf("PASS  %s\n", c.Name)
			}
			continue
		}
		fmt.Printf("FAIL  %s: %s\n", c.Name, c.Detail)
	}
	fmt.Printf("golden mode=%s dir=%s checks=%d pass=%d fail=%d\n",
		rep.Mode, rep.Dir, len(rep.Checks), passed, len(rep.Checks)-passed)
	if !rep.Passed() {
		os.Exit(1)
	}
}
