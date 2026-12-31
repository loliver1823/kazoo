import { useSyncExternalStore } from "react";
import { GetDownloadProgress } from "../../wailsjs/go/main/App";
import { createPollFeed } from "@/lib/poll-feed";
export interface DownloadProgressInfo {
    is_downloading: boolean;
    mb_downloaded: number;
    speed_mbps: number;
    rate_limited?: boolean;
    rate_limit_secs?: number;
    cooldown?: boolean;
    cooldown_secs?: number;
    cooldown_message?: string;
    cooldown_event_id?: number;
    needs_person?: boolean;
    pass_worked?: boolean;
}
const feed = createPollFeed<DownloadProgressInfo>({
    initial: {
        is_downloading: false,
        mb_downloaded: 0,
        speed_mbps: 0,
        rate_limited: false,
        rate_limit_secs: 0,
        cooldown: false,
        cooldown_secs: 0,
        cooldown_message: "",
    },
    fetch: () => GetDownloadProgress(),
    delay: () => 500,
    label: "download progress",
});
export function useDownloadProgress() {
    return useSyncExternalStore(feed.subscribe, feed.get);
}
