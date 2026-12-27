package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"sync"
	"time"

	"github.com/kang-sw/gotto-hando/internal/bridge"
	"github.com/kang-sw/gotto-hando/internal/ir"
	"github.com/kang-sw/gotto-hando/internal/output"
	"github.com/kang-sw/gotto-hando/internal/remote"
)

// runBridgeRequest shares the request upload, cancel watcher and result
// stream across the Unix socket and the Windows named pipe.
func runBridgeRequest(ctx context.Context, conn io.ReadWriteCloser, opts parsedOptions, seq *ir.Sequence, stdout io.Writer, abort func(output.ErrorCode, string) int) int {
	req, err := bridge.EncodeRequest(seq, bridge.RunEnvelope{
		DeadlineMS: resolvedTimeoutMS(opts),
		KeepGoing:  opts.KeepGoing,
		Quiet:      opts.Quiet,
		CapOnError: opts.CapOnError,
	})
	if err != nil {
		return abort(output.EValidate, err.Error())
	}
	if err := writeBridgeRequest(ctx, conn, append(req, '\n')); err != nil {
		if ctx.Err() != nil {
			return abort(output.ECanceled, "run canceled")
		}
		return abort(output.EConnect, "bridge connection failed: "+err.Error())
	}
	watchCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	stopWatch := startBridgeCancelWatcher(watchCtx, conn)
	defer stopWatch()

	reader := bufio.NewReader(conn)
	if _, ok := waitForStart(reader); !ok {
		return abort(output.EConnect, "bridge connection closed before responding")
	}
	rl := &remote.Relay{
		LocalSeq: seq, OutDir: output.DefaultOutDir(opts.Out, opts.Dest, newRunID()),
		InlineCaptures: opts.InlineCaptures, KeepWireSrc: true,
	}
	return relayStream(reader, opts, rl, runtime.GOOS, stdout, abort, cancel)
}

// readRelayLine allows a burst of inline PNGs to exceed the Scanner limit.
// A final unterminated line is usable only if the entire JSON value arrived.
func readRelayLine(reader *bufio.Reader) ([]byte, bool) {
	line, err := reader.ReadBytes('\n')
	if err != nil && (err != io.EOF || !json.Valid(line)) {
		return nil, false
	}
	line = bytes.TrimSuffix(line, []byte{'\n'})
	return bytes.TrimSuffix(line, []byte{'\r'}), true
}

// relayStream runs after the peer's start. Peek for a preflight abort before
// printing our own start: abort owns its output, even in plain mode. Every
// other path (including immediate EOF) must print exactly one start.
func relayStream(reader *bufio.Reader, opts parsedOptions, rl *remote.Relay, targetOS string, stdout io.Writer, abort func(output.ErrorCode, string) int, cancelBridge context.CancelFunc) int {
	startedAt := time.Now()
	line, more := readRelayLine(reader)
	if a, isAbort := remote.DecodeAbort(line); isAbort {
		return abort(output.ErrorCode(a.Code), a.Msg)
	}
	_ = output.WriteStartOS(stdout, opts.JSONL, opts.Dest, rl.OutDir, targetOS)
	var ok, errN, skip int
	for ; more; line, more = readRelayLine(reader) {
		if d, done := remote.DecodeDone(line); done {
			failures := rl.CaptureWriteErrors
			summary := output.Done{
				OK: d.OK - failures, Err: d.Err + failures, Skip: d.Skip,
				HeldReleased: d.HeldReleased, ElapsedMS: d.ElapsedMS, StateUnknown: d.State == "unknown",
			}
			var err error
			if opts.JSONL && failures == 0 {
				_, err = stdout.Write(append(line, '\n'))
			} else {
				err = output.WriteDone(stdout, opts.JSONL, summary)
			}
			if err != nil {
				break
			}
			if summary.StateUnknown {
				return output.ExitStateUnknown
			}
			if summary.Err > 0 {
				return output.ExitRuntimeFailure
			}
			return output.ExitOK
		}

		before := rl.CaptureWriteErrors
		res, raw, err := rl.Process(line)
		if err != nil {
			break
		}
		if rl.CaptureWriteErrors > before && !opts.KeepGoing && cancelBridge != nil {
			// Ask the existing watcher to cancel once. Keep reading results
			// that raced with cancellation, cleanup warnings and real done.
			cancelBridge()
		}
		if opts.JSONL && raw != nil {
			_, err = stdout.Write(append(raw, '\n'))
		} else {
			err = output.WriteResult(stdout, opts.JSONL, opts.Quiet, res)
		}
		if err != nil {
			break
		}

		switch res.Status {
		case "err":
			errN++
		case "skip":
			skip++
		case "warn":
			// releaseAll warnings are auxiliary, not additional operations.
			if res.Cmd != "kd" && res.Cmd != "md" {
				ok++
			}
		case "ok":
			ok++
		}
	}
	_ = output.WriteDone(stdout, opts.JSONL, remote.SynthesizeDone(ok, errN, skip, startedAt))
	return output.ExitStateUnknown
}

// writePermsResult prints --request-perms' terminal output and returns its
// exit code (help.txt --request-perms :91-108, JSONL "--request-perms"
// :617-619): plain mode writes the existing "perms=accessibility:...,
// screen:...\n" line; --jsonl mode writes the start object followed by the
// perms object (output.WriteStart + output.WritePermsEvent), matching what
// a bridge-forwarded run's own JSONL stream already carries. Shared by
// dispatch_darwin.go's direct (darwin.RequestPerms) and bridge-forwarded
// (over the unix socket) requestPerms paths so both stay byte-identical.
func writePermsResult(opts parsedOptions, stdout io.Writer, accessibility, screen bool) int {
	if opts.JSONL {
		outDir := output.DefaultOutDir(opts.Out, opts.Dest, newRunID())
		_ = output.WriteStart(stdout, true, opts.Dest, outDir)
		_ = output.WritePermsEvent(stdout, accessibility, screen)
	} else {
		fmt.Fprintf(stdout, "perms=accessibility:%s,screen:%s\n", okMissing(accessibility), okMissing(screen))
	}
	if accessibility && screen {
		return output.ExitOK
	}
	return output.ExitPreflight
}

func okMissing(ok bool) string {
	if ok {
		return "ok"
	}
	return "missing"
}

// bridgeCancelGrace bounds how long forwardToBridge waits for the bridge to
// deliver E_CANCELED + done after sending a cancel frame (protects against an
// older v0.2.0 bridge that ignores cancel frames or a wedged peer). Var (not
// const) so tests can shorten the wait.
var bridgeCancelGrace = 5 * time.Second

// writeDeadliner is satisfied by macOS *net.UnixConn, Windows *clientPipeConn,
// and *net.TCPConn/net.Pipe() so writeBridgeRequest can interrupt a blocking
// request upload non-destructively without closing a connection whose full
// request line was already committed.
type writeDeadliner interface {
	SetWriteDeadline(time.Time) error
}

// writeBridgeRequest writes the initial request frame to conn while honoring
// ctx cancellation during a blocking Write (e.g., bridge busy with another run
// and the socket buffer fills). When conn supports SetWriteDeadline, ctx
// cancellation trips the write deadline non-destructively so a request whose
// full bytes were already committed clears the deadline and hands off to
// startBridgeCancelWatcher (sending {"v":1,"cancel":true}\n for E_CANCELED +
// releaseAll + done). Only an incomplete/failed upload or a conn without
// SetWriteDeadline closes conn and returns ctx.Err()/writeErr.
func writeBridgeRequest(ctx context.Context, conn io.ReadWriteCloser, data []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var mu sync.Mutex
	disarmed := false
	closedByWatcher := false
	writeDone := make(chan struct{})
	watchExited := make(chan struct{})
	go func() {
		defer close(watchExited)
		select {
		case <-ctx.Done():
			mu.Lock()
			if !disarmed {
				if wd, ok := conn.(writeDeadliner); ok {
					if err := wd.SetWriteDeadline(time.Unix(1, 0)); err != nil {
						closedByWatcher = true
						_ = conn.Close()
					}
				} else {
					closedByWatcher = true
					_ = conn.Close()
				}
			}
			mu.Unlock()
		case <-writeDone:
		}
	}()
	n, writeErr := conn.Write(data)
	mu.Lock()
	disarmed = true
	closed := closedByWatcher
	mu.Unlock()
	close(writeDone)
	<-watchExited

	if !closed && n == len(data) && (writeErr == nil || errors.Is(writeErr, os.ErrDeadlineExceeded)) {
		if wd, ok := conn.(writeDeadliner); ok {
			if err := wd.SetWriteDeadline(time.Time{}); err != nil {
				_ = conn.Close()
				if cerr := ctx.Err(); cerr != nil {
					return cerr
				}
				return err
			}
		}
		return nil
	}

	_ = conn.Close()
	if cerr := ctx.Err(); cerr != nil {
		return cerr
	}
	if writeErr != nil {
		return writeErr
	}
	return io.ErrShortWrite
}

// startBridgeCancelWatcher monitors ctx after the bridge request has been sent.
// On cancellation, it sends a cancel frame so the bridge stops the in-flight
// run, runs bounded releaseAll, and streams E_CANCELED + done (exit 1) instead
// of forcing exit 5. If the bridge does not finish within bridgeCancelGrace,
// it closes conn as a fallback. Callers must defer the
// returned stop function.
func startBridgeCancelWatcher(ctx context.Context, conn io.ReadWriteCloser) func() {
	doneWatch := make(chan struct{})
	watchExited := make(chan struct{})
	go func() {
		defer close(watchExited)
		select {
		case <-ctx.Done():
			timer := time.AfterFunc(bridgeCancelGrace, func() {
				_ = conn.Close()
			})
			// A late cancel (e.g. a failed final file write) can race with a
			// peer that has already stopped reading. Even if Write fails,
			// allow the pending done to drain within the same grace period.
			_, _ = conn.Write(append(bridge.EncodeCancel(), '\n'))
			<-doneWatch
			timer.Stop()
		case <-doneWatch:
		}
	}()
	return func() {
		close(doneWatch)
		_ = conn.Close()
		<-watchExited
	}
}
