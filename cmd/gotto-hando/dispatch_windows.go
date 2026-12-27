//go:build windows && !dryrun

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/kang-sw/gotto-hando/internal/backend"
	winbackend "github.com/kang-sw/gotto-hando/internal/backend/windows"
	"github.com/kang-sw/gotto-hando/internal/bridge"
	"github.com/kang-sw/gotto-hando/internal/ir"
	"github.com/kang-sw/gotto-hando/internal/output"
)

// newLocalBackend constructs the real windows backend (dispatch.go's
// dest=="local" path). See dispatch_darwin.go for the darwin equivalent
// and dispatch_other.go for every remaining GOOS (remote is a separate
// ticket).
func newLocalBackend() (backend.Backend, error) {
	return winbackend.New()
}

// requestPerms is macOS-only (help.txt --request-perms :106-108): on
// Windows it is a usage error, abort E_VALIDATE / exit 2 before anything
// runs ("--request-perms is macOS only").
func requestPerms(opts parsedOptions, stdout, stderr io.Writer, abort func(output.ErrorCode, string) int) int {
	return abort(output.EValidate, "--request-perms is macOS only")
}

// runBridge runs the session bridge in the foreground until interrupted
// (Ctrl-C) or killed (help.txt --bridge :83-89, help-remote.txt SESSION
// BRIDGE). It never emits JSONL/plain result output of its own - only the
// "already running" failure path goes through the normal abort()
// machinery, matching how every other not-yet-implemented option in this
// file already reports its usage error. A successful startup writes its
// human-facing status banner to stderr, never to the result stream.
func runBridge(opts parsedOptions, stdout, stderr io.Writer, abort func(output.ErrorCode, string) int) int {
	listener, err := winbackend.ListenBridge()
	if err != nil {
		if errors.Is(err, winbackend.ErrBridgeAlreadyRunning) {
			return abort(output.EValidate, "a gotto-hando bridge for this user is already running")
		}
		return abort(output.EValidate, err.Error())
	}
	defer listener.Close()

	logLine, closeLog := openBridgeLog(stderr)
	defer closeLog()

	be, err := winbackend.NewBridge()
	if err != nil {
		logLine("startup error: " + err.Error())
		return abort(output.EValidate, err.Error())
	}
	sess := &bridge.Session{Backend: be, Log: logLine}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	watchDone := make(chan struct{})
	closeDone := make(chan struct{})
	go func() {
		defer close(closeDone)
		select {
		case <-ctx.Done():
			// PipeListener.Close only cancels an idle Accept; when a
			// sess.Handle(ctx, conn) is active it defers handle teardown until
			// Handle finishes releaseAll, flushes terminal frames, and closes conn.
			_ = listener.Close()
		case <-watchDone:
		}
	}()
	defer func() {
		close(watchDone)
		<-closeDone
	}()

	writeBridgeBanner(stderr)
	logLine("bridge started")
	for {
		conn, err := listener.Accept()
		if err != nil {
			if errors.Is(err, winbackend.ErrListenerClosed) || ctx.Err() != nil {
				logLine("bridge stopped (interrupted)")
				return output.ExitOK
			}
			logLine("accept error: " + err.Error())
			continue
		}
		sess.Handle(ctx, conn)
		if ctx.Err() != nil {
			logLine("bridge stopped (interrupted)")
			return output.ExitOK
		}
	}
}

// openBridgeLog opens (creating parent directories as needed)
// %LOCALAPPDATA%\gotto-hando\bridge.log for append and returns a
// one-line-per-run/error sink writing "<RFC3339 timestamp> <line>\n" to
// it, plus a closer. If the log cannot be opened (missing
// %LOCALAPPDATA%, permission error), logging falls back to stderr rather
// than aborting the bridge over a logging failure - the bridge's own
// operation does not depend on the log.
func openBridgeLog(stderr io.Writer) (logLine func(string), closeFn func()) {
	dir := os.Getenv("LOCALAPPDATA")
	if dir == "" {
		fmt.Fprintln(stderr, "warning: %LOCALAPPDATA% not set, bridge.log disabled")
		return func(string) {}, func() {}
	}
	path := filepath.Join(dir, "gotto-hando", "bridge.log")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		fmt.Fprintf(stderr, "warning: bridge.log disabled: %v\n", err)
		return func(string) {}, func() {}
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		fmt.Fprintf(stderr, "warning: bridge.log disabled: %v\n", err)
		return func(string) {}, func() {}
	}
	return func(line string) {
			fmt.Fprintf(f, "%s %s\n", time.Now().UTC().Format(time.RFC3339), line)
		}, func() {
			_ = f.Close()
		}
}

// shouldForwardToBridge is windows's half of dispatch.go's per-GOOS
// forwarding seam (help-remote.txt SESSION BRIDGE "Detection"): every run
// from a non-console session (ssh, RDP-without-console, a service) goes to
// `gotto-hando --bridge`. Query-only runs must take this path too: qinfo,
// qdisp and qmouse describe the desktop that later GUI operations use, not
// the ssh-side Session 0 process. Session exemptions remain a Preflight
// policy only; they must not decide transport routing.
func shouldForwardToBridge(_ *ir.Sequence) bool {
	return winbackend.IsRemoteSession()
}

// dialBridge is a seam over winbackend.DialBridge so tests can substitute
// a net.Pipe() end driven by an in-process bridge.Session instead of a
// real named pipe.
var dialBridge = winbackend.DialBridge

// forwardToBridge connects to the current user's session bridge.
func forwardToBridge(ctx context.Context, opts parsedOptions, seq *ir.Sequence, stdout, stderr io.Writer, abort func(output.ErrorCode, string) int) int {
	if err := ctx.Err(); err != nil {
		return abort(output.ECanceled, "run canceled")
	}
	username, err := winbackend.CurrentUsername()
	if err != nil {
		return abort(output.ESession, "start `gotto-hando --bridge` in the logged-on GUI session")
	}
	conn, err := dialBridge(winbackend.PipeName(username))
	if err != nil {
		return abort(output.ESession, "start `gotto-hando --bridge` in the logged-on GUI session")
	}
	defer conn.Close()

	return runBridgeRequest(ctx, conn, opts, seq, stdout, abort)
}
