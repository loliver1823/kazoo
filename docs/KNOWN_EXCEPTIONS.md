# Known Exceptions

Tracked security/quality exceptions that remain open. Each entry records
the advisory, why it is accepted, and the conditions for revisiting.

## Release gate policy (CI)

`.github/workflows/build.yml` runs these gates before any build job; every
build job needs them and `create-release` needs every build, so a failing
gate stops the release (AUD-031).

| Gate | Fails the release when |
|------|------------------------|
| `govulncheck ./...` (pinned, linux-amd64 leg of `gates-go`) | any vulnerability is reported as called by Kazoo code. Uncalled findings are reported but do not fail. |
| `pnpm audit --prod --audit-level high` (`gates-frontend`) | any high or critical advisory sits in a production dependency path. Low and moderate advisories do not fail the gate; each one present must be listed under Dependency Exceptions below with its reasoning. |
| `go vet ./...`, `go test ./...` (linux amd64 with `-race`, linux arm64, windows, macos) | any diagnostic, failing test or reported data race. |
| `pnpm run lint`, `pnpm exec tsc -b --noEmit`, `pnpm run test`, `pnpm run build` | any finding or failure. |

## Dependency Exceptions

### esbuild — GHSA-g7r4-m6w7-qqqr (low)

| Field              | Value |
|--------------------|-------|
| Advisory           | [GHSA-g7r4-m6w7-qqqr](https://github.com/advisories/GHSA-g7r4-m6w7-qqqr) |
| Package            | `esbuild` (transitive via `@tailwindcss/vite > vite > esbuild`) |
| Vulnerable versions | `>=0.27.3 <0.28.1` |
| Patched version    | `>=0.28.1` |
| Severity           | Low |
| Status             | **Accepted — dev-only, not reachable in production** |

**Why accepted**: The vulnerability is an arbitrary file-read in the esbuild
development server on Windows. Kazoo's production builds use `vite build`
(which shells out to esbuild's transform API, not its dev server). The
development server is never shipped to users and is only used during local
frontend development on a trusted workstation. The risk is local-only and
low-severity even in the dev context.

**When to revisit**: When `@tailwindcss/vite` or `vite` ships a release that
pulls in `esbuild >=0.28.1`. At that point update and remove this exception.
Periodically check with `pnpm audit --prod`.

Re-checked 2026-11-03 after updating to vite 8.2.4: still `esbuild@0.27.7`,
and this is the only advisory `pnpm audit --prod` reports.

### Closed 2026-12-30 (release/v1.3.0)

- **Go standard library advisories against go1.26.10** (called: GO-2026-6859,
  fixed in go1.26.11; GO-2026-7037, -7049, -7051, -7052, fixed in go1.26.12).
  Closed by requiring go 1.26.12 in go.mod and the workflow's `GO_VERSION`.
- **vite 8.2.4** (critical: GHSA-p4f5-76q4-ffq7). Closed by the lockfile
  update to vite 8.2.6.

### Closed 2026-11-03 (aud/quality)

- **Go standard library advisories against go1.26.6** (called: GO-2026-6603,
  -6605, -6607 to -6613, -6617, fixed in go1.26.9; GO-2026-6809, fixed in
  go1.26.10. Not called: GO-2026-6599, -6600, -6604). Closed by requiring
  go 1.26.10 in go.mod and the workflow's `GO_VERSION`: `govulncheck ./...`
  (v1.9.0, go1.26.10 standard library) reports no vulnerabilities.
- **vite 8.2.1 / source-map-js 1.2.1** (high: GHSA-68fv-2mgg-jv7q,
  GHSA-587h-7wmj-h5pm; moderate: GHSA-698v-4r3x-3vcv, GHSA-r825-w8mm-5pxw,
  GHSA-rq7h-c2jc-7f22, GHSA-vfpm-58rq-9qcg; low: GHSA-9jrq-w75r-8gcw).
  Closed by the lockfile update to vite 8.2.4 and source-map-js 1.2.2.

---

## Closed: data races reported by `go test -race`

Found 2026-11-03 on `aud/quality` (go1.26.10, linux/amd64, `go test -race
-count=1 ./...`, i.e. the `gates-go` linux-amd64 leg); fixed the same day in
f29764f. Two full `-race` runs on linux/amd64 afterwards: no race reported,
every package passes. Neither write happened outside tests.

Fixes: `App.libraryWork` tracks the background library jobs (the
`EnsureLibraryFolder` scan, watcher refreshes, imports of fresh downloads)
and the hermetic server harness waits for it before `CloseLibraryDB`;
`queueRetryDelay` is read under `queueStatusMu` and tests change it through
`setQueueRetryDelay`.

The races, as found:

1. `kazoo` — `TestEnsureLibraryFolderRejectsArbitraryRoot`. Read of the
   package-level `libDB` in `backend.deleteTrackRows`
   (`backend/library_integrity.go:274`), reached from
   `backend.ScanLibraryFolder` (`backend/library.go:894`) on the scan
   goroutine that `App.EnsureLibraryFolder` starts (`app.go:516-517`, via the
   serve-mode handler, `server.go:868`). The racing write is `libDB = nil` in
   `backend.CloseLibraryDB` (`backend/library.go:38`), run by test cleanup
   while that fire-and-forget scan is still going. `libDB` has no
   synchronization.
2. `kazoo/backend` — `TestQueueDiskFailureIsReportedNotHidden` (timing
   dependent: reported in one of two full runs; race 1 in both). Read of
   `queueRetryDelay` in `scheduleQueueRetry` (`backend/queue_persist.go:106`)
   on the long-lived `queuePersister` goroutine (started once through
   `requestQueuePersist`, `queue_persist.go:80`, by an earlier test,
   `TestRemoveActiveWaitsForTermination`). The racing write is the restore
   of `queueRetryDelay` in the `isolateQueue` cleanup
   (`backend/queue_persist_test.go:39`).

---

## Vendored Code

### go-taglib fork — `backend/internal/taglib` (LGPL-2.1)

Fork of `go.senan.xyz/taglib` v0.11.1 (bundles TagLib 2.1.1). `taglib.wasm`,
`taglib.cpp` and `LICENSE` are byte-identical to upstream (hashes in commit
8e5c160); only `taglib.go` is modified, with the change notice in its
package comment. Upstream (checked up to v0.15.0) keeps its wazero runtime
private, sets no memory-page limit (the binary declares no maximum, so 4 GiB
applied) and copies an embedded picture into Go memory before a caller can
check its size. The fork caps each instance's linear memory, bounds live
instances, adds the size-checked `ReadImageMax` (and removes the unbounded
`ReadImage`), and returns host-glue panics as errors.

**When to revisit**: return to the upstream module if it gains a runtime
memory limit and a size-aware image read. When updating TagLib (security
fixes ship as a new `taglib.wasm`), re-apply the `taglib.go` changes and run
`internal/taglib/taglib_bounds_test.go`.

---

## Residual Resource Bounds (images and tags, AUD-004 / AUD-019)

What is bounded, by how much, and what is not. Figures are allocations
(live Go heap or WASM linear memory); with the default `GOGC` the process
RSS can transiently reach about twice the live heap before a collection.

| Area | Bound | When exceeded |
|------|-------|---------------|
| TagLib (every `ReadTags`/`ReadProperties`/`ReadImageMax`/write) | 512 MiB linear memory per instance, at most 2 live (1 GiB). Measured legitimate worst case: 240 MiB to replace a 30 MiB picture. | The call fails with an error: tags/art of that file are unreadable and writes to it fail (fail closed). |
| Embedded picture copied into Go | `MaxImageFileBytes` (30 MiB), checked before the copy | `ErrImageTooLarge`; thumbnails/covers fall back to a folder cover; `ExtractCoverArt` does not retry with other parsers. |
| Image download / local image read | 30 MiB, single descriptor or response body, `LimitReader(max+1)` | Rejected; no partial file is installed. |
| Image decode | Header-estimated decoder memory ≤ `MaxImageDecodeBytes` (256 MiB) per decode, at most 2 decodes (with the caller's use of the pixels) in flight: 512 MiB, plus ≤ 6.5 MiB thumbnail buffer per slot. Estimate checked against measured allocations in `image_decode_budget_test.go`. | Rejected before any pixel buffer is allocated (e.g. a 36 MP progressive 4:4:4 JPEG, a 6000×6000 interlaced 16-bit PNG, a 6000×6000 lossless WebP). |
| Encoded bytes around a decode | Per in-flight request: the ≤ 30 MiB input plus one ≤ 40 MiB data URL (`GetImageInfo` on a 24 MiB PNG measured 88 MiB in total including its decode). | Not limited: the number of concurrent requests holding these buffers, and the extra copy Wails makes when JSON-encoding a returned data URL (not measured). |

Not bounded by the image limits above (pre-existing, unrelated to image
decoding, tracked for a streaming rewrite): embedding cover art into FLAC
(`go-flac` `ParseFile`/`Save`) and MP3 (`bogem/id3v2`) loads and rewrites the
whole audio file or tag in memory, so the library scan's folder-cover embed
costs roughly the size of each FLAC it edits. The `ExtractCoverArt` FFmpeg
fallback runs out of process and its output, which is only handed back to
FFmpeg, is not validated by Kazoo.

Format policy: downloaded covers, headers, gallery images and avatars keep
their validated format and extension (`.jpg`, `.png`, `.webp`, `.gif`);
embedding into audio tags keeps JPEG/PNG and transcodes WebP/GIF to JPEG.
Files saved by earlier versions may hold PNG data under a `.jpg` name; every
reader takes the MIME type from the decoded content, not the extension. The
File Manager's "cover" filter (`FileManagerPage.tsx`) only lists
`.jpg`/`.jpeg`/`.png`, so a `.webp`/`.gif` cover does not appear under it
(frontend follow-up, not changed on this branch).

---

## Code Quality Notes

### Frontend lint — clean, with line-scoped suppressions (AUD-033)

`pnpm run lint` reports 0 problems (2026-11-03; it was 382 errors and 1
warning, 229 of them in the generated `frontend/wailsjs` bindings, which are
now excluded with `dist/`). No rule is disabled globally or per file; the
only configuration change is that `@typescript-eslint/no-unused-vars`
accepts a leading underscore, matching tsc's `noUnusedParameters`.

Remaining line-scoped suppressions:

| Where | Rule | Reason |
|-------|------|--------|
| `FileManagerPage.tsx` (fetchFiles effect), `LibraryPage.tsx` (loadFolders effect), `PlaylistSyncPage.tsx` (loadList effect), `TitleBar.tsx` (mount IP lookup) | `react-hooks/set-state-in-effect` | Added in AUD-033. Each effect calls an async loader whose `setState` calls all come after an `await`; the React Compiler rule counts any `setState` reachable from an effect as synchronous. Any synchronous part (spinner/loading state) was moved to render or initial state first. |
| `App.tsx` (window event listeners), `LibraryPage.tsx` x5 (`load` callback, track info, artist enrichment, track editor, artist editor) | `react-hooks/exhaustive-deps` | Pre-existing (before AUD-033), left unchanged. The omitted dependencies are callbacks or values the hooks deliberately do not re-run for (for example a dialog's `onClose`); adding them would re-run fetches or re-register listeners, which is a behaviour change rather than a lint fix. |
