//go:build darwin

package darwin

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"syscall"
	"time"

	"github.com/kang-sw/gotto-hando/internal/backend"
)

// execOutputCap is exec's per-stream output cap, applied independently to
// stdout and stderr (help.txt exec OUTPUT :591-593, LIMITS :756-757: "exec
// stdout/stderr <= 64 KiB each").
const execOutputCap = 64 * 1024

// cappedWriter accumulates up to a fixed byte budget, silently dropping
// anything past it and marking Truncated. It never fails the underlying
// Write - a truncation must not make cmd.Wait report a spurious process
// error.
type cappedWriter struct {
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func (w *cappedWriter) Write(p []byte) (int, error) {
	remain := w.limit - w.buf.Len()
	if remain <= 0 {
		if len(p) > 0 {
			w.truncated = true
		}
		return len(p), nil
	}
	if len(p) > remain {
		w.buf.Write(p[:remain])
		w.truncated = true
	} else {
		w.buf.Write(p)
	}
	return len(p), nil
}

// buildExecArgv resolves exec's argv (help.txt exec :370-398, ticket
// Decision): with the shell flag, $SHELL -lc <payload> (falling back to
// /bin/zsh when $SHELL is empty, the login-shell path); otherwise the
// parser's already argv-split Argv runs directly (no further
// escapes/glob).
func buildExecArgv(req backend.ExecReq) []string {
	if req.Shell {
		sh := os.Getenv("SHELL")
		if sh == "" {
			sh = "/bin/zsh"
		}
		return []string{sh, "-lc", req.Cmd}
	}
	return req.Argv
}

// Exec runs one exec line via os/exec (help.txt exec :370-398). It reserves
// a non-nil error for spawn failure, unexpected Wait error, or parent ctx
// cancellation/deadline: a per-op timeout kill (req.Timeout while parent ctx
// is still live) and a non-zero exit are reported through ExecResult with a
// NIL error so internal/engine/run.go's doExec can distinguish per-op timeout
// (which -k continues past) from whole-run timeout/cancel (which stops even
// under -k).
func (b *Backend) Exec(ctx context.Context, req backend.ExecReq) (backend.ExecResult, error) {
	if err := ctx.Err(); err != nil {
		return backend.ExecResult{}, err
	}
	argv := buildExecArgv(req)
	runCtx := ctx
	if req.Timeout > 0 {
		var cancel context.CancelFunc
		runCtx, cancel = context.WithTimeout(ctx, req.Timeout)
		defer cancel()
	}

	cmd := exec.CommandContext(runCtx, argv[0], argv[1:]...)
	// Place the child in its own process group so timeout/cancel kills the
	// entire process tree (including shell grandchildren holding pipes open).
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = 500 * time.Millisecond
	// cmd.Stdin left nil: Go already reads from the null device for a nil
	// Stdin, matching help.txt exec's "stdin is closed".
	cmd.Stdin = nil
	stdout := &cappedWriter{limit: execOutputCap}
	stderr := &cappedWriter{limit: execOutputCap}
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	if err := cmd.Start(); err != nil {
		// Spawn failure (help.txt E_EXEC "spawn failure"); the engine's
		// existing err != nil -> E_EXEC path handles this unchanged.
		return backend.ExecResult{}, err
	}
	waitErr := cmd.Wait()
	truncated := stdout.truncated || stderr.truncated

	if waitErr != nil && ctx.Err() != nil {
		return backend.ExecResult{
			Stdout:    stdout.buf.String(),
			Stderr:    stderr.buf.String(),
			Truncated: truncated,
		}, ctx.Err()
	}

	if runCtx.Err() == context.DeadlineExceeded {
		return backend.ExecResult{
			TimedOut:  true,
			Stdout:    stdout.buf.String(),
			Stderr:    stderr.buf.String(),
			Truncated: truncated,
		}, nil
	}

	var exitErr *exec.ExitError
	if errors.As(waitErr, &exitErr) {
		return backend.ExecResult{
			Exit:      exitErr.ExitCode(),
			Stdout:    stdout.buf.String(),
			Stderr:    stderr.buf.String(),
			Truncated: truncated,
		}, nil
	}
	if waitErr != nil {
		// An unexpected Wait error - not an *exec.ExitError, not a deadline
		// - falls into E_EXEC generically via the returned error.
		return backend.ExecResult{}, waitErr
	}
	return backend.ExecResult{
		Exit:      0,
		Stdout:    stdout.buf.String(),
		Stderr:    stderr.buf.String(),
		Truncated: truncated,
	}, nil
}
