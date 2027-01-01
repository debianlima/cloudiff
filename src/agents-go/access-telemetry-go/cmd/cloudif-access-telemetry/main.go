// Command cloudif-access-telemetry is the Go port of the CloudIFF access
// telemetry stack on the edge: the HTTP API (cloudif-access-api.py), the log
// collector (cloudif-access-collector.py) and the push one-shot
// (cloudif-access-push.py).
//
// Usage:
//
//	cloudif-access-telemetry api
//	cloudif-access-telemetry collector
//	cloudif-access-telemetry push
//	cloudif-access-telemetry check api|collector|push
//	cloudif-access-telemetry version
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"cloudiff.local/agents/access-telemetry-go/internal/api"
	"cloudiff.local/agents/access-telemetry-go/internal/collector"
	"cloudiff.local/agents/access-telemetry-go/internal/config"
	"cloudiff.local/agents/access-telemetry-go/internal/jsonx"
	"cloudiff.local/agents/access-telemetry-go/internal/push"
	"cloudiff.local/agents/access-telemetry-go/internal/store"
)

const version = "0.1.0"

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, "uso: cloudif-access-telemetry <api|collector|push|check|version>")
		return 2
	}
	switch args[0] {
	case "api":
		return runAPI(stderr)
	case "collector":
		return runCollector(stderr, stdout)
	case "push":
		return runPush(stderr, stdout)
	case "check":
		if len(args) != 2 {
			fmt.Fprintln(stderr, "uso: cloudif-access-telemetry check <api|collector|push>")
			return 2
		}
		return runCheck(args[1], stdout, stderr)
	case "version":
		fmt.Fprintf(stdout, "cloudif-access-telemetry %s\n", version)
		return 0
	default:
		fmt.Fprintf(stderr, "subcomando desconhecido: %s\n", args[0])
		return 2
	}
}

func runAPI(stderr io.Writer) int {
	cfg, err := config.LoadAPI()
	if err != nil {
		fmt.Fprintf(stderr, "config: %v\n", err)
		return 1
	}
	addr := net.JoinHostPort(cfg.Host, fmt.Sprintf("%d", cfg.Port))
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		fmt.Fprintf(stderr, "listen %s: %v\n", addr, err)
		return 1
	}
	srv := &http.Server{
		Handler:           api.New(cfg),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	fmt.Fprintf(stderr, "cloudif-access-telemetry %s api listen %s\n", version, ln.Addr().String())
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	errCh := make(chan error, 1)
	go func() { errCh <- srv.Serve(ln) }()
	select {
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			fmt.Fprintf(stderr, "serve: %v\n", err)
			return 1
		}
		return 0
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
		return 0
	}
}

func runCollector(stderr, stdout io.Writer) int {
	cfg, err := config.LoadCollector()
	if err != nil {
		fmt.Fprintf(stderr, "config: %v\n", err)
		return 1
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	res, err := collector.Run(ctx, cfg, collector.Options{})
	if err != nil {
		fmt.Fprintf(stderr, "collector: %v\n", err)
		return 1
	}
	fmt.Fprintln(stdout, res.PythonJSON())
	return 0
}

func runPush(stderr, stdout io.Writer) int {
	cfg, err := config.LoadPush()
	if err != nil {
		fmt.Fprintf(stderr, "config: %v\n", err)
		return 1
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	res, err := push.Run(ctx, cfg, nil, nil)
	if err != nil {
		fmt.Fprintf(stderr, "push: %v\n", err)
		return 1
	}
	fmt.Fprintln(stdout, res.PythonJSON())
	return 0
}

func runCheck(mode string, stdout, stderr io.Writer) int {
	j := jsonx.New()
	j.Byte('{')
	j.Key("ok")
	ok := true
	fail := func() { ok = false }
	switch mode {
	case "api":
		cfg, err := config.LoadAPI()
		if err != nil {
			fail()
			j.Bool(false)
			j.Byte(',')
			j.Key("error")
			j.String(err.Error())
			break
		}
		dbOK := false
		db, err := store.OpenAPIRO(cfg.DB)
		if err == nil {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_, qerr := store.Meta(ctx, db)
			cancel()
			db.Close()
			dbOK = qerr == nil
		}
		if !dbOK {
			fail()
		}
		j.Bool(ok)
		j.Byte(',')
		j.Key("mode")
		j.String("api")
		j.Byte(',')
		j.Key("db")
		j.String(cfg.DB)
		j.Byte(',')
		j.Key("db_ok")
		j.Bool(dbOK)
		j.Byte(',')
		j.Key("host")
		j.String(cfg.Host)
		j.Byte(',')
		j.Key("port")
		j.Int64(int64(cfg.Port))
		j.Byte(',')
		j.Key("allowed_count")
		j.Int64(int64(len(cfg.Allowed)))
		j.Byte(',')
		j.Key("token_set")
		j.Bool(cfg.Token != "")
	case "collector":
		cfg, err := config.LoadCollector()
		if err != nil {
			fail()
			j.Bool(false)
			j.Byte(',')
			j.Key("error")
			j.String(err.Error())
			break
		}
		st, statErr := os.Stat(cfg.LogDir)
		logDirOK := statErr == nil && st.IsDir()
		matches, _ := filepathGlob(cfg.LogDir)
		if !logDirOK {
			fail()
		}
		j.Bool(ok)
		j.Byte(',')
		j.Key("mode")
		j.String("collector")
		j.Byte(',')
		j.Key("db")
		j.String(cfg.DB)
		j.Byte(',')
		j.Key("logdir")
		j.String(cfg.LogDir)
		j.Byte(',')
		j.Key("logdir_ok")
		j.Bool(logDirOK)
		j.Byte(',')
		j.Key("log_files")
		j.Int64(int64(matches))
		j.Byte(',')
		j.Key("salt_set")
		j.Bool(cfg.Salt != "")
	case "push":
		cfg, err := config.LoadPush()
		if err != nil {
			fail()
			j.Bool(false)
			j.Byte(',')
			j.Key("error")
			j.String(err.Error())
			break
		}
		j.Bool(ok)
		j.Byte(',')
		j.Key("mode")
		j.String("push")
		j.Byte(',')
		j.Key("db")
		j.String(cfg.DB)
		j.Byte(',')
		j.Key("url")
		j.String(cfg.URL)
		j.Byte(',')
		j.Key("days")
		j.Int64(int64(cfg.Days))
		j.Byte(',')
		j.Key("source_host")
		j.String(cfg.SourceHost)
		j.Byte(',')
		j.Key("ingest_token_set")
		j.Bool(cfg.Token != "")
	default:
		fmt.Fprintf(stderr, "modo desconhecido: %s\n", mode)
		return 2
	}
	j.Byte('}')
	fmt.Fprintln(stdout, string(j.Bytes()))
	if !ok {
		return 1
	}
	return 0
}

func filepathGlob(logDir string) (int, error) {
	matches, err := filepath.Glob(filepath.Join(logDir, "*access.log"))
	if err != nil {
		return 0, err
	}
	return len(matches), nil
}
