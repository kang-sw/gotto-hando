package main

import (
	"bufio"
	"context"
	"io"
	"os/exec"
	"strings"
	"time"

	"github.com/kang-sw/gotto-hando/internal/ir"
	"github.com/kang-sw/gotto-hando/internal/output"
	"github.com/kang-sw/gotto-hando/internal/remote"
)

// defaultTimeoutMS is --timeout's default (help.txt OPTIONS :56-59,
// LIMITS "--timeout default 300s").
const defaultTimeoutMS = 300_000

// scannerMaxBuf bounds one relayed JSONL line's size (a capture's inline
// base64 can be far larger than the 64 KiB INPUT line limit) - matches
// dispatch_windows.go's bridge forwarder buffer exactly.
const scannerMaxBuf = 16 * 1024 * 1024

// remoteBinName resolves --remote-bin (default "gotto-hando", help.txt
// OPTIONS :64-67).
func remoteBinName(opts parsedOptions) string {
	if opts.HasRemoteBin && opts.RemoteBin != "" {
		return opts.RemoteBin
	}
	return "gotto-hando"
}

// sshDeadline is the local kill deadline: --timeout (default 300s) + 5s
// grace (help.txt ERROR POLICY "Connection loss", help-remote.txt HOW IT
// WORKS "the local side additionally kills ssh at deadline + 5s").
func sshDeadline(opts parsedOptions) time.Duration {
	return time.Duration(resolvedTimeoutMS(opts))*time.Millisecond + 5*time.Second
}

// forwardOptionsFrom adapts parsedOptions into internal/remote's
// ForwardOptions (the two packages cannot share a type: internal/remote
// must stay import-free of cmd/gotto-hando).
func forwardOptionsFrom(opts parsedOptions, requestPerms bool) remote.ForwardOptions {
	return remote.ForwardOptions{
		LocalVersion: version(), Quiet: opts.Quiet, Delay: opts.Delay,
		Timeout: opts.Timeout, KeepGoing: opts.KeepGoing,
		CapOnError: opts.CapOnError, RequestPerms: requestPerms,
	}
}

// sshArgs builds the full `ssh <dest> <remote-bin> local ...` argv.
func sshArgs(opts parsedOptions, fo remote.ForwardOptions) []string {
	args := []string{opts.Dest, remoteBinName(opts)}
	return append(args, remote.BuildForwardArgs(fo)...)
}

// startSSH spawns `ssh <dest> <remote-bin> local ...`, wiring stderr
// directly through (so ssh's own diagnostics and the remote's own
// pre-start stderr - including "version mismatch: ..." and usage errors -
// reach the caller verbatim, help-remote.txt TROUBLESHOOTING) and stdin
// from the given reader. It returns a scanner over the child's stdout.
func startSSH(ctx context.Context, args []string, stdin io.Reader, stderr io.Writer) (cmd *exec.Cmd, scanner *bufio.Scanner, err error) {
	cmd = exec.CommandContext(ctx, "ssh", args...)
	cmd.Stderr = stderr
	cmd.Stdin = stdin
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return nil, nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, nil, err
	}
	sc := bufio.NewScanner(stdoutPipe)
	sc.Buffer(make([]byte, 4096), scannerMaxBuf)
	return cmd, sc, nil
}

// waitForStart reads the remote's first stdout line and reports whether it
// is a "start" event (help-remote.txt HOW IT WORKS step 4: "wait for the
// start object; until then any failure - ssh, binary not found, usage
// error or version mismatch from the remote binary - is exit 3 and
// nothing ran"). It does a single Scan, not a discard loop: the remote
// always emits "start" as its very first stdout line, so any other first
// line (or EOF) is itself the failure. ok is false on EOF or a non-start
// first line; the decoded event (including the remote's real target.os,
// review I1) is only meaningful when ok is true.
func waitForStart(scanner *bufio.Scanner) (remote.StartEvent, bool) {
	if !scanner.Scan() {
		return remote.StartEvent{}, false
	}
	return remote.DecodeStart(scanner.Bytes())
}

// runRemote implements the <dest> ssh wrapper (help-remote.txt HOW IT
// WORKS, help.txt DESTINATIONS :830-864): rewrite [f] payloads locally,
// spawn ssh, relay the remote JSONL stream in the caller's chosen format,
// decoding captures/qclip[f] to local files and restoring err src from
// the local parse.
func runRemote(opts parsedOptions, seq *ir.Sequence, lines []string, stdin io.Reader, stdout, stderr io.Writer, abort func(output.ErrorCode, string) int) int {
	rewritten, qclips, diags := remote.Rewrite(lines, seq)
	if len(diags) > 0 {
		writeDiagnostics(stderr, diags)
		return output.ExitValidation
	}

	args := sshArgs(opts, forwardOptionsFrom(opts, false))
	cancelCtx, stopCancel := newRunCancelContext(opts, stdin)
	defer stopCancel()
	ctx, cancel := context.WithTimeout(cancelCtx, sshDeadline(opts))
	defer cancel()

	stdinText := strings.Join(rewritten, "\n")
	if len(rewritten) > 0 {
		stdinText += "\n"
	}
	cmd, scanner, err := startSSH(ctx, args, strings.NewReader(stdinText), stderr)
	if err != nil {
		return abort(output.EConnect, "ssh spawn failed: "+err.Error())
	}

	startEvt, started := waitForStart(scanner)
	if !started {
		_ = cmd.Wait()
		return abort(output.EConnect, "remote process ended before its start line")
	}

	outDir := output.DefaultOutDir(opts.Out, opts.Dest, newRunID())
	qclipPaths := make(map[int]string, len(qclips))
	for _, q := range qclips {
		qclipPaths[q.Line] = q.FilePath
	}
	rl := &remote.Relay{OutDir: outDir, LocalSeq: seq, QClipPaths: qclipPaths}

	localStart := time.Now()
	var ok, errN, skip int
	// stateUnknownDone is the ERROR POLICY "Connection loss" path for
	// every site AFTER this wrapper has already committed to printing
	// its own start object (line 186 below): the channel dropped with
	// no done/abort received, some results possibly already relayed.
	// It prints ONLY a synthesized done with state=unknown, exit 5 - it
	// must never re-print start, since that would emit a SECOND
	// {"event":"start"} object and break the "exactly one start" byte-
	// identity contract a genuine local run guarantees (review NEW-1,
	// a regression introduced by relay #1's C1 fix, which mistakenly
	// folded WriteStartOS into this same closure for both the pre- and
	// post-start-committed cases). The pre-first-result EOF case below
	// (scanner.Scan failing before line 186 ever runs) is handled
	// inline instead, mirroring runRemoteRequestPerms's own pre-result
	// EOF branch: start has not been printed yet there, so that one
	// site alone prints start + done together. Never routes through
	// abort(): exit 3 (E_CONNECT) is reserved for failures BEFORE the
	// start object arrives (help-remote.txt HOW IT WORKS step 4), and a
	// dropped connection after start is a categorically different, and
	// differently-exit-coded, outcome (review C1).
	stateUnknownDone := func() int {
		_ = cmd.Wait()
		_ = output.WriteDone(stdout, opts.JSONL, remote.SynthesizeDone(ok, errN, skip, localStart))
		return output.ExitStateUnknown
	}

	// A preflight-style "abort" (help.txt OUTPUT "Abort") can only ever be
	// the very first thing after "start" - engine.Run only ever sets
	// Summary.Aborted from Preflight, which always runs before any line
	// executes - so the first post-start line decides the outcome exactly
	// like dispatch_windows.go's forwardToBridge: an abort here must route
	// through the generic abort() closure (matching a direct local run's
	// own preflight-abort contract - plain: nothing on stdout, one stderr
	// line; jsonl: start+abort together) WITHOUT this wrapper's own local
	// start ever reaching stdout. Only once this first line is confirmed
	// NOT an abort does the wrapper commit to printing its own start and
	// begin streaming.
	//
	// A post-start EOF (scanner.Scan returning false right here, before
	// any content line arrives) is NOT an abort - it is the connection-
	// loss case above (review C1): the start object WAS seen, so exit 3
	// ("before its start line") would be factually wrong. This wrapper's
	// own start has NOT been printed yet at this point (line 186 below
	// is what commits to it), so - unlike stateUnknownDone's mid-run
	// sites - this site alone must print start itself before the
	// synthesized done (review NEW-1; mirrors runRemoteRequestPerms's
	// own pre-result EOF branch, which does the same inline start+done).
	if !scanner.Scan() {
		_ = cmd.Wait()
		_ = output.WriteStartOS(stdout, opts.JSONL, opts.Dest, outDir, startEvt.Target.OS)
		_ = output.WriteDone(stdout, opts.JSONL, remote.SynthesizeDone(ok, errN, skip, localStart))
		return output.ExitStateUnknown
	}
	first := append([]byte(nil), scanner.Bytes()...)
	if a, isAbort := remote.DecodeAbort(first); isAbort {
		_ = cmd.Wait()
		return abort(output.ErrorCode(a.Code), a.Msg)
	}

	_ = output.WriteStartOS(stdout, opts.JSONL, opts.Dest, outDir, startEvt.Target.OS)

	line := first
	for {
		if d, isDone := remote.DecodeDone(line); isDone {
			_ = output.WriteDone(stdout, opts.JSONL, output.Done{
				OK: d.OK, Err: d.Err, Skip: d.Skip, ElapsedMS: d.ElapsedMS,
				HeldReleased: d.HeldReleased, StateUnknown: d.State == "unknown",
			})
			_ = cmd.Wait()
			if d.State == "unknown" {
				return output.ExitStateUnknown
			}
			if d.Err > 0 {
				return output.ExitRuntimeFailure
			}
			return output.ExitOK
		}

		res, rawForJSONL, perr := rl.Process(line)
		if perr != nil {
			return stateUnknownDone()
		}
		switch res.Status {
		case "err":
			errN++
		case "skip":
			skip++
		default:
			ok++
		}
		if opts.JSONL && rawForJSONL != nil {
			if _, werr := stdout.Write(append(rawForJSONL, '\n')); werr != nil {
				return stateUnknownDone()
			}
		} else {
			_ = output.WriteResult(stdout, opts.JSONL, opts.Quiet, res)
		}

		if !scanner.Scan() {
			// scanner ended without a done after start: connection lost
			// mid-run, or the local --timeout+5s deadline killed ssh
			// (ERROR POLICY "Connection loss").
			return stateUnknownDone()
		}
		line = append([]byte(nil), scanner.Bytes()...)
	}
}

// runRemoteRequestPerms implements `<dest> --request-perms`
// (help.txt OPTIONS --request-perms, help-remote.txt REMOTE MAC / REMOTE
// WINDOWS): same spawn/start-wait shape as runRemote, but with no stdin
// sequence and a "perms" terminal event instead of "done"
// (help.txt JSONL "--request-perms" :617-619).
func runRemoteRequestPerms(opts parsedOptions, stdin io.Reader, stdout, stderr io.Writer, abort func(output.ErrorCode, string) int) int {
	args := sshArgs(opts, forwardOptionsFrom(opts, true))
	cancelCtx, stopCancel := newRunCancelContext(opts, stdin)
	defer stopCancel()
	ctx, cancel := context.WithTimeout(cancelCtx, sshDeadline(opts))
	defer cancel()

	cmd, scanner, err := startSSH(ctx, args, strings.NewReader(""), stderr)
	if err != nil {
		return abort(output.EConnect, "ssh spawn failed: "+err.Error())
	}

	startEvt, started := waitForStart(scanner)
	if !started {
		_ = cmd.Wait()
		return abort(output.EConnect, "remote process ended before its start line")
	}

	outDir := output.DefaultOutDir(opts.Out, opts.Dest, newRunID())

	// Same peek-before-commit contract as runRemote: a request-perms
	// abort (e.g. E_VALIDATE for a non-macOS remote, help.txt OPTIONS
	// --request-perms) is the first thing after "start" and must never
	// let this wrapper's own local start reach stdout in plain mode.
	if !scanner.Scan() {
		_ = cmd.Wait()
		_ = output.WriteStartOS(stdout, opts.JSONL, opts.Dest, outDir, startEvt.Target.OS)
		_ = output.WriteDone(stdout, opts.JSONL, remote.SynthesizeDone(0, 0, 0, time.Now()))
		return output.ExitStateUnknown
	}
	line := append([]byte(nil), scanner.Bytes()...)

	if a, isAbort := remote.DecodeAbort(line); isAbort {
		_ = cmd.Wait()
		return abort(output.ErrorCode(a.Code), a.Msg)
	}

	_ = output.WriteStartOS(stdout, opts.JSONL, opts.Dest, outDir, startEvt.Target.OS)

	if p, isPerms := remote.DecodePerms(line); isPerms {
		_ = cmd.Wait()
		if opts.JSONL {
			_, _ = stdout.Write(append(line, '\n'))
		} else {
			_, _ = io.WriteString(stdout, "perms=accessibility:"+p.Accessibility+",screen:"+p.Screen+"\n")
		}
		if p.Accessibility == "ok" && p.Screen == "ok" {
			return output.ExitOK
		}
		return output.ExitPreflight
	}

	_ = cmd.Wait()
	_ = output.WriteDone(stdout, opts.JSONL, remote.SynthesizeDone(0, 0, 0, time.Now()))
	return output.ExitStateUnknown
}
