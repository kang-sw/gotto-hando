---
title: "CLI --update 셀프 업데이트 명령 추가"
sage-review-design: completed
sage-review-completeness: completed
sage-review-design-reviewed: 964822e60cc4c451
sage-review-completeness-reviewed: 964822e60cc4c451
promoted: 2026-12-26
completed: 2026-12-26
---

# Add `--update` CLI Self-Update Command

## Background

`gotto-hando` currently relies on external install scripts (`scripts/install.sh` and `scripts/install.ps1`) to download and replace binaries from GitHub Releases (`kang-sw/gotto-hando`). Users and agents operating across macOS and Windows machines want a built-in `gotto-hando --update` command that automatically checks for the latest published release artifact, verifies its checksum, and safely replaces the running binary without external scripts or new runtime dependencies.

Existing release infrastructure already publishes uncompressed per-platform binaries (`gotto-hando-darwin-arm64`, `gotto-hando-darwin-amd64`, `gotto-hando-windows-amd64.exe`) alongside a `SHA256SUMS` manifest, and `gotto-hando` embeds its own semver version in line 1 of `assets/help.txt`.

Grounded facts (2026-12-26):
- Release assets are built only for `darwin/arm64`, `darwin/amd64`, `windows/amd64` (`scripts/release.sh#L22-L31`, `CGO_ENABLED=0` at `#L26`); no linux or windows/arm64 asset exists.
- `SHA256SUMS` is produced by `shasum -a 256 gotto-hando-* install.sh install.ps1` (`scripts/release.sh#L44-L45`): `<hex>  <name>` rows that also list `install.sh` and `install.ps1`, so filename matching must be exact. Existing consumers require exactly one matching row (`scripts/install.sh#L23`, `scripts/install.ps1#L15-L16`).
- The running version comes from `assets.Version()` (`assets/version.go#L19-L22`, used by `cmd/gotto-hando/version.go#L7-L9`). `--version` returns early in `run` after `parseArgs`, ignoring extra positionals and valid flags (`cmd/gotto-hando/dispatch.go#L79-L82`). `--help*` is pre-scanned before `parseArgs` (`cmd/gotto-hando/dispatch.go#L56-L71`).
- No `net/http` or `httptest` usage exists in the repository yet; `internal/update` does not exist.

## Decisions

IDs are stable Open Decision Queue IDs; unlisted numbers were not recorded as decisions in this ticket.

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
- **(19) Windows in-use replacement failure guidance:** When the Windows rename swap cannot replace the target (for example, a holder opened it without delete sharing), roll back per (17), exit `1`, and print on stderr that the original was left unchanged and the user must stop the running `gotto-hando` (including any `--bridge`) before retrying. Cited: `ai-docs/ship/gotto-hando.md#L70-L72` ("If Windows cannot replace an executable because it is in use, preserve it and explain that the user must stop it before retrying"); existing installer wording at `scripts/install.ps1#L26`.
- **(20) EXIT CODES help rows cover `--update`:** Amend the `assets/help.txt` `== EXIT CODES ==` row text for `1` and `2` (`assets/help.txt#L761-L768`) to name the `--update` failure cases from (16), alongside the new SYNOPSIS line and OPTIONS row.
  - *Rejected:* Leaving the EXIT CODES rows line-centric (row `1` currently says "one or more lines failed at run time (some input was executed"), which would contradict (16) in the normative manual (`assets/help.txt#L4`); `internal/output/help_drift_test.go` checks only row numbers (`^  ([0-5])\s`), so row-text edits keep it passing.
- **(21) Flag precedence with existing early exits:** The `--help*` pre-scan (`cmd/gotto-hando/dispatch.go#L56-L71`) keeps precedence over `--update`; `--update` validation runs before the `--version` early return (`cmd/gotto-hando/dispatch.go#L79-L82`) so `--update --version` exits `2` per (16).
  - *Rejected:* Rejecting `--update --help` with exit `2` (would change the existing global help pre-scan contract for one flag).
- **(22) Windows swap verification via OS-agnostic seam plus native CI:** Factor the Windows swap state machine (unique `.old` backup naming, rename-swap, rollback on failure, stale `.old` sweep, and in-use error guidance per (19)) behind an OS-agnostic seam so its full branching/rollback logic runs under `go test -race ./...` on macOS as well. Add `//go:build windows` tests exercising real Windows rename-swap and locked-file semantics, using distinct valid executables or non-PE fixtures rather than appended bytes on PE executables (`ai-docs/manuals/release-installation.md#L45-L47`). Verify the Windows-tagged tests locally via `GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go test -c ./internal/update` (plus cross-compiling the main binary), and natively via the `.github/workflows/ci.yml` `windows-latest` matrix (`#L7-L16`, `go test ./... -race`) on push, or a native Windows host executing the cross-compiled test binary when available. If the branch has no native Windows host, record the `go test -c` compilation pass in the phase Result and explicitly cite `windows-latest` CI as the native-execution gate.
  - *Rejected:* Cross-compile-only Windows evidence with no native-execution gate (`ai-docs/manuals/release-installation.md#L50-L53`: cross-builds and checksums do not establish native execution coverage).
- **(23) In-process CLI test seam:** `cmd/gotto-hando` tests reach `internal/update` through an in-process seam only (an unexported package-level hook or a `run` variant taking the update config, including the target `GOOS`/`GOARCH` and base URLs), exercised with the in-process `run` pattern (`cmd/gotto-hando/options_test.go#L27`).
  - *Rejected:* Any environment variable, flag, or other runtime switch in the release binary for test URLs or platform overrides (prior decision 94cd7e3 rejects runtime switches that ship as dead-but-present code paths).
- **(24) Unparseable running version fails closed:** If `assets.Version()` is not strict `X.Y.Z` (for example `unknown`, `assets/version.go#L25-L27`, or a pre-release/dev suffix), `--update` performs no download or file modification and exits `1` with a stderr diagnostic.
  - *Rejected:* Treating an unparseable current version as older (fails open into an unintended update or downgrade).
- **(25) Checksum trust model wording:** `SHA256SUMS` and the asset come from the same release origin, so the check guards against corruption and truncation, not a compromised release. Help text and diagnostics must not imply signature-level authenticity.
- **(26) Diagnostics for best-effort and refused paths:** A redirect to a non-HTTPS URL fails closed with exit `1` and a stderr line naming the refused scheme; Windows best-effort `.old` sweep/removal failures are not fatal but print one stderr note naming the leftover path.

## Constraints

- Preserve `CGO_ENABLED=0` and avoid adding external Go module dependencies.
- Consume existing GitHub Release artifacts and `SHA256SUMS` format as-is; do not modify `scripts/release.sh`, `scripts/install.sh`, `scripts/install.ps1`, or `.github/workflows/release.yml`.
- Preserve `AGENTS.md` Architecture Rule 1 (Bidirectional bridge compatibility): `--update` introduces no bridge or SSH protocol changes.
- Keep `assets/help.txt` and `cmd/gotto-hando/options.go` strictly synchronized so `cmd/gotto-hando/options_drift_test.go` and `internal/output/help_drift_test.go` pass without exception.
- Never modify or delete the existing executable before the new binary is completely downloaded, synced to disk, and verified against `SHA256SUMS`.
- Never discover, kill, or restart running `--bridge` processes automatically.
- Convention: ai-docs/manuals/release-installation.md (declared for scripts/install.*, scripts/install_test.*, scripts/release.sh, scripts/vet.sh, .github/workflows/**)

## Prior Decisions

- 260907-feat-cli-core (2026-09-08, commit 7fbb36c): "--bridge and --version DO have their own OPTIONS rows ... optDefs marks --bridge and --version tableTracked:true" — bearing: supports
- 94cd7e3 (2026-09-09, commit): "Rejected: a runtime flag/env var to switch newLocalBackend instead of a build tag ... would ship in the release binary as dead-but-present code path" — bearing: constrains
- 450d1b3 (2026-09-10, commit): "Native PowerShell evidence showed File.Replace coerces $null to an invalid empty backup filename; NullString.Value preserves the intended null argument." — bearing: supports
- 965e80b (2026-09-10, commit): "Record implementation-specific evidence from native installer fixes: PowerShell null binding, destination staging, conditional in-use replacement, scoped FFI vet, and fixture isolation." — bearing: supports

## Route Facts

| fact | value | evidence |
|---|---|---|
| scope.span | multi-file | new internal/update package plus cmd/gotto-hando/options.go, cmd/gotto-hando/dispatch.go, assets/help.txt and tests |
| scope.surface | public-interface | new CLI flag --update in assets/help.txt SYNOPSIS, OPTIONS and EXIT CODES and in optDefs at cmd/gotto-hando/options.go#L31-L55 |
| scope.new_public_symbol | yes | CLI flag --update; new package internal/update |
| scope.new_type_contract | yes | stdout status lines up-to-date VER and updated FROM -> TO (PATH) per (16); internal/update config type with injectable HTTP client and base URLs per (17) |
| scope.test_surface | new-files | internal/update tests are new; existing cmd/gotto-hando/options_test.go, main_test.go, options_drift_test.go, internal/output/help_drift_test.go; httptest absent repo-wide |
| complexity.reuse_points | confirmed | assets.Version at assets/version.go#L22; parseArgs and optDefs at cmd/gotto-hando/options.go#L31-L184; in-process run test pattern at cmd/gotto-hando/options_test.go#L27; exit constants at internal/output/codes.go#L32-L39 |
| complexity.side_effect_risk | high | replaces the running executable on disk after network download; Windows rename swap with rollback |
| risk.correctness | high | semver tuple comparison, exact SHA256SUMS row match, staged sync and swap rollback; partial failure could leave no usable binary |
| risk.fit | moderate | must slot into run ordering around the --help pre-scan and --version early return at cmd/gotto-hando/dispatch.go#L56-L82 and keep options_drift_test.go green; first net/http use in repo |
| risk.test | high | Windows swap state machine runs under the OS-agnostic seam on macOS per (22); real Windows rename and lock semantics execute natively only in ci.yml windows-latest; local Windows evidence is go test -c compilation; no httptest infrastructure yet; CLI seam constrained by prior decision 94cd7e3 |
| risk.security_or_contract | high | downloads and installs an executable from the network; token header scoping, HTTPS-only redirects, checksum gate before any target modification |

## Phases

### Phase 1: Implement local `gotto-hando --update` with cross-platform self-replacement

Deliver the `internal/update` package, CLI wiring in `cmd/gotto-hando/`, normative help updates in `assets/help.txt`, and comprehensive unit/integration tests covering both Unix and Windows replacement paths.

**Intended behavior:**
- `gotto-hando --update` checks the latest GitHub Release of `kang-sw/gotto-hando`, verifies the matching platform asset against `SHA256SUMS`, and safely replaces the resolved current executable when a newer release exists (or exits `0` with an up-to-date message when already current).
- Help text (`assets/help.txt` SYNOPSIS and `== OPTIONS ==` table) documents `--update` in the exact column format expected by `options_drift_test.go`, and the `== EXIT CODES ==` rows `1`/`2` cover `--update` per (20).
- Flag precedence follows (21); Windows in-use replacement failure prints the guidance in (19).
- Cross-platform replacement logic is cleanly factored with platform-specific tests (Unix atomic rename, Windows unique-backup rename-swap + rollback + stale `.old` cleanup, symlink target resolution, read-only directory failure leaving original intact, checksum mismatch leaving original intact, already up-to-date no-op, unsupported OS/arch exit `2`, invalid extra args/flags exit `2`).

**Deferred / out of scope:**
- Remote `<dest> --update` over SSH.
- Explicit version pinning, downgrade flags, or dry-run/check-only mode.
- Automatic `--bridge` restart or macOS codesigning/notarization.

**Verification boundary:**
- Offline `httptest.Server` tests covering latest-version check, semver comparison (`<`, `==`, `>`), invalid tag rejection, HTTPS redirect enforcement and auth-header stripping, `SHA256SUMS` parsing (single exact match, missing entry, duplicate entry, hash mismatch), bounded download size, and replacement/rollback mechanics.
- CLI tests in `cmd/gotto-hando` covering `--update` dispatch, extra-arg/flag rejection (exit `2`), unsupported platform exit `2`, runtime error exit `1`, and `options_drift_test.go` / `help_drift_test.go`.
- Windows swap state machine (backup naming, rename-swap, rollback, stale `.old` sweep, in-use guidance) covered under `go test -race ./...` on macOS through the OS-agnostic seam per (22).
- `//go:build windows` tests compiled locally via `GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go test -c ./internal/update`, and executed natively via `.github/workflows/ci.yml` `windows-latest` (or a native Windows host running the cross-compiled test binary); the phase Result records the compilation pass and cites the native-execution gate per (22).
- Unparseable running version exit `1` with no download (24) and non-HTTPS redirect refusal diagnostic (26), via the in-process seam in (23).
- Full local test suite (`go test -race ./...`), `scripts/vet.sh`, and cross-compile verification (`GOOS=darwin GOARCH=arm64`, `GOOS=darwin GOARCH=amd64`, `GOOS=windows GOARCH=amd64` with `CGO_ENABLED=0`).

### Result (46f2b1d) - 2026-12-26

Implemented standalone `gotto-hando --update` in `cmd/gotto-hando` and
`internal/update`, with the command and exit codes in the embedded manual.
The raw argv check reserves `--update` even after value-taking options.
Use `./--update` for a file with that literal name. Help still wins.

- The updater pins both downloads to one release. It limits in-memory
  documents to 4 MiB each and the streamed asset to 100 MiB. It rejects an
  empty executable and rereads the synced stage to verify its SHA-256.
- The lead approved a target identity check before replacement after tests
  reproduced a directory or other file being moved aside during download.
  The check does not lock out concurrent changes between inspection and rename.
- On Windows, if both installation and rollback fail, the updater tries to
  keep the original under a unique `.recover` name outside the cleanup sweep.
  It reports the actual recovery path even if the final rename also fails.
  No bridge, SSH, installer, workflow, dependency or version changes were made.

**Verification and review**

- On macOS arm64, `go test -race -count=1 -v ./...` passed 652 tests and
  subtests with 0 failures, 0 skips and 0 warnings. This includes offline TLS
  tests, CLI and help drift checks, and the Windows swap and rollback tests
  using injected file operations. `scripts/vet.sh`, formatting and
  `git diff --check` passed with 0 warnings.
- `CGO_ENABLED=0` CLI builds passed for darwin/arm64, darwin/amd64 and
  windows/amd64. On macOS arm64, `--update --help` printed help and
  `--version --update` exited 2. No live update or installation was run.
- `GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go test -c ./internal/update`
  passed locally. Native execution of the Windows lock tests remains gated
  on `.github/workflows/ci.yml` `windows-latest` running
  `go test ./... -race` after push, per (22).
- Full independent correctness, fit, test and performance review covered
  `511b033ce6f1ff4c85bf1daed97d0a64e575eb5c..46f2b1d00f2e6a1ea1d8362b8e609590d6a5995d`.
  No Critical or Important findings remained. Minor observations were that a
  process interrupted during download can leave a partial `.new` file,
  default host and executable selection lack direct assertions, and the
  README and project map could mention the command.
