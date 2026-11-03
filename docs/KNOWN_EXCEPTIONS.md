# Known Exceptions

Tracked security/quality exceptions that remain open. Each entry records
the advisory, why it is accepted, and the conditions for revisiting.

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

### Go standard library advisories against go1.26.6 — OPEN, not accepted

| Field    | Value |
|----------|-------|
| Found    | `govulncheck ./...`, 2026-11-03, on `aud/images` and identically on its base `release/v1.3.0` (a5d0ca3) |
| Called   | GO-2026-6603, -6605, -6607, -6608, -6609, -6610, -6611, -6612, -6613, -6617 (net/http, crypto/tls, mime/multipart; fixed in go1.26.9) and GO-2026-6809 (crypto/x509; fixed in go1.26.10) |
| Not called | GO-2026-6604 (os.Root on Windows), GO-2026-6599, GO-2026-6600 (html/template); fixed in go1.26.9 |
| Status   | **Open — release blocker under the AUD-004 gate** |

These were published after the AUD-004 dependency review. The fix is a
toolchain bump (`go` directive in go.mod and `GO_VERSION` in
`.github/workflows/build.yml` to 1.26.10 or newer), then a rebuild and a
clean `govulncheck`. It was not done on the `aud/images` branch because the
toolchain is shared with the other remediation branches.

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

### Frontend lint — 386 errors

`pnpm run lint` currently reports 386 errors and 1 warning. These are
pre-existing style and type issues in the React/TS codebase. They are not
AUD-004 blockers but must not be misrepresented as clean. Tracked for
incremental cleanup.
