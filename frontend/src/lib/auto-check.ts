// When the check that a person is asking opens by itself. A home library can't
// show it, so it opens on a PC someone is using: once, not again and again. A
// check left alone is not opened again for an hour. A service may give one batch
// of songs per check, so after a check that brought songs the next opens as soon
// as it is needed. After one that brought none it waits: a service that wants
// another check at once would only keep asking.
const KEY = "kazoo_auto_check";
export const PRESENT_FOR = 60_000;
export const AFTER_UNFINISHED = 60 * 60_000;
export const AFTER_PASSED = 15 * 60_000;

export interface LastAutoCheck {
    at: number;
    passed: boolean;
}

export function checkIsDue(o: { last: LastAutoCheck | null; passWorked: boolean; now: number }): boolean {
    if (!o.last) return true;
    if (!o.last.passed) return o.now - o.last.at >= AFTER_UNFINISHED;
    return o.passWorked || o.now - o.last.at >= AFTER_PASSED;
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
