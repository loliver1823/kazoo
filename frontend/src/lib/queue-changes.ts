import { GetDownloadQueue, GetDownloadQueueChanges } from "../../wailsjs/go/main/App";
import { backend } from "../../wailsjs/go/models";

// How long to do without the short answers after a home library that does not
// know them yet.
const RETRY_CHANGES_MS = 5 * 60_000;

let known: { version: string; queue: backend.DownloadItem[] } = { version: "", queue: [] };
let changesFrom = 0;

/**
 * The whole download queue. The list itself, which can be hundreds of
 * kilobytes, is only sent when it changed since the last time.
 */
export async function fetchDownloadQueue(): Promise<backend.DownloadQueueInfo> {
    if (Date.now() < changesFrom) return GetDownloadQueue();
    const base = known;
    let info: backend.DownloadQueueInfo;
    try {
        info = await GetDownloadQueueChanges(base.version);
    }
    catch {
        const whole = await GetDownloadQueue();
        changesFrom = Date.now() + RETRY_CHANGES_MS;
        return whole;
    }
    if (!info.unchanged) {
        known = { version: info.version || "", queue: info.queue };
        return info;
    }
    const active = new Map((info.active || []).map((item) => [item.id, item]));
    return Object.assign(info, { queue: active.size ? base.queue.map((item) => active.get(item.id) ?? item) : base.queue });
}
