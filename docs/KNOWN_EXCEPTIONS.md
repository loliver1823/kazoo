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

---

## Code Quality Notes

### Frontend lint — 386 errors

`pnpm run lint` currently reports 386 errors and 1 warning. These are
pre-existing style and type issues in the React/TS codebase. They are not
AUD-004 blockers but must not be misrepresented as clean. Tracked for
incremental cleanup.
