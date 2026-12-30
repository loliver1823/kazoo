// One shared poller for data that several parts of the app show at the same
// time. However many components listen there is one request at a time, the next
// one starts after the last one has answered, and listeners are only told when
// something really changed.
const ANSWER_LIMIT_MS = 15_000;

export interface PollFeed<T> {
    get: () => T;
    subscribe: (listener: () => void) => () => void;
    /** Ask now, for example after a button changed something. */
    refresh: () => Promise<void>;
}

export function createPollFeed<T>(options: {
    initial: T;
    fetch: () => Promise<T>;
    /** Wait before the next request, in milliseconds. */
    delay: (value: T) => number;
    label: string;
}): PollFeed<T> {
    let value = options.initial;
    let asked = 0;
    let shown = 0;
    let round = 0;
    let timer: ReturnType<typeof setTimeout> | undefined;
    const listeners = new Set<() => void>();

    const ask = async () => {
        const number = ++asked;
        let limit: ReturnType<typeof setTimeout> | undefined;
        try {
            const next = await Promise.race([
                options.fetch(),
                new Promise<never>((_, reject) => { limit = setTimeout(() => reject(new Error("no answer")), ANSWER_LIMIT_MS); }),
            ]);
            // A slow answer must not replace a newer one.
            if (number < shown) return;
            shown = number;
            const merged = keepUnchanged(value, next);
            if (merged === value) return;
            value = merged;
            listeners.forEach((listener) => listener());
        }
        catch (error) {
            console.error(`Failed to get ${options.label}:`, error);
        }
        finally {
            clearTimeout(limit);
        }
    };
    const run = async (mine: number) => {
        await ask();
        if (mine !== round) return;
        timer = setTimeout(() => void run(mine), options.delay(value));
    };

    return {
        get: () => value,
        subscribe: (listener) => {
            listeners.add(listener);
            if (listeners.size === 1) void run(++round);
            return () => {
                listeners.delete(listener);
                if (listeners.size > 0) return;
                round++;
                clearTimeout(timer);
            };
        },
        refresh: ask,
    };
}

/**
 * The new value, with every part that equals the old one replaced by the old
 * object, so React can skip whatever did not change. List entries are matched
 * by id when they have one, so they keep their identity when they move.
 */
export function keepUnchanged<T>(before: T, after: T): T {
    if (Object.is(before, after)) return before;
    if (typeof before !== "object" || typeof after !== "object" || before === null || after === null) return after;
    if (Array.isArray(before) !== Array.isArray(after)) return after;
    if (Array.isArray(before) && Array.isArray(after)) {
        const byID = new Map<unknown, unknown>();
        for (const entry of before) {
            const id = (entry as { id?: unknown } | null)?.id;
            if (id !== undefined) byID.set(id, entry);
        }
        const merged = after.map((entry, index) => {
            const id = (entry as { id?: unknown } | null)?.id;
            return keepUnchanged(id !== undefined ? byID.get(id) : before[index], entry);
        });
        const same = merged.length === before.length && merged.every((entry, index) => Object.is(entry, before[index]));
        return (same ? before : merged) as T;
    }
    const old = before as Record<string, unknown>;
    const merged: Record<string, unknown> = { ...(after as Record<string, unknown>) };
    const keys = Object.keys(merged);
    let same = keys.length === Object.keys(old).length;
    for (const key of keys) {
        merged[key] = keepUnchanged(old[key], merged[key]);
        if (!Object.is(merged[key], old[key])) same = false;
    }
    return same ? before : (merged as T);
}

/** The old set when both hold the same entries. */
export function keepSet<T>(before: Set<T>, after: Set<T>): Set<T> {
    return before.size === after.size && [...after].every((entry) => before.has(entry)) ? before : after;
}
