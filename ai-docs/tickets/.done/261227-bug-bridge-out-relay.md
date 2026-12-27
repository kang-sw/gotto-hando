---
title: "브릿지 포워딩 시 --out 캡처 파일 저장 누락 및 공용 릴레이 버그 수정"
related:
  261227-bug-qclip-file-local-and-bridge: deferred follow-up for direct-local and bridge qclip[f] file-writing parity
sage-review-design: completed
sage-review-completeness: completed
sage-review-design-reviewed: 07e97cdf3c7c7cea
sage-review-completeness-reviewed: 07e97cdf3c7c7cea
promoted: 2026-12-27
completed: 2026-12-27
---

# Fix bridge-forwarded --out capture saving and shared relay file-corruption bugs

## Background

During Werkschaft's remote SSH desktop-control integration (`gotto-hando v0.2.1`), a contract break was verified on both macOS and Windows whenever `gotto-hando local ... --out <dir>` forwards execution through `--bridge` (without `--inline-captures`):

- `internal/bridge/wire.go` (`RunEnvelope` / `EncodeRequest`) omits `OutDir`, and `internal/bridge/session.go` (`Session.Handle`, `#L156-L167`) leaves `engine.RunOptions.OutDir` zero and hardcodes `InlineCaptures: true`.
- Because `InlineCaptures == true`, `internal/engine/capture.go` (`#L135-L143`) skips `WriteCaptureFile` and emits base64-encoded PNG data in JSONL.
- `cmd/gotto-hando/bridge_relay.go` (`relayResult`, `#L100-L126`) passes JSONL straight through (dumping raw base64 onto stdout even when `--inline-captures` is unset, writing zero PNG files and creating no output directory), prints bare `N ok cap` in plain mode without path/dimensions (because `engine.ResultDetailFromJSON` at `internal/engine/wire_result.go#L12-L159` excludes `cap`), and drops capture lines under `-q` (`AlwaysShow` stays `false`, against `assets/help.txt#L73-L74`).

Auditing `internal/remote/relay.go` (which already decodes inline PNGs for `ssh <dest>`) for reuse revealed two live file-corruption bugs and a write-error mismatch that must be fixed rather than inherited:

- **Bug A (`skip` file truncation):** `internal/remote/relay.go` (`Process`, `#L75-L109`) returns early only for `status == "err"`. A `skip cap` or `skip qclip[f]` result falls through to file writing, truncating any explicit target file to 0 bytes; `processCapture` (`#L198-L200`) additionally rewrites `skip cap` (and `warn cap`) status to `"ok"`, while `skip qclip[f]` preserves `"skip"` after truncating the target file via `WriteQClipFile` (`#L222-L232`).
- **Bug B (`--cap-on-error` input overwrite):** The extra error-capture result carries the failed op's line number (`internal/engine/run.go#L234-L255`, `internal/engine/capture.go#L169-L186`). `internal/remote/relay.go` (`#L146-L152`) looks up that line's `FilePath` — which may be an input file such as `paste[f]./cmd.py` or a failed `cap[]./shot.png` — and overwrites it with the error PNG while labeling it from the failed op (or `cap`) instead of `error`.
- **Write-error mismatch:** When `WriteCaptureFile` fails (`internal/remote/relay.go#L163-L173`), `internal/remote/relay.go` returns an error that causes `cmd/gotto-hando/remote.go` (`#L214-L217`) to emit `state=unknown` (exit 5) while hiding the error message and ignoring `-k`, rather than matching direct local `E_CAPTURE` (exit 1, honoring `-k`).

## Decisions

- **(31) Fix scope and deferred follow-up (`31=a`):**
  - Decode bridge-returned inline PNG captures on the client side and write them locally using `engine.CapturePath` / `engine.WriteCaptureFile` naming and directory-creation semantics whenever `--inline-captures` is unset (honoring `--out <dir>`, `$GOTTO_HANDO_OUT`, default out dir, and explicit `cap[path]`).
  - Suppress base64 blobs on stdout when `--inline-captures` is unset, emitting file-backed JSONL (`path` / `frames[].path`) and plain (`<path> WxH origin=x,y scale=f`) output; keep capture lines printed under `-q` (`AlwaysShow` per `assets/help.txt`).
  - Preserve verbatim JSONL passthrough when `--inline-captures` is set (required by `ssh <dest>` invoking remote `gotto-hando local --jsonl --inline-captures` through a bridge), and format plain + `--inline-captures` output as `(inline) WxH origin=x,y scale=f`.
  - Fix both live data-destruction bugs in `internal/remote/relay.go` so `--bridge` and `ssh` both benefit:
    1. Trigger capture / `qclip[f]` file side effects only for `status == "ok"` or `status == "warn"`; `skip` and `err` lines pass through untouched without writing or truncating files or rewriting status.
    2. Identify `--cap-on-error` extra capture results (a `cap` result for a line whose op is not `ir.KindCapture`, or following an `err` result on the same line) and always write them under `<out>` with label `"error"` and no explicit `FilePath` override.
  - Handle local `WriteCaptureFile` errors as `err` results (`code: "E_CAPTURE"`, exit 1, honoring `-k` keep-going, updating client `done.ok`/`done.err` counts, and sending the existing cancel frame on bridge fail-fast when `!keep_going`) instead of silent exit 0 or `state=unknown` exit 5.
  - Keep `-f <seq>` local reading, `--timeout`, `--cancel-on-stdin-eof`, and `--inline-captures` semantics intact.
  - *Rejected:* Minimal bridge-only copy-paste leaving `internal/remote/relay.go` bugs A & B live on SSH and duplicating PNG decode/write logic.
  - *Deferred:* Direct-local and bridge `qclip[f]` local file-writing parity is split into standalone backlog ticket `261227-bug-qclip-file-local-and-bridge`.
- **(32) Client-only architecture and bridge forwarder consolidation (`32=ok`):**
  - Make zero changes to the bridge wire protocol (`internal/bridge/wire.go` `RunEnvelope` and `internal/bridge/session.go` `Session.Handle`), because the bridge already emits inline PNG frames and the client already holds the parsed IR (`cap` label and explicit `FilePath`). Existing `v0.2.1` bridges remain bidirectionally compatible without a minor bump.
  - Share the hardened relay logic in `internal/remote/relay.go` with `cmd/gotto-hando/bridge_relay.go` and deduplicate the shared forwarding/relay logic currently duplicated between `cmd/gotto-hando/dispatch_darwin.go` and `cmd/gotto-hando/dispatch_windows.go`.
- **(33) Remove 16 MiB line-length cap for relayed JSONL streams (auto-confirmed technical):**
  - Replace the fixed 16 MiB `bufio.Scanner` buffer in the consolidated bridge forwarder (`cmd/gotto-hando/bridge_relay.go`, replacing `dispatch_darwin.go#L233` and `dispatch_windows.go#L193`) and in `cmd/gotto-hando/remote.go` (`scannerMaxBuf`, `#L23`) with a `bufio.Reader`-based line reader (`ReadBytes('\n')` trimming `\r\n`/`\n`) so large burst captures (`cap n=` up to 120 frames, where >12 MiB of PNGs exceed 16 MiB in base64) succeed without spurious `state=unknown` (exit 5) failures and with zero wire changes.
  - *Rejected:* Keeping the 16 MiB cap as a documented restriction (contradicts burst `frames[]` support over `--bridge` and `ssh` when direct `local` succeeds).
- **(34) SSH (`cmd/gotto-hando/remote.go`) behavior on client-side `WriteCaptureFile` error (`34=a`):**
  - Over SSH (`cmd/gotto-hando/remote.go`), when a local `WriteCaptureFile` fails, emit the `E_CAPTURE` err result, keep draining until the remote process's real `done` arrives, adjust `done.ok`/`done.err` counts for local write errors, and exit `1` (preserving truthful `done` and `held_released` with zero protocol change).
  - Document explicitly that `-k` (`keep_going`) fail-fast stops subsequent ops over `--bridge` via the existing cancel frame, whereas over SSH there is no cancel channel (stdin is sent upfront via `strings.NewReader` with `-f -`), so subsequent remote ops still drain to the remote `done` while the client reports `E_CAPTURE` and exits `1`.
  - *Rejected:* Killing `ssh` to emit `state=unknown` (exit `5`) on `!keep_going` (breaks the exit-1 contract for local write failures), or killing `ssh` and synthesizing `skip` and a clean `done` (claims unverified `held_released` and remote stop boundary).

## Constraints

- **Bidirectional bridge compatibility (`AGENTS.md` Architecture Rule 1):** No bridge wire protocol change. A new client talking to an unmodified `v0.2.1` bridge must write `--out` captures locally; an older `v0.2.1` client talking to a new bridge must observe identical behavior.
- **No `qclip[f]` engine/bridge scope creep:** Direct-local and bridge `qclip[f]` file writing is out of scope here (`261227-bug-qclip-file-local-and-bridge`); existing SSH `qclip[f]` writeback remains intact except for fixing the `skip` truncation bug (`WriteQClipFile` error conversion to `E_CLIPBOARD` is also deferred to `261227-bug-qclip-file-local-and-bridge`).
- **No extra `--cap-on-error` after client-side write failure:** Because the bridge/remote engine sees inline PNG encoding as `ok` and no wire change is permitted (`(32)`, Architecture Rule 1), a client-side `WriteCaptureFile` failure over `--bridge` or SSH does not trigger an extra `--cap-on-error` capture (unlike direct `local`, where write failure occurs inside the engine).
- **Cross-platform purity:** `CGO_ENABLED=0` builds for `darwin/arm64`, `darwin/amd64`, and `windows/amd64` must stay green, and `scripts/vet.sh` must pass.
- **Release versioning stays separate:** Do not bump `assets/help.txt` version from `0.2.1` to `0.2.2` in this ticket; version bump and tagging happen in `/lead-ship`.
- Convention: ai-docs/manuals/release-installation.md (declared for scripts/install.*, scripts/install_test.*, scripts/release.sh, scripts/vet.sh, .github/workflows/**)

## Prior Decisions

- 260908-feat-remote-ssh (2026-09-08, Decisions): "Remote = ssh wrapper. A non-local destination runs ssh <dest> <remote-bin> local --jsonl --inline-captures --expect-version <local version> <forwarded options> -f -" — bearing: constrains
- 933f885 (2026-09-09, commit): "Relay.Process returns rawForJSONL (the original wire bytes) whenever a line needs no local rewrite ... so --jsonl relaying is byte-for-byte passthrough for every command except cap and err" — bearing: supports
- a756fb7 (2026-09-09, commit): "Moves decodeAbortEvent/wireDone/decodeDoneEvent/relayResult/relayDone out of dispatch_windows.go verbatim into a new, build-tag-free cmd/gotto-hando/bridge_relay.go" — bearing: supports
- 52f2964 (2026-09-09, commit): "Summary.Aborted can only ever come from Preflight, always the very first thing after 'start', never after any per-line result has been emitted" — bearing: constrains
- bd85972 (2026-09-09, commit): "Chose two separate call sites over a shared closure ... stop double-printing start on the mid-run connection-loss path" — bearing: constrains
- f7d3788 (2026-12-06, commit): "Using SetWriteDeadline(time.Unix(1, 0)) non-destructively ... lets writeBridgeRequest branch ... hand off to startBridgeCancelWatcher" — bearing: constrains

## Route Facts

| fact | value | evidence |
|---|---|---|
| scope.span | multi-file | internal/remote/relay.go, cmd/gotto-hando/bridge_relay.go, cmd/gotto-hando/dispatch_darwin.go, cmd/gotto-hando/dispatch_windows.go, cmd/gotto-hando/remote.go, assets/help-remote.txt, plus tests in internal/remote/ and cmd/gotto-hando/ |
| scope.surface | cross-module | shared internal/remote.Relay contract consumed by cmd/gotto-hando/remote.go and cmd/gotto-hando/bridge_relay.go; no CLI flag or bridge wire-protocol change |
| scope.new_public_symbol | no | no new CLI flags, error codes, or bridge wire fields; extends existing internal/remote.Relay and unexported cmd/gotto-hando helpers |
| scope.new_type_contract | yes | updated internal/remote.Relay.Process contract surfacing local WriteCaptureFile E_CAPTURE results and fail-fast/count signals to cmd/gotto-hando/bridge_relay.go and cmd/gotto-hando/remote.go |
| scope.test_surface | existing | existing internal/remote/relay_test.go, cmd/gotto-hando/bridge_relay_test.go, cmd/gotto-hando/dispatch_darwin_test.go, cmd/gotto-hando/dispatch_windows_test.go, cmd/gotto-hando/remote_test.go |
| complexity.reuse_points | confirmed | engine.CapturePath/WriteCaptureFile at internal/engine/capture.go#L49-L91; internal/remote.Relay at internal/remote/relay.go#L23-L243; bridge.EncodeCancel at internal/bridge/wire.go#L86-L110; writeBridgeRequest/startBridgeCancelWatcher at cmd/gotto-hando/bridge_relay.go#L192-L283; withBridgeSession helpers in dispatch_darwin_test.go#L40-L73 and dispatch_windows_test.go#L27-L64 |
| complexity.side_effect_risk | moderate | writes local PNG files and creates output directories on client disk; fixes file-truncation and input-file-overwrite bugs in internal/remote/relay.go; touches bridge fail-fast cancel framing |
| risk.correctness | moderate | must preserve skip/warn/err semantics, identify --cap-on-error captures vs primary ops, adjust client done.ok/done.err counts and exit codes on local write failures, and preserve verbatim --inline-captures JSONL passthrough for nested SSH-to-bridge runs |
| risk.fit | moderate | consolidates duplicated Darwin and Windows bridge forwarding loops (dispatch_darwin.go#L204-L303, dispatch_windows.go#L160-L263) into build-tag-free bridge_relay.go while preserving single-start, cancel-watcher, timeout, and -f semantics |
| risk.test | moderate | Windows dispatch_windows.go and bridge tests compile locally via GOOS=windows go test -c on macOS only; native Windows execution relies on Windows host or CI; net.Pipe and fakessh cover protocol paths locally |
| risk.security_or_contract | high | fixes live file-truncation and input-file-overwrite bugs; must uphold AGENTS.md Architecture Rule 1 bidirectional bridge compatibility with zero wire changes and assets/help.txt output/quiet/exit-code contracts |

## Phases

### Phase 1: Harden shared capture relay and wire client-side --out handling into bridge forwarding

1. **Harden `internal/remote/relay.go` (shared by SSH and bridge):**
   - Gate file side effects (`cap` and `qclip[f]`) strictly to `status == "ok"` or `status == "warn"` so `skip` (and `err`) lines pass through unchanged without creating/truncating files or rewriting status to `"ok"`. Preserve `h.Status` (`"ok"` or `"warn"`) in `processCapture` instead of hardcoding `"ok"`. Leave `WriteQClipFile` error conversion untouched here (deferred to `261227-bug-qclip-file-local-and-bridge`).
   - Detect `--cap-on-error` extra capture results by **requiring** per-line `err` tracking inside `Relay` (recording every line number that emitted `status == "err"`, with `op.Kind != ir.KindCapture` at `internal/ir/ops.go#L39` as defense-in-depth — not "and/or", because a failed `cap[path]` followed by its error capture has `op.Kind == ir.KindCapture` and must still be treated as an error capture) and force label `"error"` with no explicit `FilePath`, preventing overwrites of failed ops' input/target files (`paste[f]`, `clip[f]`, `txt[f]`, `qclip[f]`, failed `cap[path]`).
   - Convert `WriteCaptureFile` failures into an `err` result (`src` set from `op.Src` for primary `cap` ops or `""` falling back to `"cap"` for `--cap-on-error`, matching `output.Result.Src` at `internal/output/writer.go#L32-L37`, `internal/engine/run.go#L301-L303`, and `internal/engine/capture.go#L179`; `code: "E_CAPTURE"`, descriptive `msg`) rather than returning a fatal transport-style error that forces `state=unknown` (exit 5); surface enough signal for callers (`bridge_relay.go` and `remote.go`) to adjust `done.ok`/`done.err` counts and exit `1`. On `bridge_relay.go`, honor `-k` (`keep_going`) and send the existing cancel frame on fail-fast (`!keep_going`); on `remote.go` (SSH), per `(34)`, emit `E_CAPTURE`, drain to the remote process's real `done` (no SSH cancel channel exists), adjust `done.ok`/`done.err` counts, and exit `1`. Document this SSH-vs-bridge difference with a brief note in `assets/help-remote.txt` (`HOW IT WORKS` step 4, leaving `assets/help.txt` version at `0.2.1`) and a code comment in `cmd/gotto-hando/remote.go`. Accept that client-side `WriteCaptureFile` failures do not trigger an extra `--cap-on-error` capture from the bridge/remote engine.
   - Ensure plain-mode formatting for both file-backed captures (`<path> WxH origin=x,y scale=f`) and inline captures (`(inline) WxH origin=x,y scale=f`) matches `internal/engine/capture.go`, and mark capture results `AlwaysShow` so `-q` preserves capture lines per `assets/help.txt`.
2. **Wire client-side `--out` relay into `cmd/gotto-hando/bridge_relay.go`, remove the 16 MiB line cap, and consolidate Darwin/Windows forwarders:**
   - Pass the resolved `outDir`, `inlineCaptures`, `keepGoing`, `quiet`, and parsed IR sequence into the bridge relay path.
   - Route/report all relayed result lines (including `err` lines, which still print verbatim in `--jsonl`) through `Relay` on the bridge path whenever `--inline-captures` is unset so `Relay` reliably tracks preceding `err` lines for `--cap-on-error` detection before any subsequent `cap` result arrives. Keep `Relay.QClipPaths` `nil` on the bridge path so `qclip[f]` local file writing remains off over `--bridge` per `## Constraints`.
   - When `--inline-captures` is unset: run `cap` results through the hardened shared relay so PNGs (single and burst `frames[]`, default naming and explicit `cap[path]`, plus `--cap-on-error` with `"error"` label) are written locally, base64 is stripped from `--jsonl`, plain output includes `<path> WxH origin=x,y scale=f`, and `-q` keeps capture lines visible.
   - When `--inline-captures` is set: keep `--jsonl` passthrough verbatim without writing files (preserving `ssh <dest>` forwarding through a remote bridge), and render plain output with `(inline) WxH origin=x,y scale=f` and `-q` visibility.
   - On local `WriteCaptureFile` error during a bridge run: emit the `E_CAPTURE` err result, adjust `done.ok`/`done.err` and final exit code to `1`, honor `-k`, and on fail-fast (`!keep_going`) send the existing cancel frame to stop remaining bridge ops. Note that after the cancel frame arrives, `engine.Run` emits `err E_CANCELED` on the next unexecuted line and `skip` on remaining lines (while any line completed before cancellation still prints `ok`), so `done.err` is normally `2` unless the failed `cap` was the last op — pass these bridge frames through verbatim without trying to rewrite them to direct-local `skip` output.
   - Replace the 16 MiB `bufio.Scanner` buffer with a `bufio.Reader` line reader in both the consolidated bridge forwarder (`cmd/gotto-hando/bridge_relay.go`) and `cmd/gotto-hando/remote.go` (`(33)`), migrating `startSSH`, `waitForStart`, and `runRemoteRequestPerms` to the same reader. At `io.EOF`, process a complete final JSON line lacking a trailing newline (matching `bufio.Scanner`), and treat any truncated/malformed trailing fragment at EOF as connection loss (`state=unknown`, exit `5`) without printing it in either `--jsonl` or plain mode.
   - Consolidate duplicated forwarding/relay loops from `cmd/gotto-hando/dispatch_darwin.go` and `cmd/gotto-hando/dispatch_windows.go` into `cmd/gotto-hando/bridge_relay.go` while keeping `-f`, `--timeout`, and `--cancel-on-stdin-eof` behavior unchanged.
3. **Verification:**
   - Unit tests in `internal/remote` covering: `skip cap` and `skip qclip[f]` preserving existing files and `skip` status; `warn cap` preserving `warn` status; `--cap-on-error` after failed `paste[f]` and failed `cap[path]` leaving original files intact and writing `<out>/NNNN-error-<ts>.png`; burst captures (`frames[]`); `WriteCaptureFile` error producing `E_CAPTURE` (with `op.Src` / empty `src` on `--cap-on-error`) and signaling callers instead of returning a transport error.
   - Unit/integration tests in `cmd/gotto-hando` (against `internal/bridge` / fake bridge connections and `testdata/fakessh`) covering:
     - `local ... --out <dir>` over `--bridge` in plain, `--jsonl`, and `-q` modes (missing dir creation, default naming, explicit `cap[path]`, base64 omitted from JSONL, plain dimensions/origin/scale, `-q` keeps cap lines).
     - `--inline-captures` over `--bridge` in `--jsonl` (verbatim base64, no files written) and plain (`(inline) WxH ...`, no files written).
     - `--cap-on-error` (after failed `paste[f]` and failed `cap[path]`) and `skip cap` over `--bridge`.
     - Unwritable `--out` (e.g., regular file at `--out`) over `--bridge`: emits `E_CAPTURE`, exit 1, adjusts `done.ok`/`done.err` (accounting for `E_CANCELED` on remaining ops when fail-fast cancels), honors `-k`, and sends cancel frame on fail-fast.
     - Relayed JSONL capture line exceeding 16 MiB (burst capture) over `--bridge` and `remote.go` (`(33)`), plus a stream truncated mid-line at EOF producing `state=unknown` (exit `5`) without printing the truncated fragment in `--jsonl` or plain mode.
     - SSH `remote_test.go` coverage for local `WriteCaptureFile` failure (unwritable `--out`): emits `E_CAPTURE`, drains to the remote process's real `done`, adjusts `done.ok`/`done.err` counts, and exits `1` (`(34)`).
     - Regression checks for `-f`, `--timeout`, and `--cancel-on-stdin-eof` over `--bridge`.
   - Full local verification: `go test -race -count=1 ./...`, `scripts/vet.sh`, `gofmt`, `CGO_ENABLED=0` cross-builds (`darwin/arm64`, `darwin/amd64`, `windows/amd64`), and `GOOS=windows go test -c ./cmd/gotto-hando ./internal/remote ./internal/bridge`.

### Result (035fc57) - 2026-12-27

The macOS and Windows bridge clients now share the SSH capture relay. They
write single and burst PNGs to client paths, preserve capture details under
`-q` and pass through inline JSONL when requested. The relay writes files
only for `ok` and `warn`. It tracks failed lines so an error capture uses
the `error` label and never inherits an input or failed capture path.

A local write failure produces `E_CAPTURE` and adjusts the peer's done
counts. Without `-k` the bridge client requests cancellation and allows
the real done to arrive within the existing grace period, even if the
peer stopped reading. SSH drains through done in either mode. Neither
client triggers another error capture. Both clients accept large bursts
and complete JSON at EOF. After start, a lost stream or truncated final
object produces one unknown-state done and exit 5.

No wire or version changes. Bridge and direct-local `qclip[f]` writeback
remain with 261227-bug-qclip-file-local-and-bridge.

**Verification and review**

- `go test -race -count=1 ./...`, `scripts/vet.sh`, gofmt and
  `git diff --check` passed locally with 0 warnings. Coverage included
  both transports above 16 MiB, truncated streams, file preservation,
  write errors, `-f`, timeout and stdin cancellation.
- Both v0.2.1 directions passed using net.Pipe and dryrun. The archived
  client retained its inline capture behavior with the current session.
  The new client wrote local captures with the session verified identical
  to the v0.2.1 tag.
- CGO-disabled builds passed for darwin/arm64, darwin/amd64 and
  windows/amd64. Windows tests compiled for cmd/gotto-hando,
  internal/remote and internal/bridge. Native Windows execution remains
  for CI.
- Full independent large correctness, fit, test and performance review
  covered `e80de3b3594426e2db67ea52b9450cc2be8cca5b..035fc57b13d1fa4e57af98219f2a30d1e1c764b2`.
  No Critical or Important findings. Minor observations concerned stale
  comments about the response limit and caller locations, missing coverage
  for malformed output from a still-writing SSH process, and timing that
  could let the late-cancel test miss a regression.
