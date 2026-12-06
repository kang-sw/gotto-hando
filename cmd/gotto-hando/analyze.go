package main

import (
	"fmt"
	"io"
	"math"
	"sort"
	"time"

	"github.com/kang-sw/gotto-hando/internal/ir"
	"github.com/kang-sw/gotto-hando/internal/output"
	"github.com/kang-sw/gotto-hando/internal/syntax"
)

const maxTimeoutMS = math.MaxInt64 / int64(time.Millisecond)

// validateTimeout parses --timeout (default 300s / 300000ms). Non-empty values
// must be valid positive durations under DURATIONS grammar (syntax.ParseDurationMS).
func validateTimeout(raw string) (int, error) {
	if raw == "" {
		return defaultTimeoutMS, nil
	}
	ms, ok := syntax.ParseDurationMS(raw)
	if !ok || ms <= 0 || int64(ms) > maxTimeoutMS {
		return 0, fmt.Errorf("invalid --timeout %q: must be a positive duration", raw)
	}
	return ms, nil
}

// resolvedTimeoutMS returns the validated timeout in milliseconds for opts,
// falling back to defaultTimeoutMS (300000) for callers (such as unit tests)
// that construct parsedOptions directly without running validateTimeout.
func resolvedTimeoutMS(opts parsedOptions) int {
	if opts.TimeoutMS > 0 {
		return opts.TimeoutMS
	}
	if opts.Timeout != "" {
		if ms, ok := syntax.ParseDurationMS(opts.Timeout); ok && ms > 0 && int64(ms) <= maxTimeoutMS {
			return ms
		}
	}
	return defaultTimeoutMS
}

// validateCancelOnStdinEOF rejects --cancel-on-stdin-eof whenever sequence
// input comes from stdin (-f - or implicit piped stdin).
func validateCancelOnStdinEOF(opts parsedOptions, usedStdin bool) error {
	if opts.CancelOnStdinEOF && usedStdin {
		return fmt.Errorf("--cancel-on-stdin-eof requires positional lines or -f <file>")
	}
	return nil
}

// parseAndValidate is EXECUTION steps 1-2 (help.txt:464-471): parse ->
// inline [f] files -> static validate. Shared by --check/--ir (analyze)
// and the local-run dispatch path (dispatch.go), which both stop before
// connect the same way on a diagnostic.
func parseAndValidate(opts parsedOptions, lines []string) (*ir.Sequence, []ir.Diagnostic) {
	defaults := ir.DefaultState()
	if opts.Delay != "" {
		if ms, ok := syntax.ParseDurationMS(opts.Delay); ok {
			defaults.DelayMS = ms
		}
	}

	seq, diags := syntax.Parse(lines, defaults)
	diags = append(diags, syntax.Inline(seq)...)
	diags = append(diags, ir.Validate(seq, len(lines))...)
	return seq, diags
}

// writeDiagnostics prints every parse (E_SYNTAX) or validation (E_VALIDATE)
// diagnostic sorted by line/col, one "<CODE> line <n> col <c>: <message>"
// line followed by the indented source line (help.txt EXECUTION
// :464-471). Shared by analyze and the local-run dispatch path.
func writeDiagnostics(stderr io.Writer, diags []ir.Diagnostic) {
	sort.SliceStable(diags, func(i, j int) bool {
		if diags[i].Line != diags[j].Line {
			return diags[i].Line < diags[j].Line
		}
		return diags[i].Col < diags[j].Col
	})
	for _, d := range diags {
		fmt.Fprintf(stderr, "%s line %d col %d: %s\n", d.Code, d.Line, d.Col, d.Msg)
		if d.Src != "" {
			fmt.Fprintf(stderr, "  %s\n", d.Src)
		}
	}
}

// analyze implements the --check and --ir paths (EXECUTION steps 1-2,
// help.txt:464-471): parse -> inline [f] files -> static validate, stopping
// before connect. The parse/validation failure contract (the normative
// help.txt EXECUTION/OUTPUT edit that ships with this code) is:
//
//   - on failure: stdout stays EMPTY in both plain and --jsonl; every error
//     is written to stderr as "<CODE> line <n> col <c>: <message>" followed
//     by the source line indented two spaces; ALL errors are reported before
//     exit; exit 2. CODE is the actual code (E_SYNTAX for parse, E_VALIDATE
//     for validation), not a hardcoded prefix.
//   - --check success: stdout "ok <n> lines" (n = source line count,
//     including blank/comment lines), exit 0.
//   - --ir success: stdout the IR JSON document, exit 0.
func analyze(opts parsedOptions, lines []string, stdout, stderr io.Writer) int {
	seq, diags := parseAndValidate(opts, lines)

	if len(diags) > 0 {
		writeDiagnostics(stderr, diags)
		return output.ExitValidation
	}

	if opts.IR {
		b, err := ir.Marshal(seq)
		if err != nil {
			fmt.Fprintf(stderr, "abort: %s (%s)\n", err, output.EUnknown)
			return output.ExitPreflight
		}
		_, _ = stdout.Write(b)
		return output.ExitOK
	}

	// --check success.
	fmt.Fprintf(stdout, "ok %d lines\n", len(lines))
	return output.ExitOK
}
