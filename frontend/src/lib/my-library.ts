// "My library": the part of a home library this person has picked out for
// themselves. Everything they download joins it by itself. Without a home
// library there is only one library, and none of this shows.

import { useCallback, useEffect, useState, useSyncExternalStore } from "react";
import { GetSavedTrackIDs, SetTracksSaved } from "../../wailsjs/go/main/App";
import { EventsOn } from "../../wailsjs/runtime/runtime";
import { getHome } from "@/lib/home";
import { toastWithSound as toast } from "@/lib/toast-with-sound";

const VIEW_KEY = "kazoo_home_library_view";

let saved: ReadonlySet<number> = new Set();
let loadSeq = 0;
const listeners = new Set<() => void>();

function publish(next: ReadonlySet<number>) {
    saved = next;
    listeners.forEach((l) => l());
}

async function refresh() {
    const seq = ++loadSeq;
    try {
        const ids = (await GetSavedTrackIDs()) || [];
        if (seq === loadSeq) publish(new Set(ids));
    } catch { /* offline; the next change or reconnect asks again */ }
}

function subscribe(listener: () => void) {
    listeners.add(listener);
    return () => { listeners.delete(listener); };
}

async function setSaved(ids: number[], on: boolean) {
    if (ids.length === 0) return;
    try {
        await SetTracksSaved(ids, on);
        const next = new Set(saved);
        ids.forEach((id) => { if (on) next.add(id); else next.delete(id); });
        loadSeq++; // an answer already on its way is older than this change
        publish(next);
        const songs = ids.length === 1 ? "Song" : `${ids.length} songs`;
        toast.success(on ? `${songs} added to My library` : `${songs} removed from My library`);
    } catch (err) {
        toast.error(`${err}`);
    }
}

export interface MyLibrary {
    /** Whether lists show only my own part. */
    mine: boolean;
    setMine: (mine: boolean) => void;
    has: (ids: number[]) => boolean;
    save: (ids: number[], on: boolean) => Promise<void>;
}

/** null when Kazoo isn't connected to a home library. */
export function useMyLibrary(): MyLibrary | null {
    const home = getHome();
    const ids = useSyncExternalStore(subscribe, () => saved);
    const [mine, setMineState] = useState(() => home !== null && localStorage.getItem(VIEW_KEY) !== "all");
    useEffect(() => {
        if (!home) return;
        void refresh();
        return EventsOn("library:changed", () => void refresh());
    }, [home]);
    const setMine = useCallback((value: boolean) => {
        setMineState(value);
        localStorage.setItem(VIEW_KEY, value ? "mine" : "all");
    }, []);
    if (!home) return null;
    return { mine, setMine, has: (list) => list.length > 0 && list.every((id) => ids.has(id)), save: setSaved };
}

/** Deleting files affects everyone, so on a home library only its owner can. */
export function canDeleteMusic(): boolean {
    const home = getHome();
    return !home || home.person.owner;
}
