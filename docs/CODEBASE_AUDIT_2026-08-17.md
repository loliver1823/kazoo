# Kazoo Codebase Audit

Date: 2026-08-17  
Role: independent director and reviewer  
Status: remediated for v1.3.0 (see "Resolution in v1.3.0"); the findings below
are kept as written on the audit date

## Executive summary

The current codebase should not be released unchanged. The audit found four
release-blocking security or deployment problems, fourteen high-confidence
correctness defects, and a broader hardening and quality backlog.

The most urgent issue is the HTTP serve-mode bridge. It reflects arbitrary
exported `App` methods without authentication and accepts WebSocket connections
from any origin. In combination with the caller-controlled updater URL, a
malicious webpage can potentially turn access to the local server into
application replacement. The same bridge exposes destructive and file-reading
operations. This must be fixed before other feature work.

The other release blockers are unauthenticated executable downloads, Android
debug signing with a non-incrementing version code, and reachable dependency
vulnerabilities. Important data-integrity problems also exist in SQLite cleanup,
queue persistence, active-download removal, playlist folder propagation, and
settings persistence.

## Resolution in v1.3.0

| Findings | Outcome |
|---|---|
| AUD-001, 002 | Fixed: authenticated explicit-allowlist bridge; Ed25519-signed `SHA256SUMS` for updates, pinned hashes for FFmpeg. |
| AUD-003, 022, 023 | Out of scope: Android was discontinued and removed. |
| AUD-004, 019 | Fixed. Accepted exceptions and residual memory bounds are in `KNOWN_EXCEPTIONS.md`. |
| AUD-005, 007 to 018, 020, 021, 024 to 030, 034 | Fixed. |
| AUD-006 | Resolved by owner decision: automatic fallback stays, and the queue row shows the delivering source and the reason. |
| AUD-031, 033 | Fixed: vet, tests (with `-race`), lint, type-check and vulnerability scans gate every pull request to `main` and every release. |
| AUD-032 | Mostly fixed: actions, Go, Node, pnpm, the Wails CLI and govulncheck are pinned. UPX, appimagetool and the apt packages are not. |

## Scope and method

The review covered:

- Go desktop/server entry points and the Wails bridge.
- Download queue construction, persistence, processing, and cancellation.
- Update, FFmpeg installation, cover, metadata, analysis, and conversion paths.
- SQLite schema, scanning, watching, playlist snapshots, and deletion paths.
- React/TypeScript settings, playback, preview, download, playlist, and queue UI.
- Android wrapper lifecycle, build configuration, signing, and versioning (Android subsequently discontinued and removed).
- CI workflows, dependency state, linting, builds, tests, and vulnerability scans.
- Repository documentation and stated behavioral invariants.

This was a static audit plus local validation. It did not exercise destructive
update flows, live third-party music services, Android release signing, or every
platform-specific runtime path. Passing checks therefore do not imply that
unreviewed runtime behavior is defect-free.

## Validation performed

| Check | Result | Notes |
|---|---|---|
| `go test ./...` | Passed | Existing test suite passes. |
| `go vet ./...` | Passed | No vet diagnostics. |
| `go test -cover ./...` | Passed | About 0.5% root coverage and 5.1% backend coverage. |
| `go test -race ./...` | Not available | CGO is disabled and GCC is unavailable. |
| `pnpm run build` | Passed | Main bundle is about 1.07 MB and exceeds the configured chunk warning threshold. |
| `pnpm run lint` | Failed | 375 findings including generated bindings; `frontend/src` alone has 145 errors and one warning. |
| `pnpm audit --prod` | Failed policy | Five advisories: three high, one moderate, and one low. |
| `govulncheck ./...` | Failed policy | Eleven reachable vulnerabilities. |
| Android release build | N/A | Android support discontinued and removed. |

The worktree was clean before documentation was added.

## Priority definitions

- **P0:** release blocker; fix before distributing any build.
- **P1:** confirmed correctness or data-integrity defect; fix before release candidate acceptance.
- **P2:** resilience, scalability, reproducibility, or security hardening required for a dependable release.

## P0 findings

### AUD-001: unauthenticated reflective HTTP bridge

Evidence:

- `server.go:50-54` accepts every WebSocket origin.
- `server.go:59-91` maps the URL directly to any exported `App` method using
  `reflect.ValueOf(a).MethodByName`.
- `server.go:115-173` permits caller-selected binding and starts an HTTP server
  without authentication or server timeouts.
- `app.go:442` exposes `ApplyUpdate(assetURL)` through the reflected method set.
- `app.go:2852` and `app.go:2860` expose file-reading methods through the same
  reflected method set.

Impact:

- A cross-origin webpage can send a simple POST body to a loopback server. The
  browser may prevent reading the response, but it does not prevent the mutation.
- Cross-origin WebSocket access is explicitly allowed.
- Destructive operations, file reads, settings changes, queue actions, and the
  updater are reachable.
- Binding serve mode to a non-loopback address expands the issue to the LAN.
- Reflective calls can panic and crash the server because there is no recovery
  boundary.

Required remediation:

1. Delete the reflective dispatcher and expose a minimal explicit route/method
   allowlist.
2. Generate an unguessable per-launch token and require it through a non-simple
   custom header for API requests and during WebSocket negotiation.
3. Validate exact `Host` and `Origin` values, including DNS-rebinding scenarios.
4. Enforce POST and `application/json`, cap request bodies, reject unknown fields,
   and add panic recovery with safe logging.
5. Refuse non-loopback binding unless a separately authenticated remote mode is
   deliberately implemented.
6. Never expose updater, arbitrary file access, `StartServe`, or process-control
   methods through the browser bridge.
7. Add read, read-header, write, and idle timeouts to the HTTP server.

Acceptance criteria:

- An unrelated web origin cannot invoke a mutation or open the event socket.
- Requests without the launch token fail before decoding or dispatch.
- Unknown method names never reach reflection because reflection is absent.
- Arbitrary filesystem paths and updater URLs are unreachable from serve mode.
- A handler panic returns a safe error and does not terminate the process.
- Automated tests cover origin, host, token, method, content type, body limit,
  loopback binding, and method-allowlist behavior.

### AUD-002: updater and FFmpeg executables lack authenticity verification

Evidence:

- `backend/updater.go:139-163` downloads a URL directly to disk without a signed
  manifest, pinned hash, or signature.
- `backend/updater.go:168-177` accepts the asset URL from the caller.
- `backend/ffmpeg.go:385-418` downloads executable archives from a third-party
  release location without authenticity verification.

Impact:

- AUD-001 can supply an attacker-controlled updater URL.
- A compromised release account, redirect, server, or network trust failure can
  result in execution of a substituted binary.
- Interrupted replacement can leave incomplete application or FFmpeg files.

Required remediation:

1. Select updater artifacts server-side from a trusted, signed release manifest.
2. Restrict scheme, host, path, and redirects.
3. Verify an Ed25519 signature or equivalent authenticity mechanism and a
   SHA-256 content digest before staging an executable.
4. Pin and verify FFmpeg/ffprobe artifacts with the same rigor.
5. Apply maximum download sizes, deadlines, atomic staging, permission checks,
   and cleanup on all failures.

Acceptance criteria:

- Modified, unsigned, wrong-host, oversized, and redirected artifacts are
  rejected without touching the installed binary.
- A valid artifact is verified before an atomic replacement.
- Tests cover all rejection paths and interrupted staging.

### AUD-003: Android artifacts are not safely upgradeable — OUT OF SCOPE

Status: out of scope. Android support was discontinued and completely removed
from the codebase, CI pipeline, and release artifacts. The `android-app/`
directory, `android_run.go`, `scripts/build-android.ps1`, the `build-android`
CI job, and all APK release references have been deleted. The original finding
remains documented below for audit traceability but does not require
remediation.

Original evidence:

- `.github/workflows/build.yml` ran `gradle :app:assembleDebug`.
- `android-app/app/build.gradle.kts` fixed `versionCode` at `1` and reported
  version `1.2.0` while the desktop application reported `1.2.12`.
- The workflow edited `versionName` but did not derive a monotonic `versionCode`.

### AUD-004: reachable dependency vulnerabilities

`govulncheck` found eleven reachable vulnerabilities, including issues in
`golang.org/x/image`, `golang.org/x/text`, and the installed Go standard library.
The image findings are directly relevant because downloaded and embedded images
are decoded by the application.

Minimum versions indicated by the scan:

- Go 1.26.6 or newer.
- `golang.org/x/image` 0.45.0 or newer.
- `golang.org/x/text` 0.39.0 or newer.

`pnpm audit --prod` also reported five advisories in Nano ID, PostCSS, and
esbuild dependency paths.

Required remediation and acceptance criteria:

- Upgrade the toolchain and dependencies, refresh locks, rebuild, and rerun all
  tests and scans.
- The vulnerability gate must contain no reachable high/critical issue unless a
  documented, time-limited exception includes exploitability analysis.
- Image processing must also enforce size and dimension limits; upgrading alone
  is not sufficient protection against resource exhaustion.

## P1 findings

### AUD-005: playlist context is lost in queued audio downloads

`frontend/src/hooks/useDownload.ts:228` accepts `_playlistName` but ignores it.
The queued record contains `apply_folder` but no playlist name or owner.
`queue_runner.go:338` consequently renders the `{playlist}` token as an empty
string. Batch state uses the folder only for extras such as M3U output.

Audio can land outside the playlist folder while covers and lyrics use it.
Persist playlist name and owner in `DownloadItem` and `queue.json`; define folder
precedence once; test single, bulk, restarted, owner-prefixed, and template-based
playlist downloads.

### AUD-006: automatic source behavior contradicts the documented invariant

Repository documentation states that a quality badge binds automatic downloads
to its source and that source-order fallback is used only when no badge exists.
The queue implementation treats the badge source as preferred and continues to
other sources after failure.

Direction: make the badge source binding. A badge-source failure must be surfaced
rather than silently downloading from another provider. Add tests for badge
binding, no-badge ordering, pinned sources, failure reporting, and actual-source
display.

### AUD-007: library deletion violates referential integrity

`backend/library.go:2144-2152` removes `track_artists`, tracks, and the library
folder, but can leave `playlist_tracks`, album references, match overrides, and
waveforms. Foreign keys are incomplete and are not consistently enabled.
SQLite row-ID reuse can later attach stale references to an unrelated track.

The same deletion uses an unescaped SQL `LIKE`; `_` and `%` in a real folder name
are SQL wildcards and can select files outside the requested tree.

Create a migration with foreign keys and `ON DELETE CASCADE`, enable foreign keys
on every connection, perform deletion in a transaction, and determine path
containment with cleaned paths plus `filepath.Rel`. Test wildcard paths, nested
roots, sibling-prefix paths, rollback, and ID reuse.

### AUD-008: queue persistence can revert or lose state

`backend/progress.go:140-155` snapshots the queue before acquiring the persistence
mutex. Because many mutations start `go persistQueue()`, an older snapshot can
acquire the writer mutex after a newer snapshot and overwrite it. The direct
`os.WriteFile` ignores errors and can leave truncated JSON after interruption.

Use a single serialized/versioned persistence worker. Write and fsync a temporary
file, atomically rename it, retain a recoverable previous copy, and surface all
errors. Test adversarial scheduling, disk failure, truncation, and startup
recovery.

### AUD-009: removing queue rows does not cancel active I/O

`ClearAllDownloads` and `RemoveDownloadItems` remove bookkeeping without stopping
the active network or FFmpeg work. The file can complete while no queue entry
owns or reports it.

Implement one clear semantic: active removal must cancel, wait for termination,
then remove; or the active row must be non-removable. `ClearAll` should stop both
active and queued work before resetting counters. Test cancellation at network,
transcode, tagging, and finalization stages.

### AUD-010: Previous navigation corrupts playback history

`frontend/src/lib/player.ts:184-187` pushes the current index during every load.
`prev()` at lines 282-288 pops twice and then calls a load that pushes again.
Repeated Previous can toggle between two tracks. Stored indices also become
invalid after reorder, removal, or shuffle.

Store stable queue-entry UIDs, distinguish ordinary loads from history
navigation, and scrub history when queue entries are removed. Add deterministic
unit tests for sequential, shuffle, repeat, reorder, deletion, and restart-track
behavior.

### AUD-011: comma splitting corrupts legitimate artist names

`backend/playlist_sync.go:54-73`, the playlist matching path in `app.go`, and
`splitAndCleanArtists` in `backend/spotify_metadata.go` split artist text on
commas. This contradicts the explicit rule that only semicolons separate artists.

Preserve structured artist objects wherever possible and use semicolon-only
serialization at text boundaries. Add regression coverage for
`Chunk! No, Captain Chunk!`, artist IDs, playlist matching, and clickable artist
links.

### AUD-012: settings save reports success after failure

`frontend/src/lib/settings.ts` catches persistence errors without rejecting and
updates local state before backend persistence is confirmed. `SettingsPage`
therefore shows success and clears dirty state even if the write failed. Backend
settings writes are also non-atomic.

Persist atomically, reject on failure, update caches only after success or roll
them back, retain dirty state, and display a failure message. Add disk-failure,
permission, invalid-JSON, and restart tests.

### AUD-013: filename migration reverses `title-artist`

`frontend/src/lib/settings.ts:625-633` maps both legacy `title-artist` and
`artist-title` to `{artist} - {title}`. This can silently change filenames and
existing-file detection for upgraded users.

Correct the mapping and add table-driven migration tests for every legacy preset,
unknown values, idempotent normalization, and already-migrated settings.

### AUD-014: album-directory rename or deletion leaves stale tracks

`backend/watcher.go:213-234` queries a subtree but retains only candidates whose
immediate parent equals the dirty directory. Removing an album directory can
therefore leave all descendants indexed.

Track renamed/deleted prefixes, recursively verify missing descendants, clean all
dependent rows through foreign keys, and update directory watches. Test nested
rename, delete, move in, move out, and transient access failures.

### AUD-015: playlist snapshot transaction ignores statement failures

`backend/playlist_sync.go` ignores the results of the child delete and insert
statements. Parent upsert and child replacement are not one fully checked atomic
operation. A partial snapshot can be reported as successful.

Put the parent and children in one transaction, check every result, rollback on
the first failure, and update counts only on commit. Add injected statement and
commit-failure tests.

### AUD-016: asynchronous previews race

The preview hook has no request generation or cancellation ownership. If A is
requested and then B, B can resolve first and a late A can start afterward,
overwriting the playback reference and leaving simultaneous or stale playback.

Use a monotonically increasing request token or `AbortController`, destroy stale
results, and test reversed resolution, rapid clicks, unmount, and failed preview
fetches.

### AUD-017: audio analysis amplifies files into unbounded memory

`app.go:2860` reads a complete file and base64-encodes it. The frontend then
decodes another full copy. `backend/analysis.go` can capture full decoded PCM in
a `bytes.Buffer` before base64 conversion. Long inputs can require gigabytes.

Move analysis to a streamed backend pipeline, process samples incrementally,
bound file size/duration and decoded sample count, avoid base64 transfer, and
propagate cancellation to child processes. Stress-test long and malformed input.

### AUD-018: UNC paths are corrupted by sanitization

Folder sanitization splits `\\server\share` into components and can turn an empty
leading component into `Unknown`, producing an invalid path.

Preserve `filepath.VolumeName`, UNC roots, extended Windows paths, drive roots,
and platform separators before sanitizing relative components. Add Windows UNC,
extended path, drive-relative, absolute, relative, and POSIX tests.

## P2 findings

### AUD-019: image and cover downloads are insufficiently bounded

Several `backend/cover.go` paths stream unrestricted responses directly to a
final `.jpg` file without enforcing content type, image magic, dimensions, or
maximum size. Some failures can leave partial files. Use bounded reads, validate
decoded image metadata, stage atomically, preserve or deliberately transcode the
format, and remove all temporary files on failure.

### AUD-020: event broadcasting can be blocked by one client

The event hub holds its global connection mutex while performing synchronous
WebSocket writes without a write deadline. Snapshot clients outside the mutex,
use per-connection serialization and deadlines, introduce bounded outbound
queues, and disconnect slow consumers.

### AUD-021: HTTP and WebSocket resource limits are incomplete

The server lacks read-header, read, write, and idle timeouts; request bodies are
uncapped; WebSocket reads have no limit. Address these alongside AUD-001 and add
slow-client and oversized-input tests.

### AUD-022: Android server ownership is tied to one activity instance — OUT OF SCOPE

Status: out of scope. Android support was discontinued and the `android-app/`
shell, `android_run.go`, and all Android build/release infrastructure have been
removed. The original finding is retained for audit traceability.

### AUD-023: Android external URL handling accepts arbitrary schemes — OUT OF SCOPE

Status: out of scope. Android support was discontinued and the `android-app/`
shell containing `MainActivity.kt` has been removed. The original finding is
retained for audit traceability.

### AUD-024: timeout wrappers do not cancel underlying work

`runWithTimeout` can return while its goroutine continues because the wrapped
operation has no cancellation contract. Convert callers to context-aware APIs,
propagate deadlines into HTTP and subprocess work, and test repeated timeouts for
goroutine stability.

### AUD-025: materialized `{date}` filenames differ from fresh downloads

`backend/materialize.go:87` passes only the year to `BuildExpectedFilename`, while
fresh downloads can use the full release date. Pass the full release date and add
tests showing identical naming and existence checks across both paths.

### AUD-026: path-prefix existence checks include sibling roots

Plain string prefix checks can treat `C:\Music2` as being inside `C:\Music`.
Replace them with volume-aware, case-appropriate `filepath.Rel` containment and
test sibling prefixes, mixed case, separators, UNC paths, and traversal.

### AUD-027: conversion and resampling inputs are under-validated

The backend trusts formats, extensions, rates, depths, file lists, and paths that
the UI normally constrains. Serve mode makes that assumption unsafe. Validate all
enums and numeric ranges at the backend boundary, cap input counts, enforce path
ownership, and use a bounded worker pool instead of one process per input.

### AUD-028: library scan errors can be reported as success

The scan path can insert a library folder before confirming that it exists and is
readable, and traversal errors are not consistently surfaced. Validate the root
first, handle `WalkDir` errors deliberately, and persist the folder only after a
valid scan state is established.

### AUD-029: randomness falls back to predictable timestamps

Callback state or installation identity generation must not become predictable
when `crypto/rand` fails. Return an error and fail closed.

### AUD-030: serve-mode quit behavior is contradictory

The browser runtime shim implements quit as a no-op, while an exported backend
quit path can panic. Remove process-control methods from the web API and define
platform-specific graceful close behavior that the UI represents accurately.

### AUD-031: CI omits important test and quality gates

The workflow runs `go test ./backend/...`, omitting root tests such as
`source_order_test.go`. It does not enforce frontend lint, frontend unit tests,
vet, vulnerability policy, or persistence/migration tests.

Required baseline:

- `go test ./...`
- `go vet ./...`
- race-enabled Go tests on a capable runner
- frontend lint with generated bindings excluded
- frontend unit and component tests
- production frontend and Wails builds
- `govulncheck` and package-manager audit policy

### AUD-032: build inputs are not reproducibly pinned

The workflow installs Wails with `@latest`, while the Go module declares a
specific Wails dependency. Pin the CLI to a compatible version. Pin GitHub Actions
to reviewed commit SHAs and correct the pnpm configuration warning.

### AUD-033: frontend quality gate is currently unusable

Lint reports 375 findings, including generated Wails files. Excluding generated
bindings still leaves 145 errors and one warning in application source. The most
common classes are unchecked `any`, set-state-in-effect, unused variables,
impure render behavior, ref misuse, empty catches, and dependency mistakes.

Exclude generated artifacts, then resolve source findings without blanket rule
disables. Add unit coverage before refactoring high-risk playback, queue, and
settings effects.

### AUD-034: frontend bundle lacks effective code splitting

The production main chunk is approximately 1.07 MB. Introduce route/page-level
lazy loading for large library, analysis, converter, and settings surfaces, then
measure startup and chunk sizes. This is not a substitute for correctness work
and should follow P0/P1 remediation.

## Required remediation sequence

1. AUD-001: secure or temporarily disable serve mode.
2. AUD-002: authenticate updater and FFmpeg artifacts.
3. AUD-004: remove reachable dependency vulnerabilities.
4. ~~AUD-003: repair Android signing and versioning.~~ Out of scope (Android removed).
5. AUD-007, AUD-008, AUD-009, AUD-014, AUD-015: repair persistence and data integrity.
6. AUD-005, AUD-006, AUD-011, AUD-012, AUD-013: restore documented product invariants.
7. AUD-010, AUD-016, AUD-017, AUD-018: repair runtime correctness and resource use.
8. AUD-019 through AUD-034: complete hardening and quality gates.

Each stage should be delivered as a reviewable change set. Avoid a single
cross-cutting rewrite that makes regressions difficult to isolate.

## Release acceptance gate

A release candidate is not acceptable until:

- All P0 and P1 findings are closed with automated regression tests.
- The cross-origin localhost attack and arbitrary updater URL are rejected.
- Queue state survives interrupted and adversarially ordered writes.
- Removing an active item has tested cancellation semantics.
- SQLite deletion preserves referential integrity for wildcard-containing and
  sibling-prefix paths.
- Playlist folder/source behavior matches the documented invariants after queue
  restart.
- Repeated Previous, rapid previews, directory rename/delete, settings write
  failure, and legacy filename migration have deterministic tests.
- Go tests, vet, race tests, frontend lint/tests/build, and vulnerability scans
  pass in CI.
- Representative real-window desktop smoke tests pass; a successful build alone
  is not acceptance evidence.

