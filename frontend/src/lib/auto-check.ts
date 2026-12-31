// When the check that a person is asking opens by itself. A home library can't
// show it, so it opens on the PC of whoever is using Kazoo: once, not again and
// again. A check left alone is not opened again for an hour. After one that
// passed, the next comes when the pass has run out, but not within minutes: a
// service that wants another check at once would only keep asking.
const KEY = "kazoo_auto_check";
const PRESENT_FOR = 60_000;
export const AFTER_UNFINISHED = 60 * 60_000;
export const AFTER_PASSED = 15 * 60_000;

export interface LastAutoCheck {
    at: number;
    passed: boolean;
}

export function shouldOpenCheck(o: { needed: boolean; focused: boolean; lastInputAt: number; last: LastAutoCheck | null; now: number }): boolean {
    if (!o.needed || !o.focused || !o.lastInputAt || o.now - o.lastInputAt > PRESENT_FOR) return false;
    return !o.last || o.now - o.last.at >= (o.last.passed ? AFTER_PASSED : AFTER_UNFINISHED);
}

export function readLastCheck(): LastAutoCheck | null {
    try {
        const last = JSON.parse(localStorage.getItem(KEY) ?? "null");
        return typeof last?.at === "number" && last.at <= Date.now() ? { at: last.at, passed: last.passed === true } : null;
    } catch {
        return null;
    }
}

// Also noted for a check someone started with the button, so that no second one
// opens on top of it.
export function noteCheck(passed: boolean) {
    localStorage.setItem(KEY, JSON.stringify({ at: Date.now(), passed }));
}
