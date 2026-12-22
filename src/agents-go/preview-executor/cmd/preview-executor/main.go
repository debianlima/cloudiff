// Command preview-executor runs the CloudIFF preview executor or imports the
// legacy SQLite state into the Go JSON state file. It is the Go replacement
// for cloudif-preview-executor.py: same port, routes and JSON bodies.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"syscall"
	"time"

	"cloudiff.local/agents/preview-executor/internal/preview"
	"cloudiff.local/agents/preview-executor/internal/shadow"
)

func main() {
	os.Exit(run(os.Args[1:], os.Getenv))
}

func run(args []string, getenv func(string) string) int {
	// Logs go to stderr so command output (import summaries, gate reports)
	// stays machine-readable on stdout. systemd captures both into the journal.
	logger := slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(logger)

	cfg, err := preview.ConfigFromEnv(getenv)
	if err != nil {
		logger.Error("configuration rejected", "error", err.Error())
		return 2
	}

	fs := flag.NewFlagSet("preview-executor", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	cfg.RegisterFlags(fs)
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: preview-executor [flags] [serve|import-legacy]")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return 2
	}

	command := "serve"
	if rest := fs.Args(); len(rest) > 0 {
		command = rest[0]
	}
	switch command {
	case "serve":
		return serve(cfg, logger)
	case "import-legacy":
		return importLegacy(fs.Args()[1:], logger)
	case "shadow":
		return runShadow(fs.Args()[1:], getenv, logger)
	case "shadow-gate":
		return runShadowGate(fs.Args()[1:], logger)
	case "version":
		fmt.Printf("preview-executor %s %s/%s %s\n", preview.Version, runtime.GOOS, runtime.GOARCH, runtime.Version())
		return 0
	default:
		fmt.Fprintf(os.Stderr, "preview-executor: unknown command %q\n", command)
		fs.Usage()
		return 2
	}
}

func serve(cfg preview.Config, logger *slog.Logger) int {
	if err := cfg.Validate(); err != nil {
		logger.Error("configuration rejected", "error", err.Error())
		return 2
	}
	if cfg.Token == "" {
		logger.Warn("no bearer token configured: every protected route will answer 401",
			"env", "CLOUDIF_PREVIEW_EXECUTOR_TOKEN")
	}
	if cfg.StateFile == "" {
		logger.Warn("no state file configured: idempotency is memory-only until restart",
			"env", "CLOUDIFF_PREVIEW_EXECUTOR_STATE_FILE")
	}

	server, err := preview.NewServer(cfg, logger)
	if err != nil {
		logger.Error("server setup failed", "error", err.Error())
		return 1
	}

	logger.Info("preview executor starting",
		"addr", cfg.Addr,
		"service", preview.ServiceName,
		"version", preview.Version,
		"network", cfg.Network,
		"public_base_url", cfg.PublicBaseURL,
		"docker_endpoint", cfg.DockerEndpoint,
		"state_file", cfg.StateFile,
		"projects", len(cfg.Projects),
		"max_concurrent_previews", cfg.MaxConcurrentPreviews,
		"token_configured", cfg.Token != "",
	)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := server.Run(ctx); err != nil && !errors.Is(err, http.ErrServerClosed) {
		logger.Error("server stopped", "error", err.Error())
		return 1
	}
	logger.Info("preview executor stopped")
	return 0
}

func importLegacy(args []string, logger *slog.Logger) int {
	fs := flag.NewFlagSet("import-legacy", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	from := fs.String("from", "", "JSON array exported with: sqlite3 -json DB 'select * from previews;'")
	state := fs.String("state", "", "destination JSON state file (required unless -dry-run)")
	dryRun := fs.Bool("dry-run", false, "validate the export without writing state")
	merge := fs.Bool("merge", false, "allow importing into a non-empty state file")
	expect := fs.Int("expect", 0, "fail unless the export has exactly this many rows (0 = no check)")
	asJSON := fs.Bool("json", false, "print the import summary as one JSON object")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *from == "" {
		fmt.Fprintln(os.Stderr, "import-legacy: -from is required")
		return 2
	}
	if *expect < 0 {
		fmt.Fprintln(os.Stderr, "import-legacy: -expect must be >= 0")
		return 2
	}

	export, err := preview.LoadLegacyExport(*from)
	if err != nil {
		logger.Error("legacy export rejected", "error", err.Error())
		return 1
	}
	// Validate the whole export before touching the state file: a bad or
	// duplicate row must not leave a partially imported state behind.
	if err := preview.ValidateLegacyRows(export.Rows); err != nil {
		logger.Error("legacy export rejected", "error", err.Error())
		return 1
	}
	if *expect > 0 && len(export.Rows) != *expect {
		logger.Error("legacy export rejected", "error",
			fmt.Sprintf("legacy export has %d rows, expected %d", len(export.Rows), *expect))
		return 1
	}
	if *dryRun {
		if *asJSON {
			printJSON(map[string]any{
				"ok":            true,
				"dry_run":       true,
				"rows":          len(export.Rows),
				"export_sha256": export.SHA256,
			})
			return 0
		}
		fmt.Printf("validated %d legacy previews (dry run, nothing written)\n", len(export.Rows))
		return 0
	}
	if *state == "" {
		fmt.Fprintln(os.Stderr, "import-legacy: -state is required unless -dry-run is set")
		return 2
	}

	result, err := preview.ImportLegacyFile(context.Background(), *state, export, preview.ImportOptions{
		Merge:  *merge,
		Expect: *expect,
	})
	if err != nil {
		logger.Error("legacy import failed", "error", err.Error())
		return 1
	}
	if *asJSON {
		printJSON(map[string]any{
			"ok":            true,
			"dry_run":       false,
			"rows":          result.Rows,
			"imported":      result.Imported,
			"added":         result.Added,
			"updated":       result.Updated,
			"total":         result.Total,
			"export_sha256": result.ExportSHA256,
		})
		return 0
	}
	fmt.Printf("imported %d previews into %s (%d total, export sha256 %s)\n",
		result.Imported, *state, result.Total, result.ExportSHA256)
	return 0
}

func printJSON(payload any) {
	encoded, err := json.Marshal(payload)
	if err != nil {
		fmt.Fprintf(os.Stderr, "preview-executor: encode JSON: %v\n", err)
		return
	}
	fmt.Println(string(encoded))
}

func runShadow(args []string, getenv func(string) string, logger *slog.Logger) int {
	fs := flag.NewFlagSet("shadow", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	legacyURL := fs.String("legacy", "", "legacy Python base URL, e.g. http://10.62.91.2:18215")
	candidateURL := fs.String("candidate", "", "Go candidate base URL, e.g. http://10.62.91.2:18231")
	legacyToken := fs.String("legacy-token", strings.TrimSpace(getenv("CLOUDIFF_SHADOW_LEGACY_TOKEN")), "legacy bearer token (prefer env CLOUDIFF_SHADOW_LEGACY_TOKEN)")
	candidateToken := fs.String("candidate-token", strings.TrimSpace(getenv("CLOUDIFF_SHADOW_CANDIDATE_TOKEN")), "candidate bearer token (prefer env CLOUDIFF_SHADOW_CANDIDATE_TOKEN)")
	project := fs.String("project", preview.DefaultProjects[0], "project slug for the probe previews")
	image := fs.String("image", "", "rootless artifact image id (sha256:...) that exists on the Docker host")
	digest := fs.String("digest", "", "64-hex immutable source digest for the probe previews")
	commit := fs.String("commit", "", "optional 40-64 hex Git commit bound to the probe previews")
	ttl := fs.Int64("ttl", preview.DefaultTTLSeconds, "probe preview TTL in seconds")
	interval := fs.Duration("interval", 5*time.Minute, "delay between parity cycles")
	duration := fs.Duration("duration", 24*time.Hour, "total soak duration (0 with -cycles)")
	cycles := fs.Int("cycles", 0, "stop after this many cycles (0 = use duration)")
	ledgerPath := fs.String("ledger", "", "append-only JSONL shadow ledger (required)")
	dockerEndpoint := fs.String("docker", preview.DefaultDockerEndpoint, "Docker API endpoint for container inspect")
	network := fs.String("network", preview.DefaultNetwork, "Docker network the previews join")
	noDocker := fs.Bool("no-docker", false, "skip container inspect (wire parity only; not valid for cutover)")
	runID := fs.String("run-id", "", "override the random run id (testing only)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *legacyURL == "" || *candidateURL == "" || *ledgerPath == "" {
		fmt.Fprintln(os.Stderr, "shadow: -legacy, -candidate and -ledger are required")
		return 2
	}
	if *image == "" || *digest == "" {
		fmt.Fprintln(os.Stderr, "shadow: -image and -digest are required (they must exist on the host)")
		return 2
	}
	if *cycles <= 0 && *duration <= 0 {
		fmt.Fprintln(os.Stderr, "shadow: set -duration or -cycles")
		return 2
	}

	ledger, err := shadow.OpenLedger(*ledgerPath)
	if err != nil {
		logger.Error("shadow ledger rejected", "error", err.Error())
		return 1
	}
	var docker shadow.DockerFacts
	if !*noDocker {
		api, err := preview.NewDockerAPI(*dockerEndpoint, 10*time.Second, preview.DefaultDockerCreateTimeout)
		if err != nil {
			logger.Error("docker client rejected", "error", err.Error())
			return 2
		}
		docker = api
	}

	runner, err := shadow.NewRunner(
		shadow.Target{Name: "legacy", BaseURL: *legacyURL, Token: *legacyToken},
		shadow.Target{Name: "candidate", BaseURL: *candidateURL, Token: *candidateToken},
		shadow.Config{
			ProjectSlug:           *project,
			ArtifactImageID:       *image,
			ImmutableSourceDigest: *digest,
			SourceCommit:          *commit,
			TTLSeconds:            *ttl,
			Network:               *network,
		},
		ledger, docker, logger,
	)
	if err != nil {
		logger.Error("shadow rejected", "error", err.Error())
		return 2
	}
	runner.Interval = *interval
	runner.Duration = *duration
	runner.Cycles = *cycles
	if *runID == "" {
		*runID = ledger.LastRunID()
	}
	if *runID != "" {
		runner.RunID = *runID
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	err = runner.Run(ctx)
	samples, readErr := shadow.ReadLedger(*ledgerPath)
	if readErr != nil {
		logger.Error("shadow ledger unreadable", "error", readErr.Error())
		return 1
	}
	if err != nil {
		logger.Error("shadow soak stopped", "error", err.Error(), "samples", len(samples))
		return 1
	}
	logger.Info("shadow soak complete", "samples", len(samples), "ledger", *ledgerPath)
	fmt.Printf("shadow complete: %d samples in %s\n", len(samples), *ledgerPath)
	return 0
}

func runShadowGate(args []string, logger *slog.Logger) int {
	fs := flag.NewFlagSet("shadow-gate", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	ledger := fs.String("ledger", "", "shadow ledger to verify (required)")
	minDuration := fs.Duration("min-duration", 24*time.Hour, "minimum continuous observation window")
	maxGap := fs.Duration("max-gap", 5*time.Minute, "maximum allowed gap between samples")
	maxAge := fs.Duration("max-age", 0, "maximum age of the last sample (0 = max-gap)")
	minSamples := fs.Int("min-samples", 0, "minimum sample count (0 = derived from duration/gap)")
	expectVersion := fs.String("expect-version", "", "require every sample to report this candidate version")
	requireDockerAPI := fs.String("require-docker-api", "1.43", "minimum Docker Engine API version (empty disables)")
	out := fs.String("out", "", "write the JSON gate report to this file")
	asJSON := fs.Bool("json", false, "print the gate report as JSON")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *ledger == "" {
		fmt.Fprintln(os.Stderr, "shadow-gate: -ledger is required")
		return 2
	}

	report, err := shadow.Verify(*ledger, shadow.GateOptions{
		MinDuration:             *minDuration,
		MaxGap:                  *maxGap,
		MaxAge:                  *maxAge,
		MinSamples:              *minSamples,
		ExpectedVersion:         *expectVersion,
		RequireDockerAPIVersion: *requireDockerAPI,
	})
	if err != nil {
		logger.Error("shadow gate error", "error", err.Error())
		return 1
	}
	if *out != "" {
		if err := shadow.WriteGateReport(*out, report); err != nil {
			logger.Error("shadow gate report write failed", "error", err.Error())
			return 1
		}
	}
	if *asJSON {
		printJSON(report)
	} else if report.OK {
		fmt.Printf("shadow-gate PASS: samples=%d span=%.0fs max_gap=%.0fs failures=%d version=%s docker_api=%s\n",
			report.Samples, report.SpanSeconds, report.MaxGapSeconds, report.Failures, report.CandidateVersion, report.DockerAPIVersion)
	} else {
		fmt.Printf("shadow-gate FAIL: samples=%d span=%.0fs failures=%d\n", report.Samples, report.SpanSeconds, report.Failures)
		for _, reason := range report.Reasons {
			fmt.Fprintf(os.Stderr, "  - %s\n", reason)
		}
	}
	if !report.OK {
		return 1
	}
	return 0
}
