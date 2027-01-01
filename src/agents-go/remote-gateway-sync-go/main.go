// cloudif-remote-gateway-sync is a Go port of the CloudIFF edge daemon that
// caches the active project SSH leases from the Portal for the project-scoped
// SSH gateway's AuthorizedKeysCommand.
//
// Defaults and behaviour match /usr/local/libexec/cloudif-remote-gateway-sync.py
// (env /etc/cloudif/remote-gateway.env, cache /run/cloudif-remote/leases.json,
// 2s poll interval, 12s HTTP timeout, cache owned root:cloudif-authz 0640).
package main

import (
	"flag"
	"fmt"
	"net/http"
	"os"
	"time"
)

const version = "1.0.0"

// Options configures one daemon process. Defaults are production parity.
type Options struct {
	EnvFile    string
	CacheFile  string
	Group      string
	Interval   time.Duration
	Timeout    time.Duration
	Once       bool
	Iterations int
	Now        func() time.Time
	Stdout     *os.File
	Client     *http.Client
}

func defaultOptions() Options {
	return Options{
		EnvFile:   "/etc/cloudif/remote-gateway.env",
		CacheFile: "/run/cloudif-remote/leases.json",
		Group:     "cloudif-authz",
		Interval:  2 * time.Second,
		Timeout:   12 * time.Second,
		Now:       time.Now,
		Stdout:    os.Stdout,
	}
}

// cycle runs one fetch+validate+write iteration.
func cycle(cfg Config, opts Options) error {
	base, ok := cfg["CLOUDIF_REMOTE_PORTAL_INTERNAL_URL"]
	if !ok {
		return &FeedError{Class: "KeyError", Detail: "CLOUDIF_REMOTE_PORTAL_INTERNAL_URL"}
	}
	token, ok := cfg["CLOUDIF_REMOTE_GATEWAY_TOKEN"]
	if !ok {
		return &FeedError{Class: "KeyError", Detail: "CLOUDIF_REMOTE_GATEWAY_TOKEN"}
	}
	client := opts.Client
	if client == nil {
		client = newHTTPClient(opts.Timeout)
	}
	feed, err := Fetch(client, base, token)
	if err != nil {
		return err
	}
	feed.FetchedAt = opts.Now().Unix()
	data := MarshalFeed(feed)
	return WriteCache(opts.CacheFile, data, opts.Group)
}

// run executes the daemon loop and returns the process exit code.
func run(opts Options) int {
	cfg, err := LoadEnv(opts.EnvFile)
	if err != nil {
		fmt.Fprintf(os.Stderr, "remote_gateway_sync_config_failed=%s\n", classOf(err))
		return 1
	}
	for i := 0; ; i++ {
		lastErr := cycle(cfg, opts)
		if lastErr != nil {
			fmt.Fprintf(opts.Stdout, "remote_gateway_sync_failed=%s\n", classOf(lastErr))
		}
		if opts.Once {
			if lastErr != nil {
				return 1
			}
			return 0
		}
		if opts.Iterations > 0 && i+1 >= opts.Iterations {
			if lastErr != nil {
				return 1
			}
			return 0
		}
		time.Sleep(opts.Interval)
	}
}

func main() {
	opts := defaultOptions()
	showVersion := false
	flag.StringVar(&opts.EnvFile, "env-file", opts.EnvFile, "KEY=VALUE env file with portal URL and gateway token")
	flag.StringVar(&opts.CacheFile, "cache-file", opts.CacheFile, "leases cache file written atomically")
	flag.StringVar(&opts.Group, "group", opts.Group, "group owner for the cache file (empty string disables chown)")
	flag.DurationVar(&opts.Interval, "interval", opts.Interval, "sleep between sync cycles")
	flag.DurationVar(&opts.Timeout, "timeout", opts.Timeout, "HTTP request timeout")
	flag.BoolVar(&opts.Once, "once", false, "run a single cycle and exit (0 ok, 1 failure)")
	flag.IntVar(&opts.Iterations, "iterations", 0, "run N cycles then exit (0 = forever)")
	flag.BoolVar(&showVersion, "version", false, "print version and exit")
	flag.Parse()

	if showVersion {
		fmt.Printf("cloudif-remote-gateway-sync (go) %s\n", version)
		return
	}
	os.Exit(run(opts))
}
