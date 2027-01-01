// Package testkit provides a scripted dockercmd.Runner for tests. It is not
// imported by the command, so production builds never carry it.
package testkit

import (
	"context"
	"io"
	"os"
	"strings"
	"sync"

	"cloudiff.local/agents/multiservice-deployment-executor/internal/dockercmd"
)

// Handler answers a request when it returns matched=true.
type Handler func(request dockercmd.Request) (response dockercmd.Response, matched bool)

// Runner is a deterministic Runner.
type Runner struct {
	mu       sync.Mutex
	handlers []Handler
	calls    []dockercmd.Request
}

// OnPrefix registers a handler matching binary + leading arguments.
func (r *Runner) OnPrefix(bin string, args []string, response dockercmd.Response) *Runner {
	return r.OnFunc(func(request dockercmd.Request) (dockercmd.Response, bool) {
		if request.Bin != bin || len(request.Args) < len(args) {
			return dockercmd.Response{}, false
		}
		for index, value := range args {
			if request.Args[index] != value {
				return dockercmd.Response{}, false
			}
		}
		return response, true
	})
}

// OnFunc registers a custom handler (evaluated in order).
func (r *Runner) OnFunc(handler Handler) *Runner {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.handlers = append(r.handlers, handler)
	return r
}

// Run records the call and returns the first matching response.
func (r *Runner) Run(_ context.Context, request dockercmd.Request) dockercmd.Response {
	r.mu.Lock()
	r.calls = append(r.calls, request)
	handlers := append([]Handler(nil), r.handlers...)
	r.mu.Unlock()
	for _, handler := range handlers {
		if response, matched := handler(request); matched {
			return response
		}
	}
	return dockercmd.Response{ExitCode: 127, Stderr: "no handler for " + request.Bin + " " + strings.Join(request.Args, " ")}
}

// Stream records the call and writes a canned tar archive.
func (r *Runner) Stream(ctx context.Context, request dockercmd.Request, stdout io.Writer) dockercmd.Response {
	response := r.Run(ctx, request)
	if response.OK() {
		payload := response.Stdout
		if payload == "" {
			payload = "tar-bytes"
		}
		if _, err := io.WriteString(stdout, payload); err != nil {
			return dockercmd.Response{ExitCode: 1, Stderr: err.Error()}
		}
	}
	return response
}

// Calls returns a copy of the recorded requests.
func (r *Runner) Calls() []dockercmd.Request {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]dockercmd.Request(nil), r.calls...)
}

// Count returns how many recorded calls start with bin + args.
func (r *Runner) Count(bin string, args ...string) int {
	count := 0
	for _, call := range r.Calls() {
		if call.Bin != bin || len(call.Args) < len(args) {
			continue
		}
		matched := true
		for index, value := range args {
			if call.Args[index] != value {
				matched = false
			}
		}
		if matched {
			count++
		}
	}
	return count
}

// OK builds a successful response.
func OK(stdout string) dockercmd.Response {
	return dockercmd.Response{Stdout: stdout, ExitCode: 0}
}

// Fail builds a failed response.
func Fail(stderr string, code int) dockercmd.Response {
	return dockercmd.Response{Stderr: stderr, ExitCode: code}
}

// WriteFileHandler answers `docker export --output <path> <container>` by
// creating a small archive file.
func WriteFileHandler(content string) Handler {
	return func(request dockercmd.Request) (dockercmd.Response, bool) {
		if request.Bin != "docker" || len(request.Args) < 3 || request.Args[0] != "export" || request.Args[1] != "--output" {
			return dockercmd.Response{}, false
		}
		if err := os.WriteFile(request.Args[2], []byte(content), 0o600); err != nil {
			return Fail(err.Error(), 1), true
		}
		return OK(""), true
	}
}
