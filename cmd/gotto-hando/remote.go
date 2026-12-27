package main

import (
	"bufio"
	"context"
	"io"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/kang-sw/gotto-hando/internal/ir"
	"github.com/kang-sw/gotto-hando/internal/output"
	"github.com/kang-sw/gotto-hando/internal/remote"
)

// defaultTimeoutMS is --timeout's default (help.txt OPTIONS :56-59,
// LIMITS "--timeout default 300s").
const defaultTimeoutMS = 300_000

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
// from the given reader. It returns a buffered reader over the child's stdout.
func startSSH(ctx context.Context, args []string, stdin io.Reader, stderr io.Writer) (cmd *exec.Cmd, reader *bufio.Reader, err error) {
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
	return cmd, bufio.NewReader(stdoutPipe), nil
}

// waitForStart requires start on the first line. An SSH failure before
// this point is E_CONNECT, even when the remote binary printed diagnostics.
func waitForStart(reader *bufio.Reader) (remote.StartEvent, bool) {
	line, ok := readRelayLine(reader)
	if !ok {
		return remote.StartEvent{}, false
	}
	return remote.DecodeStart(line)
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
	cmd, reader, err := startSSH(ctx, args, strings.NewReader(stdinText), stderr)
	if err != nil {
		return abort(output.EConnect, "ssh spawn failed: "+err.Error())
	}

	startEvt, started := waitForStart(reader)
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

	// SSH sends the sequence up front on stdin and has no cancel channel.
	// Even without -k, a local E_CAPTURE drains to the real remote done so
	// later results and held_released reflect what actually ran.
	wait := sync.OnceFunc(func() { _ = cmd.Wait() })
	defer wait()
	code := relayStream(reader, opts, rl, startEvt.Target.OS, stdout, func(code output.ErrorCode, msg string) int {
		// Finish copying SSH diagnostics before abort writes to the same stderr.
		wait()
		return abort(code, msg)
	}, nil)
	if code == output.ExitStateUnknown {
		// A malformed stream can leave ssh blocked writing unread stdout.
		cancel()
	}
	return code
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

	cmd, reader, err := startSSH(ctx, args, strings.NewReader(""), stderr)
	if err != nil {
		return abort(output.EConnect, "ssh spawn failed: "+err.Error())
	}

	startEvt, started := waitForStart(reader)
	if !started {
		_ = cmd.Wait()
		return abort(output.EConnect, "remote process ended before its start line")
	}

	outDir := output.DefaultOutDir(opts.Out, opts.Dest, newRunID())

	// Same peek-before-commit contract as runRemote: a request-perms
	// abort (e.g. E_VALIDATE for a non-macOS remote, help.txt OPTIONS
	// --request-perms) is the first thing after "start" and must never
	// let this wrapper's own local start reach stdout in plain mode.
	line, ok := readRelayLine(reader)
	if !ok {
		_ = cmd.Wait()
		_ = output.WriteStartOS(stdout, opts.JSONL, opts.Dest, outDir, startEvt.Target.OS)
		_ = output.WriteDone(stdout, opts.JSONL, remote.SynthesizeDone(0, 0, 0, time.Now()))
		return output.ExitStateUnknown
	}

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
