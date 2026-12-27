---
title: "직접 local 및 브릿지 실행 시 qclip[f] 로컬 파일 저장 미동작 수정"
related:
  261227-bug-bridge-out-relay: split out during v0.2.2 bridge --out fix investigation
---

# Fix missing local file write for qclip[f] in direct local and bridge runs

## Background

`assets/help.txt` documents `qclip[f]<path>` as saving clipboard contents to a local file. During the investigation for `261227-bug-bridge-out-relay`, code inspection showed that:

- `internal/engine/run.go` (`qclip` handler) only returns the clipboard text in the result and never writes to the `[f]` file path.
- Only `internal/remote/relay.go` (used by `ssh <dest>`) currently writes `qclip[f]` targets on the local side.
- Consequently, `qclip[f]<path>` writes no file in either direct `local` runs or `--bridge`-forwarded `local` runs.

This was intentionally deferred from `261227-bug-bridge-out-relay` (`(31)=a`) so the `v0.2.2` `--bridge` + `--out` fix can land cleanly without expanding engine/bridge file-writing boundaries.

## Constraints

- Over `--bridge`, relative `qclip[f]<path>` targets must resolve in the **client** working directory (matching `--out` and `cap[path]`), not the resident bridge process's cwd; `Session.Handle` must therefore guard against bridge-side writes if file writing is added to `internal/engine`.
- Maintain bidirectional bridge compatibility (`AGENTS.md` Architecture Rule 1) with no breaking wire changes.

## Phases

### Phase 1: Support qclip[f] local file writing consistently across direct local, bridge, and SSH runs

- Define and implement `qclip[f]` file writing for direct `local` runs and client-side `--bridge` forwarding without breaking `ssh <dest>` writeback or leaking writes into the bridge process's cwd.
- Ensure error semantics (`E_CLIPBOARD`, exit 1, `-k` handling) and `skip qclip[f]` no-op semantics are consistent across direct local, bridge, and SSH paths.
- Add unit and integration tests covering direct local, bridge, and SSH `qclip[f]` paths (including relative paths, overwrite/error handling, and `skip`).
