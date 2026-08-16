# Claude Remediation Prompt

Copy the text below into Claude from the repository root.

---

You are the implementation engineer for the Kazoo repository. A completed
director/reviewer audit is in `docs/CODEBASE_AUDIT_2026-08-17.md`. Read that file
completely before changing code. Treat every `AUD-NNN` item, its required
remediation, and its acceptance criteria as the implementation contract.

Your goal is to make the repository release-safe, not merely build-clean. Work
in the audit's required remediation order and deliver small, independently
reviewable change sets. Do not combine the entire audit into a speculative
rewrite.

## Non-negotiable product decisions

1. The automatic-download quality badge is binding to its named source. Source
   ordering is fallback behavior only when there is no badge.
2. Only semicolons split serialized artist fields. Never split an artist field on
   comma, ampersand, or slash. Preserve structured artists whenever possible.
3. Playlist name and owner must survive queue persistence and must affect audio,
   cover, lyrics, folder-template, and M3U behavior consistently.
4. The HTTP serve-mode API must use an explicit allowlist. Reflection-based
   dispatch is prohibited.
5. Arbitrary file access, arbitrary updater URLs, process control, and
   `StartServe` must never be callable from the browser bridge.
6. Executable downloads must be authenticated before installation. HTTPS alone
   is insufficient.
7. Filesystem containment must use cleaned, volume-aware path semantics, not raw
   string prefixes or unescaped SQL `LIKE` expressions.
8. Persistence writes for settings and the queue must be atomic and observable;
   errors must never be converted into UI success.
9. Do not weaken lint, tests, vulnerability policy, origin checking, or input
   validation to make checks pass.
10. Preserve intentional application naming, storage paths, and cryptographic AAD
    values documented in `CLAUDE.md` unless a migration is explicitly designed
    and reviewed.

## Work sequence

### Phase 1: security boundary

Implement AUD-001 and AUD-002 first.

- Replace the reflective HTTP dispatcher with an explicit minimal API.
- Generate a cryptographically random launch token and require it through a
  custom request header and WebSocket handshake.
- Validate exact Host and Origin, limit serve mode to loopback, require POST JSON,
  limit request sizes, reject unknown fields, recover panics, and configure HTTP
  timeouts.
- Add tests that reproduce cross-origin, missing-token, wrong-host, oversized,
  wrong-method, and unknown-route requests.
- Remove caller-selected updater URLs. Resolve artifacts from a trusted signed
  manifest, restrict redirects/hosts, verify signatures and SHA-256 before atomic
  staging, and apply the same trust model to FFmpeg/ffprobe.

Stop and report immediately if the repository lacks the release-signing public
key or trusted manifest format. Do not invent a production private key or commit
secrets. You may implement the verification mechanism and test fixtures while
clearly identifying the external signing-material requirement.

### Phase 2: toolchain and Android release integrity

Implement AUD-003 and AUD-004.

- Upgrade Go and affected Go modules to the fixed versions or newer compatible
  releases.
- Refresh frontend dependencies and lockfiles, then rerun vulnerability scans.
- Configure Android release signing through CI secrets, build `assembleRelease`,
  derive a monotonic version code, and align desktop/Android version names.
- Never commit the keystore or credentials. Add signature and version checks to
  CI and document the required secret names.

### Phase 3: persistence and referential integrity

Implement AUD-007, AUD-008, AUD-009, AUD-014, and AUD-015.

- Add a versioned SQLite migration with foreign keys and appropriate cascades.
- Ensure `PRAGMA foreign_keys=ON` is active for every connection.
- Make folder and track deletion transactional and path-safe.
- Replace queue persistence with one serialized/versioned writer using temp file,
  fsync, atomic rename, recovery copy, and surfaced errors.
- Define active removal as cancellation followed by confirmed termination, then
  row removal. Apply that contract to Clear All.
- Make directory rename/delete recursively reconcile descendants.
- Make playlist parent/child snapshot replacement one fully checked transaction.

Migration tests must use a copy or temporary database. Never run destructive
tests against a user's real library or settings directory.

### Phase 4: product invariants and settings

Implement AUD-005, AUD-006, AUD-011, AUD-012, and AUD-013.

- Persist playlist name and owner in queue records with backward-compatible
  `queue.json` loading.
- Make badge-source behavior binding and test no-badge fallback separately.
- Remove all comma-based artist splitting and add the exact regression artist
  `Chunk! No, Captain Chunk!`.
- Make settings persistence atomic and propagate failure to the UI without
  clearing dirty state.
- Correct every legacy filename migration and add table-driven tests.

### Phase 5: runtime correctness and bounded resources

Implement AUD-010, AUD-016, AUD-017, and AUD-018, followed by AUD-019 through
AUD-030.

- Repair Previous history with stable queue-entry identities.
- Give preview requests cancellation/generation ownership.
- Replace whole-file/base64 analysis with a bounded streaming backend pipeline.
- Correct UNC, extended Windows, drive, POSIX, and sibling-prefix path behavior.
- Bound and validate all image/network downloads.
- Prevent slow WebSocket clients from blocking event delivery.
- Move Android server ownership out of an individual activity.
- Propagate context cancellation instead of leaking timed-out goroutines.
- Validate converter/resampler parameters and use bounded concurrency.
- Fail closed when cryptographic randomness is unavailable.

### Phase 6: quality and reproducibility

Implement AUD-031 through AUD-034 after correctness is stable.

- CI must run `go test ./...`, `go vet ./...`, race tests on a capable runner,
  frontend lint/tests/build, vulnerability scans, Wails builds, and Android
  release/signature/upgrade checks.
- Exclude generated Wails bindings from lint; do not hide application-source
  findings with blanket disables.
- Pin Wails CLI, Actions, Gradle wrapper, pnpm, and other build inputs.
- Add page-level code splitting and report measured chunk/startup improvements.

## Engineering rules

- Inspect existing uncommitted work before editing and preserve unrelated user
  changes.
- Add a failing regression test before or with every defect fix where practical.
- Keep migrations backward compatible and test upgrades from representative old
  settings, queue, and database fixtures.
- Validate inputs at the Go boundary even when the React UI constrains them.
- Centralize path-containment, atomic-write, bounded-download, and cancellation
  helpers instead of creating subtly different implementations.
- Return actionable errors to the UI while keeping logs free of tokens, secrets,
  cookies, and sensitive filesystem contents.
- Do not silently change output naming, matching, source, or folder semantics
  beyond the decisions above.
- Do not claim completion based only on compilation or framebuffer/file output.
  Exercise representative real user flows.

## Required validation after each phase

Run the checks relevant to the phase and report exact results. Before final
handoff, run all of the following:

```text
go test ./...
go vet ./...
go test -race ./...
govulncheck ./...
cd frontend && pnpm run lint
cd frontend && pnpm run test
cd frontend && pnpm run build
```

Also run the Wails production build and Android release build/signature checks.
If a tool is unavailable, state the exact missing prerequisite and do not convert
the check into a pass.

## Handoff format

For every change set, report:

1. Audit IDs closed.
2. Root cause and behavioral contract implemented.
3. Files changed and any migrations/configuration introduced.
4. Tests added, including the regression each test proves.
5. Exact commands run and their results.
6. Residual risks, external secrets/signing material required, and follow-up IDs.

Do not mark an audit ID closed unless all of its acceptance criteria are met.
Begin with Phase 1 and stop after completing it for director review before
starting Phase 2.

---
