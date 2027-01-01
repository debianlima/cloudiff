// Package dockercmd isolates every external process the executor needs.
//
// The reference implementation shells out to the Docker CLI and to git; this
// migration keeps that mechanism but hides it behind Runner so tests never
// touch a daemon and so a future Docker HTTP client can replace the CLI
// without changing the engine.
package dockercmd

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"
)

// Request is one external command invocation.
type Request struct {
	Bin     string
	Args    []string
	Env     map[string]string
	Timeout time.Duration
	Dir     string
}

// Response carries the captured output. Err is reserved for launch failures
// (binary missing); a non-zero exit is reported through ExitCode only, exactly
// like subprocess.CompletedProcess.returncode.
type Response struct {
	Stdout   string
	Stderr   string
	ExitCode int
	Err      error
}

// OK reports a successful exit.
func (r Response) OK() bool { return r.Err == nil && r.ExitCode == 0 }

// TailStderr returns at most limit trailing bytes of stderr.
func (r Response) TailStderr(limit int) string {
	if limit <= 0 || len(r.Stderr) <= limit {
		return r.Stderr
	}
	return r.Stderr[len(r.Stderr)-limit:]
}

// Runner executes commands. Stream is required for `docker cp … -`, which
// emits a tar archive on stdout.
type Runner interface {
	Run(ctx context.Context, request Request) Response
	Stream(ctx context.Context, request Request, stdout io.Writer) Response
}

// ExecRunner is the production runner backed by os/exec.
type ExecRunner struct{}

func (ExecRunner) Run(ctx context.Context, request Request) Response {
	var stdout, stderr strings.Builder
	response := ExecRunner{}.run(ctx, request, &stdout, &stderr)
	response.Stdout = stdout.String()
	response.Stderr = stderr.String()
	return response
}

func (ExecRunner) Stream(ctx context.Context, request Request, stdout io.Writer) Response {
	var stderr strings.Builder
	response := ExecRunner{}.run(ctx, request, stdout, &stderr)
	response.Stderr = stderr.String()
	return response
}

func (ExecRunner) run(ctx context.Context, request Request, stdout, stderr io.Writer) Response {
	if request.Bin == "" {
		return Response{Err: fmt.Errorf("empty command")}
	}
	if request.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, request.Timeout)
		defer cancel()
	}
	command := exec.CommandContext(ctx, request.Bin, request.Args...)
	command.Stdout = stdout
	command.Stderr = stderr
	command.Dir = request.Dir
	command.Env = os.Environ()
	for key, value := range request.Env {
		command.Env = append(command.Env, key+"="+value)
	}
	err := command.Run()
	if err == nil {
		return Response{ExitCode: 0}
	}
	if exitError, ok := err.(*exec.ExitError); ok {
		return Response{ExitCode: exitError.ExitCode()}
	}
	return Response{ExitCode: -1, Err: err}
}
