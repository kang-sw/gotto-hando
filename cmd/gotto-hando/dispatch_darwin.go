//go:build darwin && !dryrun

package main

import (
	"bufio"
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
	"github.com/kang-sw/gotto-hando/internal/backend/darwin"
	"github.com/kang-sw/gotto-hando/internal/bridge"
	"github.com/kang-sw/gotto-hando/internal/ir"
	"github.com/kang-sw/gotto-hando/internal/output"
	"github.com/kang-sw/gotto-hando/internal/remote"
)

// newLocalBackend constructs the real darwin backend (dispatch.go's
// dest=="local" path). See dispatch_other.go for every other GOOS, which
// has no backend yet (windows/remote are separate tickets).
func newLocalBackend() (backend.Backend, error) {
	return darwin.New()
}

// requestPerms implements `local --request-perms` on darwin (help.txt
// --request-perms :91-108, help-macos.txt GRANTING PERMISSIONS): a process
// in the GUI session calls AXIsProcessTrustedWithOptions(prompt=true) and
// CGRequestScreenCaptureAccess() so macOS shows its prompts, then prints
// the perms result and exits 0 when both are ok, else 4. dispatch.go only
// ever calls this with opts.Dest == "local" - a non-local dest routes to
// cmd/gotto-hando/remote.go's runRemoteRequestPerms before requestPerms is
// ever reached (260908-feat-remote-ssh Phase 1).
//
// When this process is itself ssh-started (darwin.IsRemoteSession), it has
// no GUI session of its own to raise the prompts in, so it forwards the
// request-perms call to `gotto-hando --bridge` instead
// (help-macos.txt SESSION BRIDGE FOR SSH (REMOTE MAC): "gotto-hando <dest>
// --request-perms ... calls AXIsProcessTrustedWithOptions/
// CGRequestScreenCaptureAccess in its own GUI session, so the system
// prompts appear there") - mirroring forwardToBridge's dial/response
// handling but for the request_perms wire message instead of a run.
func requestPerms(opts parsedOptions, stdout, stderr io.Writer, abort func(output.ErrorCode, string) int) int {
	if !darwin.IsRemoteSession() {
		acc, scr, err := darwin.RequestPerms()
		if err != nil {
			return abort(output.EValidate, err.Error())
		}
		return writePermsResult(opts, stdout, acc, scr)
	}

	conn, err := dialBridge()
	if err != nil {
		return abort(output.ESession, "start `gotto-hando --bridge` in the logged-on GUI session")
	}
	defer conn.Close()

	if _, err := conn.Write(append(bridge.EncodeRequestPerms(), '\n')); err != nil {
		return abort(output.EConnect, "bridge connection failed: "+err.Error())
	}

	reader := bufio.NewReader(conn)
	if _, ok := waitForStart(reader); !ok {
		return abort(output.EConnect, "bridge connection closed before responding")
	}
	line, ok := readRelayLine(reader)
	if !ok {
		return abort(output.EConnect, "bridge connection closed before responding")
	}
	if a, isAbort := remote.DecodeAbort(line); isAbort {
		return abort(output.ErrorCode(a.Code), a.Msg)
	}
	if p, ok := remote.DecodePerms(line); ok {
		return writePermsResult(opts, stdout, p.Accessibility == "ok", p.Screen == "ok")
	}
	return abort(output.EConnect, "bridge connection failed: unexpected response")
}

// runBridge is macOS's session-bridge entry point (dispatch.go's
// opts.Bridge branch, 260908-feat-remote-ssh Phase 2): listen on the
// current-user unix socket, serve one connection at a time via
// bridge.Session, until interrupted (Ctrl-C) or killed. Mirrors
// dispatch_windows.go's runBridge exactly, modulo the transport
// (darwin.ListenBridge's unix socket vs. winbackend.ListenBridge's named
// pipe).
func runBridge(opts parsedOptions, stdout, stderr io.Writer, abort func(output.ErrorCode, string) int) int {
	listener, err := darwin.ListenBridge()
	if err != nil {
		if errors.Is(err, darwin.ErrBridgeAlreadyRunning) {
			return abort(output.EValidate, "a gotto-hando bridge for this user is already running")
		}
		return abort(output.EValidate, err.Error())
	}
	defer listener.Close()

	logLine, closeLog := openBridgeLog(stderr)
	defer closeLog()

	be, err := darwin.NewBridge()
	if err != nil {
		logLine("startup error: " + err.Error())
		return abort(output.EValidate, err.Error())
	}
	sess := &bridge.Session{Backend: be, Log: logLine, RequestPerms: darwin.RequestPerms}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		_ = listener.Close()
	}()

	writeBridgeBanner(stderr)
	logLine("bridge started")
	for {
		conn, err := listener.Accept()
		if err != nil {
			if errors.Is(err, darwin.ErrListenerClosed) || ctx.Err() != nil {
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
// ~/Library/Logs/gotto-hando/bridge.log for append and returns a
// one-line-per-run/error sink writing "<RFC3339 timestamp> <line>\n" to
// it, plus a closer. If the log cannot be opened (no $HOME, permission
// error), logging falls back to stderr rather than aborting the bridge
// over a logging failure - the bridge's own operation does not depend on
// the log. Identical shape to dispatch_windows.go's openBridgeLog, modulo
// the log path (%LOCALAPPDATA% there, $HOME here).
func openBridgeLog(stderr io.Writer) (logLine func(string), closeFn func()) {
	home, err := os.UserHomeDir()
	if err != nil {
		fmt.Fprintln(stderr, "warning: $HOME not set, bridge.log disabled")
		return func(string) {}, func() {}
	}
	path := filepath.Join(home, "Library", "Logs", "gotto-hando", "bridge.log")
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

// shouldForwardToBridge is darwin's half of dispatch.go's per-GOOS
// forwarding seam (help-remote.txt SESSION BRIDGE "Detection",
// 260908-feat-remote-ssh Phase 2): every ssh-started run goes to
// `gotto-hando --bridge`. Query-only runs must take this path too: qinfo,
// qdisp and qmouse describe the desktop that later GUI operations use, not
// the ssh-side process. Session exemptions remain a Preflight policy only;
// they must not decide transport routing.
func shouldForwardToBridge(_ *ir.Sequence) bool {
	return darwin.IsRemoteSession()
}

// dialBridge is a seam over darwin.DialBridge so tests can substitute a
// net.Pipe() end driven by an in-process bridge.Session instead of a real
// unix socket. Unlike windows's DialBridge, darwin's takes no name
// argument (the socket path is already per-user under $HOME) - the two
// files never compile together, so the differing seam function type is
// fine.
var dialBridge = darwin.DialBridge

// forwardToBridge connects to the current user's session bridge.
func forwardToBridge(ctx context.Context, opts parsedOptions, seq *ir.Sequence, stdout, stderr io.Writer, abort func(output.ErrorCode, string) int) int {
	if err := ctx.Err(); err != nil {
		return abort(output.ECanceled, "run canceled")
	}
	conn, err := dialBridge()
	if err != nil {
		return abort(output.ESession, "start `gotto-hando --bridge` in the logged-on GUI session")
	}
	defer conn.Close()

	return runBridgeRequest(ctx, conn, opts, seq, stdout, abort)
}
