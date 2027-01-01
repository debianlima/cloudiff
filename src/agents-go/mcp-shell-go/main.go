// Command mcp-shell-go is the Go port of CloudIFF's Python mcp-shell service
// (server.py + oauth_provider.py): MCP shell over HTTPS with OpenBao/Authentik
// authorization and an embedded OAuth 2.1 provider for ChatGPT web clients.
//
// Usage:
//
//	mcp-shell-go --config /etc/mcp-shell/config.json
//	mcp-shell-go --config /etc/mcp-shell/config.json --check
package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"cloudiff.local/agents/mcp-shell-go/internal/config"
	"cloudiff.local/agents/mcp-shell-go/internal/httpx"
	"cloudiff.local/agents/mcp-shell-go/internal/logging"
	"cloudiff.local/agents/mcp-shell-go/internal/mcpserver"
	"cloudiff.local/agents/mcp-shell-go/internal/oauth"
	"cloudiff.local/agents/mcp-shell-go/internal/openbao"
	"cloudiff.local/agents/mcp-shell-go/internal/pyutil"
)

type checkSummary struct {
	Bind           any `json:"bind"`
	Port           any `json:"port"`
	OpenbaoAddr    any `json:"openbao_addr"`
	RequiredPolicy any `json:"required_policy"`
}

func main() {
	os.Exit(runCLI(os.Args[1:], os.Stdout, os.Stderr))
}

func runCLI(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("mcp-shell-go", flag.ContinueOnError)
	fs.SetOutput(stderr)
	configPath := fs.String("config", "", "caminho do config.json")
	check := fs.Bool("check", false, "valida a configuracao e sai")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "argumentos inesperados: %v\n", fs.Args())
		return 2
	}
	if *configPath == "" {
		fmt.Fprintln(stderr, "argumento obrigatorio ausente: --config")
		fs.Usage()
		return 2
	}
	cfg, err := config.Load(*configPath)
	if err != nil {
		fmt.Fprintf(stderr, "erro ao carregar config: %v\n", err)
		return 1
	}
	if *check {
		missing := cfg.Missing("bind", "port", "openbao_addr")
		if len(missing) > 0 {
			fmt.Fprintf(stderr, "config invalida: falta %s\n", missing[0])
			return 2
		}
		summary := checkSummary{
			Bind:           cfg.Lookup("bind"),
			Port:           cfg.Lookup("port"),
			OpenbaoAddr:    cfg.Lookup("openbao_addr"),
			RequiredPolicy: cfg.Lookup("required_policy"),
		}
		fmt.Fprintf(stdout, "config ok: %s\n", httpx.Marshal(summary))
		return 0
	}
	return serve(cfg, stdout, stderr)
}

func serve(cfg config.Config, stdout, stderr io.Writer) int {
	log := logging.New(stderr, stdout)
	ob := openbao.New(
		cfg.StrGet("openbao_addr", ""),
		cfg.StrOr("jwt_mount", "jwt"),
		cfg.StrOr("jwt_role", "mcp-user"),
		log,
	)
	provider := oauth.New(log)
	handler := mcpserver.New(cfg, log, provider, ob)

	bind := cfg.StrGet("bind", "")
	portRaw := cfg.Lookup("port")
	addr := net.JoinHostPort(bind, pyutil.String(portRaw))

	tlsCert := cfg.StrOr("tls_cert", "")
	tlsKey := cfg.StrOr("tls_key", "")
	useTLS := tlsCert != "" && tlsKey != ""
	var tlsCfg *tls.Config
	if useTLS {
		cert, err := tls.LoadX509KeyPair(tlsCert, tlsKey)
		if err != nil {
			fmt.Fprintf(stderr, "erro ao carregar TLS: %v\n", err)
			return 1
		}
		tlsCfg = &tls.Config{
			Certificates: []tls.Certificate{cert},
			MinVersion:   tls.VersionTLS12,
		}
	}

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		fmt.Fprintf(stderr, "erro ao escutar em %s: %v\n", addr, err)
		return 1
	}
	httpSrv := &http.Server{
		Addr:              addr,
		Handler:           handler,
		TLSConfig:         tlsCfg,
		ReadHeaderTimeout: 30 * time.Second,
	}

	log.Server(map[string]any{
		"event":   "start",
		"bind":    cfg.Lookup("bind"),
		"port":    cfg.Lookup("port"),
		"openbao": cfg.Lookup("openbao_addr"),
	})

	errCh := make(chan error, 1)
	go func() {
		if useTLS {
			errCh <- httpSrv.ServeTLS(ln, "", "")
		} else {
			errCh <- httpSrv.Serve(ln)
		}
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigCh)

	select {
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			fmt.Fprintf(stderr, "erro no servidor: %v\n", err)
			return 1
		}
		return 0
	case <-sigCh:
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(ctx)
		return 0
	}
}
