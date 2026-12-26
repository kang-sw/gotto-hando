package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/kang-sw/gotto-hando/assets"
	"github.com/kang-sw/gotto-hando/internal/engine"
	"github.com/kang-sw/gotto-hando/internal/output"
	"github.com/kang-sw/gotto-hando/internal/update"
)

// run implements the Phase 1 priority-ordered decision tree (CONCEPT.md
// ch.12 puts arg parsing / dest resolution / --bridge / --help branching
// directly in cmd/gotto-hando). See the Phase 1 plan
// (ai-docs/.plans/2026-09/08-0843-260907-feat-cli-core-phase1.md) for the
// original ordering; --update (step 2) was added later:
//  1. any --help* flag (leftmost wins) -> print it verbatim, ignore
//     everything else, exit 0.
//  2. --update -> as the only argument, replace this executable with the
//     latest release (update.go), exit 0, 1 or 2; mixed with anything else,
//     --version included, usage error from parseArgs, exit 2.
//  3. --version -> print the version, exit 0.
//  4. --expect-version mismatch -> stderr message, exit 3.
//  5. --bridge -> runs the session bridge (windows: the real named-pipe
//     listener, 260908-feat-remote-ssh Phase 0; every other GOOS: still
//     not implemented, abort E_VALIDATE, exit 2 - unchanged from before
//     this ticket).
//  6. `local --remote-bin ...` -> not implemented, abort E_VALIDATE, exit
//     2 (--remote-bin only matters for dest != "local", step 10 below).
//  7. --request-perms -> dest == "local": the platform's own
//     requestPerms (darwin: real prompts; every other GOOS: usage error);
//     dest != "local": runRemote.go's runRemoteRequestPerms (260908-feat-
//     remote-ssh Phase 1).
//  8. -f and [line ...] both given -> abort E_VALIDATE, exit 2.
//  9. --check / --ir -> collect lines, then parse/inline/validate them
//     (analyze): on failure, empty stdout + E_SYNTAX/E_VALIDATE
//     diagnostics on stderr, exit 2; --check success prints "ok <n>
//     lines" and --ir success prints the IR JSON, both exit 0. Never
//     connects (bypasses dest resolution).
//  10. collect lines and parse/inline/validate them for every remaining
//     invocation (both dest == "local" and dest != "local" need the same
//     local parse - the failure contract is identical to step 9's).
//     dest == "local": build the platform backend (darwin/windows; every
//     other GOOS still aborts E_VALIDATE, dispatch_other.go/dispatch_dryrun.go)
//     and run engine.Run against it, printing Preflight aborts or streaming
//     the start/result/done sequence in both --jsonl and plain modes under
//     signal, --cancel-on-stdin-eof, and --timeout cancellation.
//     dest != "local" (including "", now that a missing dest is no
//     longer special-cased): internal/remote's ssh wrapper
//     (cmd/gotto-hando/remote.go's runRemote, 260908-feat-remote-ssh
//     Phase 1) - help-remote.txt HOW IT WORKS, help.txt DESTINATIONS
//     :830-864.
func run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	return runWithUpdate(args, stdin, stdout, stderr, func() update.Config {
		return update.DefaultConfig(version())
	})
}

// runWithUpdate is run with the --update configuration supplied by the
// caller, so that tests can point it at a local server and a fixture
// executable. updateConfig is called only for a valid --update.
func runWithUpdate(args []string, stdin io.Reader, stdout, stderr io.Writer, updateConfig func() update.Config) int {
	for _, a := range args {
		switch a {
		case "--help":
			fmt.Fprint(stdout, assets.Help)
			return output.ExitOK
		case "--help-macos":
			fmt.Fprint(stdout, assets.HelpMacos)
			return output.ExitOK
		case "--help-windows":
			fmt.Fprint(stdout, assets.HelpWindows)
			return output.ExitOK
		case "--help-remote":
			fmt.Fprint(stdout, assets.HelpRemote)
			return output.ExitOK
		}
	}

	opts, err := parseArgs(args)
	if err != nil {
		fmt.Fprintf(stderr, "usage error: %v\n", err)
		return output.ExitValidation
	}

	if opts.Update {
		return runUpdate(updateConfig(), stdout, stderr)
	}

	if opts.Version {
		fmt.Fprintln(stdout, version())
		return output.ExitOK
	}

	if opts.HasExpectVersion && opts.ExpectVersion != version() {
		fmt.Fprintf(stderr, "version mismatch: remote %s, expected %s\n", version(), opts.ExpectVersion)
		return output.ExitConnect
	}

	abort := func(code output.ErrorCode, msg string) int {
		outDir := output.DefaultOutDir(opts.Out, opts.Dest, newRunID())
		if opts.JSONL {
			_ = output.WriteAbort(stdout, true, opts.Dest, outDir, code, msg)
		} else {
			_ = output.WriteAbort(stderr, false, opts.Dest, outDir, code, msg)
		}
		return output.AbortExit(code)
	}

	if opts.Bridge {
		return runBridge(opts, stdout, stderr, abort)
	}

	validationFail := func(msg string) int {
		if opts.Check || opts.IR {
			_ = output.WriteAbortEvent(stderr, false, output.EValidate, msg)
			return output.ExitValidation
		}
		return abort(output.EValidate, msg)
	}

	timeoutMS, err := validateTimeout(opts.Timeout)
	if err != nil {
		return validationFail(err.Error())
	}
	opts.TimeoutMS = timeoutMS

	// --remote-bin only matters once ssh is actually spawned (dest !=
	// "local"); `local --remote-bin ...` keeps its pre-260908-feat-
	// remote-ssh usage-error message (help.txt "--remote-bin PATH <dest>
	// only").
	if opts.HasRemoteBin && opts.Dest == "local" {
		return abort(output.EValidate, "--remote-bin not implemented")
	}
	if opts.RequestPerms {
		if opts.Dest != "local" {
			return runRemoteRequestPerms(opts, stdin, stdout, stderr, abort)
		}
		return requestPerms(opts, stdout, stderr, abort)
	}

	if opts.HasFile && len(opts.Lines) > 0 {
		return abort(output.EValidate, "-f and [line ...] cannot be mixed")
	}

	if opts.CancelOnStdinEOF && willUseStdin(opts.File, opts.HasFile, opts.Lines, stdin) {
		return validationFail(validateCancelOnStdinEOF(opts, true).Error())
	}

	if opts.Check || opts.IR {
		lines, usedStdin, err := collectLines(opts.File, opts.HasFile, opts.Lines, stdin)
		if err != nil {
			fmt.Fprintf(stderr, "usage error: %v\n", err)
			return output.ExitValidation
		}
		if err := validateCancelOnStdinEOF(opts, usedStdin); err != nil {
			return validationFail(err.Error())
		}
		return analyze(opts, lines, stdout, stderr)
	}

	lines, usedStdin, err := collectLines(opts.File, opts.HasFile, opts.Lines, stdin)
	if err != nil {
		fmt.Fprintf(stderr, "usage error: %v\n", err)
		return output.ExitValidation
	}
	if err := validateCancelOnStdinEOF(opts, usedStdin); err != nil {
		return validationFail(err.Error())
	}
	seq, diags := parseAndValidate(opts, lines)
	if len(diags) > 0 {
		writeDiagnostics(stderr, diags)
		return output.ExitValidation
	}

	if opts.Dest == "local" {
		// On macOS and Windows, an ssh-started (or otherwise non-console)
		// session forwards every run to `gotto-hando --bridge` instead of
		// touching the ssh-side backend. This includes query-only diagnostics,
		// which must describe the same GUI session later operations will use.
		// shouldForwardToBridge is false on every other GOOS, so this branch is
		// a no-op there (help-remote.txt SESSION BRIDGE "Detection").
		// forwardToBridge prints its own start object; it is unaffected by the
		// dest!="local" ssh transport.
		if shouldForwardToBridge(seq) {
			clientCtx, stopClient := newRunCancelContext(opts, stdin)
			defer stopClient()
			return forwardToBridge(clientCtx, opts, seq, stdout, stderr, abort)
		}

		outDir := output.DefaultOutDir(opts.Out, opts.Dest, newRunID())

		if opts.JSONL {
			_ = output.WriteStart(stdout, true, opts.Dest, outDir)
			be, err := newLocalBackend()
			if err != nil {
				_ = output.WriteAbortEvent(stdout, true, output.EValidate, err.Error())
				return output.AbortExit(output.EValidate)
			}
			baseCtx, stopBase := newLocalRunContext(opts, stdin)
			defer stopBase()
			runCtx, cancelWrite := context.WithCancel(baseCtx)
			defer cancelWrite()
			sum := engine.Run(runCtx, be, seq, engine.RunOptions{
				KeepGoing: opts.KeepGoing, CapOnError: opts.CapOnError,
				OutDir: outDir, InlineCaptures: opts.InlineCaptures,
				OnResult: func(r output.Result) {
					if werr := output.WriteResult(stdout, true, opts.Quiet, r); werr != nil {
						cancelWrite()
					}
				},
			})
			if sum.Aborted {
				_ = output.WriteAbortEvent(stdout, true, sum.AbortCode, sum.AbortMsg)
				return output.AbortExit(sum.AbortCode)
			}
			_ = output.WriteDone(stdout, true, sum.Done)
			return sum.Exit
		}

		be, err := newLocalBackend()
		if err != nil {
			return abort(output.EValidate, err.Error())
		}
		baseCtx, stopBase := newLocalRunContext(opts, stdin)
		defer stopBase()
		runCtx, cancelWrite := context.WithCancel(baseCtx)
		defer cancelWrite()
		sum := engine.Run(runCtx, be, seq, engine.RunOptions{
			KeepGoing: opts.KeepGoing, CapOnError: opts.CapOnError,
			OutDir: outDir, InlineCaptures: opts.InlineCaptures,
			OnStart: func() {
				if werr := output.WriteStart(stdout, false, opts.Dest, outDir); werr != nil {
					cancelWrite()
				}
			},
			OnResult: func(r output.Result) {
				if werr := output.WriteResult(stdout, false, opts.Quiet, r); werr != nil {
					cancelWrite()
				}
			},
		})
		if sum.Aborted {
			return abort(sum.AbortCode, sum.AbortMsg)
		}
		_ = output.WriteDone(stdout, false, sum.Done)
		return sum.Exit
	}

	// 260908-feat-remote-ssh Phase 1: <dest> != "local" runs the ssh
	// wrapper (help-remote.txt HOW IT WORKS, help.txt DESTINATIONS
	// :830-864) instead of the old "remote destinations not implemented"
	// stub.
	return runRemote(opts, seq, lines, stdin, stdout, stderr, abort)
}

// watchStdinEOF cancels the returned context as soon as reading r returns EOF
// or any error. Used when --cancel-on-stdin-eof is set.
func watchStdinEOF(parent context.Context, r io.Reader) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(parent)
	go func() {
		var buf [256]byte
		for {
			_, err := r.Read(buf[:])
			if err != nil {
				cancel()
				return
			}
			if ctx.Err() != nil {
				return
			}
		}
	}()
	return ctx, cancel
}

// newRunCancelContext builds the base signal + optional stdin-EOF cancellation
// context shared by direct local, bridge-forwarded, and remote ssh runs.
func newRunCancelContext(opts parsedOptions, stdin io.Reader) (context.Context, context.CancelFunc) {
	sigCtx, stopSig := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	if !opts.CancelOnStdinEOF {
		return sigCtx, stopSig
	}
	stdinCtx, cancelStdin := watchStdinEOF(sigCtx, stdin)
	return stdinCtx, func() {
		cancelStdin()
		stopSig()
	}
}

// newLocalRunContext wraps newRunCancelContext with the validated whole-run
// --timeout deadline (default 300s).
func newLocalRunContext(opts parsedOptions, stdin io.Reader) (context.Context, context.CancelFunc) {
	baseCtx, stopBase := newRunCancelContext(opts, stdin)
	timeoutCtx, cancelTimeout := context.WithTimeout(baseCtx, time.Duration(resolvedTimeoutMS(opts))*time.Millisecond)
	return timeoutCtx, func() {
		cancelTimeout()
		stopBase()
	}
}

// newRunID generates the "<run-id>" path component used only to populate
// the JSONL start/abort object's "out" field in Phase 1 - no directory is
// created, so any reasonably distinct string works.
func newRunID() string {
	return time.Now().UTC().Format("20060102T150405.000Z")
}
