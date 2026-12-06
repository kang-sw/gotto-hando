package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"time"

	"github.com/kang-sw/gotto-hando/internal/bridge"
	"github.com/kang-sw/gotto-hando/internal/engine"
	"github.com/kang-sw/gotto-hando/internal/output"
)

// bridge_relay.go holds the bridge-forwarding wire-decode/relay helpers
// shared by every platform that has a local->bridge forwarding path
// (currently windows's dispatch_windows.go and darwin's
// dispatch_darwin.go, 260908-feat-remote-ssh Phase 0/2). It carries no
// build tag - it imports nothing platform-specific - so both files' own
// forwardToBridge/requestPerms implementations can call these symbols
// directly instead of duplicating them per GOOS.

// decodeAbortEvent reports whether line is a bridge "abort" event
// (internal/output.WriteAbortEvent's jsonl shape) and, if so, its code/msg.
func decodeAbortEvent(line []byte) (code output.ErrorCode, msg string, ok bool) {
	var v struct {
		Event string `json:"event"`
		Code  string `json:"code"`
		Msg   string `json:"msg"`
	}
	if json.Unmarshal(line, &v) != nil || v.Event != "abort" {
		return "", "", false
	}
	return output.ErrorCode(v.Code), v.Msg, true
}

// wireDone is the bridge "done" event's decoded shape (internal/output.
// WriteDone's jsonl fields).
type wireDone struct {
	Event        string `json:"event"`
	OK           int    `json:"ok"`
	Err          int    `json:"err"`
	Skip         int    `json:"skip"`
	ElapsedMS    int64  `json:"elapsed_ms"`
	HeldReleased int    `json:"held_released"`
	State        string `json:"state"`
}

func decodeDoneEvent(line []byte) (wireDone, bool) {
	var d wireDone
	if json.Unmarshal(line, &d) != nil || d.Event != "done" {
		return wireDone{}, false
	}
	return d, true
}

// resultCounts returns a bridge result's contribution to the forwarder's
// post-start connection-loss summary. It intentionally ignores malformed or
// non-result frames, which relayResult preserves under the existing contract.
//
// The engine's end-of-run held-key/button cleanup writes auxiliary warn
// frames with cmd kd or md. Those frames are visible output, but they do not
// increment engine.Summary.OK (only their originating operation does), so
// they must not inflate a synthesized unknown-state done total. Ordinary
// primary warnings, currently win with multiple matches, still count as OK.
func resultCounts(line []byte) (ok, errN, skip int) {
	var event struct {
		Status string `json:"status"`
		Cmd    string `json:"cmd"`
	}
	if json.Unmarshal(line, &event) != nil {
		return 0, 0, 0
	}
	switch event.Status {
	case "ok":
		return 1, 0, 0
	case "err":
		return 0, 1, 0
	case "skip":
		return 0, 0, 1
	case "warn":
		if event.Cmd == "kd" || event.Cmd == "md" {
			return 0, 0, 0
		}
		return 1, 0, 0
	default:
		return 0, 0, 0
	}
}

// relayResult prints one bridge per-line result event to stdout in
// whichever form the caller asked for. --jsonl forwards the line
// byte-for-byte (the bridge's own writer, internal/output.WriteResult, is
// the exact function the local run path already uses, so the wire shape
// is already identical); plain mode decodes it and rebuilds Detail/Extra
// via engine.ResultDetailFromJSON.
func relayResult(opts parsedOptions, stdout io.Writer, line []byte) error {
	if opts.JSONL {
		_, err := stdout.Write(append(append([]byte(nil), line...), '\n'))
		return err
	}
	var w struct {
		Line   int    `json:"line"`
		Status string `json:"status"`
		Cmd    string `json:"cmd"`
		Src    string `json:"src"`
		Code   string `json:"code"`
		Msg    string `json:"msg"`
	}
	if err := json.Unmarshal(line, &w); err != nil {
		return nil
	}
	res := output.Result{Line: w.Line, Status: w.Status, Cmd: w.Cmd, Src: w.Src, ErrMsg: w.Msg, ErrCode: output.ErrorCode(w.Code)}
	if w.Status != "err" {
		var fields map[string]json.RawMessage
		if json.Unmarshal(line, &fields) == nil {
			if detail, extra, alwaysShow, ok := engine.ResultDetailFromJSON(w.Cmd, fields); ok {
				res.Detail, res.Extra, res.AlwaysShow = detail, extra, alwaysShow
			}
		}
	}
	return output.WriteResult(stdout, false, opts.Quiet, res)
}

// relayDone prints the bridge's "done" event to stdout - verbatim in
// --jsonl mode, reformatted via output.WriteDone in plain mode.
func relayDone(opts parsedOptions, stdout io.Writer, line []byte, d wireDone) error {
	if opts.JSONL {
		_, err := stdout.Write(append(append([]byte(nil), line...), '\n'))
		return err
	}
	return output.WriteDone(stdout, false, output.Done{
		OK: d.OK, Err: d.Err, Skip: d.Skip, ElapsedMS: d.ElapsedMS,
		HeldReleased: d.HeldReleased, StateUnknown: d.State == "unknown",
	})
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
// of forcing exit 5. If writing fails or the bridge does not finish within
// bridgeCancelGrace, it closes conn as a fallback. Callers must defer the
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
			if _, err := conn.Write(append(bridge.EncodeCancel(), '\n')); err != nil {
				timer.Stop()
				_ = conn.Close()
				return
			}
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
