// Package hostcmd executes fixed host commands with explicit argv, bounded
// timeouts and no shell. It exists for the legacy routes that depend on host
// binaries (`git`, `docker`, and the Authentik/Komodo authz helper); every
// command line is constructed by the caller from constants and validated input,
// never from a shell string.
package hostcmd

import (
	"bytes"
	"context"
	"errors"
	"os/exec"
	"strings"
	"time"
)

// Result is the outcome of one host command.
type Result struct {
	Stdout   string
	Stderr   string
	ExitCode int
	Err      error
}

// OK reports whether the process started and exited with code 0.
func (r Result) OK() bool { return r.Err == nil && r.ExitCode == 0 }

// Started reports whether the process ran (a non-zero exit is still started).
func (r Result) Started() bool { return r.ExitCode >= 0 }

// Text returns stdout+stderr for probes that merged streams.
func (r Result) Text() string {
	if r.Stdout == "" {
		return r.Stderr
	}
	if r.Stderr == "" {
		return r.Stdout
	}
	return r.Stdout + "\n" + r.Stderr
}

// DetailHead returns at most limit bytes from the start of the error text.
func (r Result) DetailHead(limit int) string {
	text := strings.TrimSpace(r.Text())
	if text == "" && r.Err != nil {
		text = r.Err.Error()
	}
	return ClipHead(text, limit)
}

// DetailTail returns at most limit bytes from the end of the error text.
func (r Result) DetailTail(limit int) string {
	text := strings.TrimSpace(r.Text())
	if text == "" && r.Err != nil {
		text = r.Err.Error()
	}
	return ClipTail(text, limit)
}

// ClipHead truncates to at most limit bytes from the beginning.
func ClipHead(s string, limit int) string {
	if limit <= 0 || len(s) <= limit {
		return s
	}
	return s[:limit]
}

// ClipTail truncates to at most limit bytes from the end (legacy `[-N:]`).
func ClipTail(s string, limit int) string {
	if limit <= 0 || len(s) <= limit {
		return s
	}
	return s[len(s)-limit:]
}

// Runner is the injectable host-command interface.
type Runner interface {
	Run(ctx context.Context, name string, args []string, stdin string, timeout time.Duration) Result
}

// Exec is the production runner backed by os/exec.
type Exec struct{}

// Run executes name with args. No shell is involved. A timeout cancels the
// process and is reported with ExitCode -1 and Err=context.DeadlineExceeded so
// callers can classify it as a launch/timeout failure.
func (Exec) Run(ctx context.Context, name string, args []string, stdin string, timeout time.Duration) Result {
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	cmd := exec.CommandContext(ctx, name, args...)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	cmd.WaitDelay = 2 * time.Second
	err := cmd.Run()
	res := Result{Stdout: stdout.String(), Stderr: stderr.String(), ExitCode: 0}
	if err != nil {
		res.Err = err
		var exitErr *exec.ExitError
		switch {
		case errors.Is(ctx.Err(), context.DeadlineExceeded):
			res.Err = context.DeadlineExceeded
			res.ExitCode = -1
		case errors.Is(ctx.Err(), context.Canceled):
			res.Err = context.Canceled
			res.ExitCode = -1
		case errors.As(err, &exitErr):
			res.ExitCode = exitErr.ExitCode()
			if res.ExitCode < 0 {
				res.ExitCode = -1
			}
		default:
			res.ExitCode = -1
		}
	}
	return res
}
