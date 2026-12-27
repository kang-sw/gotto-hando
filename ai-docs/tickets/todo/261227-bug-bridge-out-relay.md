---
title: "브릿지 포워딩 시 --out 캡처 파일 저장 누락 및 공용 릴레이 버그 수정"
related:
  261227-bug-qclip-file-local-and-bridge: deferred follow-up for direct-local and bridge qclip[f] file-writing parity
---

# Fix bridge-forwarded --out capture saving and shared relay file-corruption bugs

## Background

During Werkschaft's remote SSH desktop-control integration (`gotto-hando v0.2.1`), a contract break was verified on both macOS and Windows whenever `gotto-hando local ... --out <dir>` forwards execution through `--bridge` (without `--inline-captures`):

- `internal/bridge/wire.go` (`RunEnvelope` / `EncodeRequest`) omits `OutDir`, and `internal/bridge/session.go` (`Session.Handle`) zeroes `engine.Options.OutDir` and hardcodes `InlineCaptures: true`.
- Because `InlineCaptures == true`, `internal/engine/capture.go` skips `WriteCaptureFile` and emits base64-encoded PNG data in JSONL.
- `cmd/gotto-hando/bridge_relay.go` passes JSONL straight through (dumping raw base64 onto stdout even when `--inline-captures` is unset, writing zero PNG files and creating no output directory), prints bare `N ok cap` in plain mode without path/dimensions, and drops capture lines under `-q` (against `assets/help.txt`).

Auditing `internal/remote/relay.go` (which already decodes inline PNGs for `ssh <dest>`) for reuse revealed two live file-corruption bugs and a write-error mismatch that must be fixed rather than inherited:

- **Bug A (`skip` file truncation):** `internal/remote/relay.go` returns early only for `status == "err"`. A `skip cap` or `skip qclip[f]` result falls through to file writing, truncating any explicit target file to 0 bytes and reporting `status: "ok"`.
- **Bug B (`--cap-on-error` input overwrite):** The extra error-capture result carries the failed op's line number (`internal/engine/run.go`, `capture.go`). `internal/remote/relay.go` looks up that line's `FilePath` — which may be an input file such as `paste[f]./cmd.py` or a failed `cap[]./shot.png` — and overwrites it with the error PNG while labeling it `cap` instead of `error`.
- **Write-error mismatch:** When `WriteCaptureFile` fails, `internal/remote/relay.go` returns an error that causes `cmd/gotto-hando/remote.go` to emit `state=unknown` (exit 5) while hiding the error message and ignoring `-k`, rather than matching direct local `E_CAPTURE` (exit 1, honoring `-k`).

## Decisions

- **(31) Fix scope and deferred follow-up (`31=a`):**
  - Decode bridge-returned inline PNG captures on the client side and write them locally using `engine.CapturePath` / `engine.WriteCaptureFile` naming and directory-creation semantics whenever `--inline-captures` is unset (honoring `--out <dir>`, `$GOTTO_HANDO_OUT`, default out dir, and explicit `cap[path]`).
  - Suppress base64 blobs on stdout when `--inline-captures` is unset, emitting file-backed JSONL (`path` / `frames[].path`) and plain (`<path> WxH origin=x,y scale=f`) output; keep capture lines printed under `-q` (`AlwaysShow` per `assets/help.txt`).
  - Preserve verbatim JSONL passthrough when `--inline-captures` is set (required by `ssh <dest>` invoking remote `gotto-hando local --jsonl --inline-captures` through a bridge), and format plain + `--inline-captures` output as `(inline) WxH origin=x,y scale=f`.
  - Fix both live data-destruction bugs in `internal/remote/relay.go` so `--bridge` and `ssh` both benefit:
    1. Trigger capture / `qclip[f]` file side effects only for `status == "ok"` or `status == "warn"`; `skip` and `err` lines pass through untouched without writing or truncating files or rewriting status.
    2. Identify `--cap-on-error` extra capture results (a `cap` result for a line whose op is not `KindCap`, or following an `err` result on the same line) and always write them under `<out>` with label `"error"` and no explicit `FilePath` override.
  - Handle local `WriteCaptureFile` errors as `err` results (`code: "E_CAPTURE"`, exit 1, honoring `-k` keep-going, updating client `done.ok`/`done.err` counts, and sending the existing cancel frame on bridge fail-fast when `!keep_going`) instead of silent exit 0 or `state=unknown` exit 5.
  - Keep `-f <seq>` local reading, `--timeout`, `--cancel-on-stdin-eof`, and `--inline-captures` semantics intact.
  - *Rejected:* Minimal bridge-only copy-paste leaving `internal/remote/relay.go` bugs A & B live on SSH and duplicating PNG decode/write logic.
  - *Deferred:* Direct-local and bridge `qclip[f]` local file-writing parity is split into standalone backlog ticket `261227-bug-qclip-file-local-and-bridge`.
- **(32) Client-only architecture and bridge forwarder consolidation (`32=ok`):**
  - Make zero changes to the bridge wire protocol (`internal/bridge/wire.go` `RunEnvelope` and `internal/bridge/session.go` `Session.Handle`), because the bridge already emits inline PNG frames and the client already holds the parsed IR (`cap` label and explicit `FilePath`). Existing `v0.2.1` bridges remain bidirectionally compatible without a minor bump.
  - Share the hardened relay logic in `internal/remote/relay.go` with `cmd/gotto-hando/bridge_relay.go` and deduplicate the shared forwarding/relay logic currently duplicated between `cmd/gotto-hando/dispatch_darwin.go` and `cmd/gotto-hando/dispatch_windows.go`.

## Constraints

- **Bidirectional bridge compatibility (`AGENTS.md` Architecture Rule 1):** No bridge wire protocol change. A new client talking to an unmodified `v0.2.1` bridge must write `--out` captures locally; an older `v0.2.1` client talking to a new bridge must observe identical behavior.
- **No `qclip[f]` engine/bridge scope creep:** Direct-local and bridge `qclip[f]` file writing is out of scope here (`261227-bug-qclip-file-local-and-bridge`); existing SSH `qclip[f]` writeback remains intact except for fixing the `skip` truncation bug.
- **Cross-platform purity:** `CGO_ENABLED=0` builds for `darwin/arm64`, `darwin/amd64`, and `windows/amd64` must stay green, and `scripts/vet.sh` must pass.
- **Release versioning stays separate:** Do not bump `assets/help.txt` version from `0.2.1` to `0.2.2` in this ticket; version bump and tagging happen in `/lead-ship`.

## Phases

### Phase 1: Harden shared capture relay and wire client-side --out handling into bridge forwarding

1. **Harden `internal/remote/relay.go` (shared by SSH and bridge):**
   - Gate file side effects (`cap` and `qclip[f]`) strictly to `status == "ok"` or `status == "warn"` so `skip` (and `err`) lines pass through unchanged without creating/truncating files or rewriting status to `"ok"`.
   - Detect `--cap-on-error` extra capture results (e.g., tracking lines that already emitted `err` and/or checking that the op at that line is `KindCap`) and force label `"error"` with no explicit `FilePath`, preventing overwrites of failed ops' input/target files (`paste[f]`, `clip[f]`, `txt[f]`, `qclip[f]`, failed `cap[path]`).
   - Convert `WriteCaptureFile` failures into an `err` result (`src: "local"`, `code: "E_CAPTURE"`, descriptive `msg`) rather than returning a fatal transport-style error that forces `state=unknown` (exit 5); surface enough signal for callers (both `bridge_relay.go` and `remote.go`) to adjust `done.ok`/`done.err` counts, honor `-k` (`keep_going`), and trigger fail-fast cancellation when `!keep_going`.
   - Ensure plain-mode formatting for both file-backed captures (`<path> WxH origin=x,y scale=f`) and inline captures (`(inline) WxH origin=x,y scale=f`) matches `internal/engine/capture.go`, and mark capture results `AlwaysShow` so `-q` preserves capture lines per `assets/help.txt`.
2. **Wire client-side `--out` relay into `cmd/gotto-hando/bridge_relay.go` and consolidate Darwin/Windows forwarders:**
   - Pass the resolved `outDir`, `inlineCaptures`, `keepGoing`, `quiet`, and parsed IR sequence into the bridge relay path.
   - When `--inline-captures` is unset: run `cap` results through the hardened shared relay so PNGs (single and burst `frames[]`, default naming and explicit `cap[path]`, plus `--cap-on-error` with `"error"` label) are written locally, base64 is stripped from `--jsonl`, plain output includes `<path> WxH origin=x,y scale=f`, and `-q` keeps capture lines visible.
   - When `--inline-captures` is set: keep `--jsonl` passthrough verbatim without writing files (preserving `ssh <dest>` forwarding through a remote bridge), and render plain output with `(inline) WxH origin=x,y scale=f` and `-q` visibility.
   - On local `WriteCaptureFile` error during a bridge run: emit the `E_CAPTURE` err result, adjust `done.ok`/`done.err` and final exit code to `1`, honor `-k`, and on fail-fast (`!keep_going`) send the existing cancel frame to stop remaining bridge ops.
   - Consolidate duplicated forwarding/relay loops from `cmd/gotto-hando/dispatch_darwin.go` and `cmd/gotto-hando/dispatch_windows.go` into `cmd/gotto-hando/bridge_relay.go` while keeping `-f`, `--timeout`, and `--cancel-on-stdin-eof` behavior unchanged.
3. **Verification:**
   - Unit tests in `internal/remote` covering: `skip cap` and `skip qclip[f]` preserving existing files and `skip` status; `--cap-on-error` after failed `paste[f]` and failed `cap[path]` leaving original files intact and writing `<out>/NNNN-error-<ts>.png`; burst captures (`frames[]`); `WriteCaptureFile` error producing `E_CAPTURE` with `-k` vs fail-fast behavior instead of `state=unknown` exit 5.
   - Unit/integration tests in `cmd/gotto-hando` (against `internal/bridge` / fake bridge connections) covering:
     - `local ... --out <dir>` over `--bridge` in plain, `--jsonl`, and `-q` modes (missing dir creation, default naming, explicit `cap[path]`, base64 omitted from JSONL, plain dimensions/origin/scale, `-q` keeps cap lines).
     - `--inline-captures` over `--bridge` in `--jsonl` (verbatim base64, no files written) and plain (`(inline) WxH ...`, no files written).
     - `--cap-on-error` and `skip cap` over `--bridge`.
     - Unwritable `--out` (e.g., regular file at `--out`) over `--bridge`: emits `E_CAPTURE`, exit 1, adjusts `done.err`, honors `-k`, and sends cancel frame on fail-fast.
     - Regression checks for `-f`, `--timeout`, and `--cancel-on-stdin-eof` over `--bridge`.
   - Full local verification: `go test -race -count=1 ./...`, `scripts/vet.sh`, `gofmt`, `CGO_ENABLED=0` cross-builds (`darwin/arm64`, `darwin/amd64`, `windows/amd64`), and `GOOS=windows go test -c ./cmd/gotto-hando ./internal/remote ./internal/bridge`.
