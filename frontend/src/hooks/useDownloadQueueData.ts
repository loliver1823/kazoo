import { useSyncExternalStore } from "react";
import { fetchDownloadQueue } from "@/lib/queue-changes";
import { backend } from "../../wailsjs/go/models";
import { createPollFeed } from "@/lib/poll-feed";

const feed = createPollFeed<backend.DownloadQueueInfo>({
    initial: new backend.DownloadQueueInfo({
        is_downloading: false,
        queue: [],
        current_speed: 0,
        total_downloaded: 0,
        session_start_time: 0,
        queued_count: 0,
        completed_count: 0,
        failed_count: 0,
        skipped_count: 0,
    }),
    fetch: fetchDownloadQueue,
    delay: (info) => (info.is_downloading ? 500 : 1000),
    label: "download queue",
});

/** Ask for the queue now, after changing it. */
export const refreshDownloadQueue = feed.refresh;

export function useDownloadQueueData() {
    return useSyncExternalStore(feed.subscribe, feed.get);
}
