---
title: "CLI --update 셀프 업데이트 명령 추가"
---

# Add `--update` CLI Self-Update Command

## Background

`gotto-hando` currently relies on external install scripts (`scripts/install.sh` and `scripts/install.ps1`) to download and replace binaries from GitHub Releases (`kang-sw/gotto-hando`). Users and agents operating across macOS and Windows machines want a built-in `gotto-hando --update` command that automatically checks for the latest published release artifact, verifies its checksum, and safely replaces the running binary without external scripts or new runtime dependencies.

Existing release infrastructure already publishes uncompressed per-platform binaries (`gotto-hando-darwin-arm64`, `gotto-hando-darwin-amd64`, `gotto-hando-windows-amd64.exe`) alongside a `SHA256SUMS` manifest, and `gotto-hando` embeds its own semver version in line 1 of `assets/help.txt`.

## Decisions

- **(11) Local-only standalone scope:** `--update` updates only the local host binary (`gotto-hando --update`). Remote `<dest>` updating over SSH is out of scope.
  - *Rejected:* SSH-forwarded or binary-upload remote `<dest> --update` (adds remote OS detection, legacy-host bootstrap complexity, and SSH relay surface beyond v1).
- **(12) Latest release auto-update only:** `--update` queries the latest published GitHub Release for `kang-sw/gotto-hando` and upgrades only when `latest > current`. When `current >= latest`, it performs no file modification and exits `0`.
  - *Rejected:* Version pinning (`--update=<ver>`) and dry-run/check-only modes in v1 (`--check` is already occupied by IR syntax checking; users who need pinned versions or downgrades can continue using `scripts/install.sh` / `scripts/install.ps1`).
- **(13) Replace the currently running executable with cross-platform self-replacement safety:** Resolve the target path from the running executable (`os.Executable()` followed by symlink resolution via `filepath.EvalSymlinks`) rather than hardcoding `$HOME/.local/bin` or `$GOTTO_HANDO_INSTALL_DIR`. The replacement sequence must explicitly account for cross-platform file-locking and overwrite semantics (including Windows running-`.exe` overwrite restrictions via rename-before-write) and preserve the original binary on any failure.
  - *Rejected:* Hardcoding `$GOTTO_HANDO_INSTALL_DIR` / `~/.local/bin` (risks updating a different binary than the one invoked).
- **(15) Ticket placement and tracking:** Standalone `feat` ticket `261226-feat-cli-self-update` created in `todo/` and committed on `main` (not a child of `260907-epic-gotto-hando-v1`, as M0–M2 are shipped and this is a post-0.2.1 feature).
- **(16) Strict CLI invocation, plain-only output, and exit-code contract:** Require standalone `gotto-hando --update` with no `<dest>`, no command lines, and no incompatible flags (including `--jsonl`, `--bridge`, `--request-perms`, `--check`, `--ir`, `-f`, `--expect-version`, etc.), exiting `2` (`E_VALIDATE` / usage error) on misuse. Emit plain stdout status lines (`up-to-date <ver>` or `updated <from> -> <to> (<path>)`) plus stderr diagnostics/reminders. Map exits to existing 0–5 codes without adding new codes: `0` updated or already up-to-date; `2` invalid CLI args/flags or unsupported runtime `GOOS`/`GOARCH` (no published release asset); `1` runtime failure (network/GitHub API error, malformed release tag, `SHA256SUMS` mismatch, or filesystem/permission error).
  - *Rejected:* Inheriting `--version`'s permissive ignore for extra args/flags (risks silently updating the local binary when a caller accidentally runs `gotto-hando <remote-host> --update` or mixes run flags); mapping `--update` runtime/network failures to exit `3` (keeps `3` reserved for SSH `<dest>` connect/version semantics and avoids touching `internal/output/codes.go` or `help_drift_test.go`).
- **(17) Release fetch, integrity verification, cross-platform swap, and bridge-notice mechanics:** Implement self-update in a new pure-Go stdlib package `internal/update` (`net/http`, `crypto/sha256`, `CGO_ENABLED=0`, zero new `go.mod` dependencies) with injectable HTTP client and API/download base URLs for offline `httptest` tests.
  - *Release discovery & integrity:* Query `https://api.github.com/repos/kang-sw/gotto-hando/releases/latest` (15 s metadata timeout, 60 s download timeout, `User-Agent: gotto-hando/<ver>`, optional `GITHUB_TOKEN`/`GH_TOKEN` Bearer header sent only to the API host and stripped on redirects). Require `tag_name` matching `^v(\d+)\.(\d+)\.(\d+)$`; compare `(major, minor, patch)` tuples so dev/newer builds never downgrade. Require HTTPS on download URLs and redirects (allow standard GitHub release CDN redirects over HTTPS). Fetch `SHA256SUMS` and the platform asset (`gotto-hando-darwin-arm64`, `gotto-hando-darwin-amd64`, or `gotto-hando-windows-amd64.exe`), enforce a bounded response size (100 MiB cap) and HTTP 200, require exactly one matching filename entry in `SHA256SUMS`, and verify the staged file's SHA-256 before modifying the target binary.
  - *Cross-platform swap:* Stage in `filepath.Dir(resolvedTarget)` via `os.CreateTemp` (avoids cross-filesystem `EXDEV` and catches directory permission errors before touching the original), `Sync()` and `Close()` the staged file, and remove it on any error.
    - **macOS (Unix):** `chmod 0755` staged file and atomically `os.Rename(stage, target)`.
    - **Windows:** Best-effort sweep stale sibling `.gotto-hando-update-*.old` files from prior runs (ignoring locked files); generate a unique sibling backup path (`.gotto-hando-update-<unique>.old`) so an older still-locked `.old` held by a running `--bridge` cannot block subsequent updates; rename `target -> backup`, then `stage -> target`; if `stage -> target` fails, roll back `backup -> target` and delete `stage`; after success, best-effort `os.Remove(backup)` (ignoring expected locked-self errors on Windows).
  - *Bridge & macOS notices:* Never discover, stop, or restart a running `--bridge` (matches existing policy in `ai-docs/ship/gotto-hando.md` and `ai-docs/manuals/release-installation.md`). On successful update, print a reminder to restart `--bridge` manually if running (and on macOS, note that TCC permissions may need re-verification if using ad-hoc signing).
  - *Rejected:* Shelling out to external tools (`curl`, `shasum`, PowerShell) for download and verification (breaks uniform cross-platform behavior and offline testability).

## Constraints

- Preserve `CGO_ENABLED=0` and avoid adding external Go module dependencies.
- Consume existing GitHub Release artifacts and `SHA256SUMS` format as-is; do not modify `scripts/release.sh`, `scripts/install.sh`, `scripts/install.ps1`, or `.github/workflows/release.yml`.
- Preserve `AGENTS.md` Architecture Rule 1 (Bidirectional bridge compatibility): `--update` introduces no bridge or SSH protocol changes.
- Keep `assets/help.txt` and `cmd/gotto-hando/options.go` strictly synchronized so `cmd/gotto-hando/options_drift_test.go` and `internal/output/help_drift_test.go` pass without exception.
- Never modify or delete the existing executable before the new binary is completely downloaded, synced to disk, and verified against `SHA256SUMS`.
- Never discover, kill, or restart running `--bridge` processes automatically.

## Phases

### Phase 1: Implement local `gotto-hando --update` with cross-platform self-replacement

Deliver the `internal/update` package, CLI wiring in `cmd/gotto-hando/`, normative help updates in `assets/help.txt`, and comprehensive unit/integration tests covering both Unix and Windows replacement paths.

**Intended behavior:**
- `gotto-hando --update` checks the latest GitHub Release of `kang-sw/gotto-hando`, verifies the matching platform asset against `SHA256SUMS`, and safely replaces the resolved current executable when a newer release exists (or exits `0` with an up-to-date message when already current).
- Help text (`assets/help.txt` SYNOPSIS and `== OPTIONS ==` table) documents `--update` in the exact column format expected by `options_drift_test.go`.
- Cross-platform replacement logic is cleanly factored with platform-specific tests (Unix atomic rename, Windows unique-backup rename-swap + rollback + stale `.old` cleanup, symlink target resolution, read-only directory failure leaving original intact, checksum mismatch leaving original intact, already up-to-date no-op, unsupported OS/arch exit `2`, invalid extra args/flags exit `2`).

**Deferred / out of scope:**
- Remote `<dest> --update` over SSH.
- Explicit version pinning, downgrade flags, or dry-run/check-only mode.
- Automatic `--bridge` restart or macOS codesigning/notarization.

**Verification boundary:**
- Offline `httptest.Server` tests covering latest-version check, semver comparison (`<`, `==`, `>`), invalid tag rejection, HTTPS redirect enforcement and auth-header stripping, `SHA256SUMS` parsing (single exact match, missing entry, duplicate entry, hash mismatch), bounded download size, and replacement/rollback mechanics.
- CLI tests in `cmd/gotto-hando` covering `--update` dispatch, extra-arg/flag rejection (exit `2`), unsupported platform exit `2`, runtime error exit `1`, and `options_drift_test.go` / `help_drift_test.go`.
- Full local test suite (`go test -race ./...`), `scripts/vet.sh`, and cross-compile verification (`GOOS=darwin GOARCH=arm64`, `GOOS=darwin GOARCH=amd64`, `GOOS=windows GOARCH=amd64` with `CGO_ENABLED=0`).
