package artifact

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"time"
)

const (
	defaultCommandTimeout      = 900 * time.Second
	defaultShortTimeout        = 30 * time.Second
	defaultScriptCheckTimeout  = 10 * time.Second
	defaultArchiveTimeout      = 90 * time.Second
	defaultScanTimeout         = 300 * time.Second
	defaultScanImageTimeout    = 420 * time.Second
	defaultToolchainBuildLimit = 900 * time.Second
	defaultAppBuildLimit       = 1200 * time.Second
)

// Result carries one finished command execution.
type Result struct {
	ExitCode int
	Stdout   []byte
	Stderr   []byte
}

// Combined returns stdout followed by stderr, matching Python's
// stderr=subprocess.STDOUT captures.
func (r Result) Combined() []byte {
	combined := make([]byte, 0, len(r.Stdout)+len(r.Stderr))
	combined = append(combined, r.Stdout...)
	combined = append(combined, r.Stderr...)
	return combined
}

// Runner executes external commands (docker, scanners, bash). It is an
// interface so tests can assert the exact argv without touching a daemon.
type Runner interface {
	Run(ctx context.Context, argv []string, timeout time.Duration) (Result, error)
}

// ExecRunner is the production Runner.
type ExecRunner struct{}

func (ExecRunner) Run(ctx context.Context, argv []string, timeout time.Duration) (Result, error) {
	if len(argv) == 0 {
		return Result{ExitCode: -1}, fmt.Errorf("command_empty")
	}
	if timeout <= 0 {
		timeout = defaultCommandTimeout
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	command := exec.CommandContext(runCtx, argv[0], argv[1:]...)
	var stdout, stderr bytes.Buffer
	command.Stdout = &stdout
	command.Stderr = &stderr
	err := command.Run()
	if runCtx.Err() != nil {
		return Result{ExitCode: -1, Stdout: stdout.Bytes(), Stderr: stderr.Bytes()}, fmt.Errorf("command_timeout")
	}
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return Result{ExitCode: exitErr.ExitCode(), Stdout: stdout.Bytes(), Stderr: stderr.Bytes()}, nil
		}
		return Result{ExitCode: -1, Stdout: stdout.Bytes(), Stderr: stderr.Bytes()}, err
	}
	return Result{ExitCode: 0, Stdout: stdout.Bytes(), Stderr: stderr.Bytes()}, nil
}
