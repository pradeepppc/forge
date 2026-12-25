package sandbox

import (
	"bytes"
	"context"
	"errors"
	"os/exec"
	"time"
)

const defaultMaxOutputBytes = 4 * 1024 * 1024 // 4 MiB per stream

// CommandRunner abstracts subprocess execution (e.g. docker CLI) for testability.
type CommandRunner interface {
	Run(ctx context.Context, stdin []byte, name string, args ...string) (ExecResult, error)
}

// OSCommandRunner executes host commands via os/exec with bounded output buffers.
type OSCommandRunner struct {
	MaxOutputBytes int
}

// Run executes name with args, respecting ctx cancellation/deadlines and capping stdout/stderr.
func (r *OSCommandRunner) Run(ctx context.Context, stdin []byte, name string, args ...string) (ExecResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	limit := r.MaxOutputBytes
	if limit <= 0 {
		limit = defaultMaxOutputBytes
	}

	cmd := exec.CommandContext(ctx, name, args...)
	if len(stdin) > 0 {
		cmd.Stdin = bytes.NewReader(stdin)
	}

	stdout := &cappedBuffer{limit: limit}
	stderr := &cappedBuffer{limit: limit}
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	start := time.Now()
	err := cmd.Run()
	dur := time.Since(start).Milliseconds()

	res := ExecResult{
		Stdout:          stdout.Bytes(),
		Stderr:          stderr.Bytes(),
		StdoutTruncated: stdout.truncated,
		StderrTruncated: stderr.truncated,
		DurationMs:      dur,
	}

	if err == nil {
		return res, nil
	}

	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		res.TimedOut = true
		res.ExitCode = 124
		return res, nil
	}
	if errors.Is(ctx.Err(), context.Canceled) {
		return res, ctx.Err()
	}

	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		res.ExitCode = exitErr.ExitCode()
		return res, nil
	}

	return res, err
}

type cappedBuffer struct {
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	remaining := c.limit - c.buf.Len()
	if remaining <= 0 {
		if len(p) > 0 {
			c.truncated = true
		}
		return len(p), nil
	}
	if len(p) > remaining {
		c.buf.Write(p[:remaining])
		c.truncated = true
	} else {
		c.buf.Write(p)
	}
	// Always report full length written so child processes don't fail with EPIPE.
	return len(p), nil
}

func (c *cappedBuffer) Bytes() []byte {
	return c.buf.Bytes()
}
