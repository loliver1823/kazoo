import { useCallback, useRef, useState } from "react";
import { fetchSpotifyMetadata } from "@/lib/api";
import { toastWithSound as toast } from "@/lib/toast-with-sound";
import { useDownload } from "@/hooks/useDownload";
import type { GetState } from "@/components/GetButton";
import type { TrackMetadata } from "@/types/api";

export interface OnlineRelease {
    id: string; name: string; url: string;
    /** When given, only these songs of the release are wanted. */
    only?: string[];
    /** Songs of the release that aren't wanted. */
    skip?: string[];
}

// Puts whole releases in the download queue without leaving the page. Songs
// the library already has are linked rather than fetched again (the queue
// checks each recording).
export function useGetMusic() {
    const { handleDownloadAll, handleDownloadTrack } = useDownload();
    const [states, setStates] = useState<Record<string, GetState>>({});
    const busy = useRef(new Set<string>());

    const run = async (id: string, work: () => Promise<boolean>) => {
        if (busy.current.has(id)) return;
        busy.current.add(id);
        setStates((s) => ({ ...s, [id]: "getting" }));
        let ok = false;
        try { ok = await work(); }
        catch (e) { toast.error(`${e}`); }
        if (!ok) busy.current.delete(id); // can be tried again
        setStates((s) => ({ ...s, [id]: ok ? "queued" : "idle" }));
    };

    const getRelease = (r: OnlineRelease) => run(r.id, async () => {
        const meta = await fetchSpotifyMetadata(r.url, false, 0, 300);
        const all: TrackMetadata[] = "track_list" in meta ? meta.track_list : [];
        const list = all.filter((t) => (!r.only || r.only.includes(t.spotify_id || "")) && !r.skip?.includes(t.spotify_id || ""));
        if (!list.length) { toast.error(`No songs found for ${r.name}`); return false; }
        // No batch name: several releases queued together would otherwise
        // share one playlist file.
        return handleDownloadAll(list);
    });

    const getReleases = async (list: OnlineRelease[]) => {
        for (const r of list) await getRelease(r);
    };

    const getTrack = (...args: Parameters<typeof handleDownloadTrack>) => run(args[0], () => handleDownloadTrack(...args));

    const stateOf = useCallback((id: string): GetState => states[id] ?? "idle", [states]);
    return { stateOf, getRelease, getReleases, getTrack };
}
