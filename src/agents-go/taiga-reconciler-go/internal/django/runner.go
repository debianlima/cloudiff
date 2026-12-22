package django

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"time"
)

// Fixed paths used by the Python service (lines 114, 172, 199, 271).
const (
	ContainerPython = "/opt/venv/bin/python"
	ContainerScript = "/taiga-back/manage.py"
)

// Result is the outcome of one `docker exec` invocation. A non-zero exit code
// is a normal result (not an error), mirroring subprocess.run's returncode.
type Result struct {
	Stdout   []byte
	Stderr   []byte
	ExitCode int
	TimedOut bool
}

// Runner is the subprocess seam of the service. The production
// implementation is DockerRunner; tests use fakes or the dockerstub helper.
type Runner interface {
	Run(ctx context.Context, op Operation, stdin []byte, timeout time.Duration) (Result, error)
}

// DockerRunner runs the embedded Django scripts inside the taiga-back
// container, with the same argv, stdin and timeouts as the Python original.
type DockerRunner struct {
	Binary    string
	Container string
}

// Run executes one operation. It returns an error only when the process
// could not be started or the timeout/context expired; a child that exits with
// a non-zero status is returned in Result.ExitCode with a nil error.
func (r *DockerRunner) Run(ctx context.Context, op Operation, stdin []byte, timeout time.Duration) (Result, error) {
	script, ok := Script(op)
	if !ok {
		return Result{ExitCode: -1}, fmt.Errorf("django: unknown operation %q", op)
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// argv copied from the Python source:
	// ['docker','exec','-i',CONTAINER,'/opt/venv/bin/python',
	//  '/taiga-back/manage.py','shell','-c',SCRIPT]
	cmd := exec.CommandContext(runCtx, r.Binary,
		"exec", "-i", r.Container,
		ContainerPython, ContainerScript, "shell", "-c", script,
	)
	cmd.Stdin = bytes.NewReader(stdin)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err := cmd.Run()
	res := Result{Stdout: stdout.Bytes(), Stderr: stderr.Bytes()}

	if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
		res.ExitCode = -1
		res.TimedOut = true
		return res, context.DeadlineExceeded
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		res.ExitCode = -1
		return res, ctxErr
	}
	if err == nil {
		res.ExitCode = 0
		return res, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		res.ExitCode = exitErr.ExitCode()
		return res, nil
	}
	res.ExitCode = -1
	return res, err
}
