import { useDownloadQueueData } from "@/hooks/useDownloadQueueData";
import { useCommunityBreak, formatBreakDuration } from "@/hooks/useCommunityBreak";
import { Loader2, Pause, Timer } from "lucide-react";

// Compact download indicator living in the title bar next to the window
// controls: "3/12 Downloading… 2.4 MB/s" while working, plus the server's
// scheduled-break countdown. Clicking opens the queue.
export function TitleBarDownloadStatus() {
    const info = useDownloadQueueData() as any;
    const breakInfo = useCommunityBreak();
    const items = info.queue || [];
    const active = items.find((i: any) => i.status === "downloading");
    const queued = items.filter((i: any) => i.status === "queued").length;

    const onBreakNow = breakInfo.known && breakInfo.onBreak;
    // The countdown runs in both directions, so the time to the next break is
    // always known — worth showing at all times, not only once it's imminent:
    // it's what decides whether to start an album now or wait it out.
    const breakText = !breakInfo.known
        ? ""
        : onBreakNow
            ? `Server break · back in ${formatBreakDuration(breakInfo.minutes)}`
            : `Next break in ${formatBreakDuration(breakInfo.minutes)}`;
    const breakTip = onBreakNow
        ? "The download server is on a scheduled break. You can still queue tracks — they start automatically when it's back."
        : "Time until the download server's next scheduled break. Queued tracks resume automatically afterwards.";

    // Nothing queued: the break countdown alone still earns its place.
    if (!active && queued === 0) {
        if (!breakText) return null;
        return (
            <span title={breakTip}
                className={`flex h-7 items-center gap-1.5 rounded px-2 mr-1 text-xs animate-in fade-in duration-300 ${onBreakNow ? "text-amber-500" : "text-muted-foreground"}`}
                style={{ "--wails-draggable": "no-drag" } as React.CSSProperties}>
                <Timer className="h-3.5 w-3.5" />
                <span className="whitespace-nowrap">{breakText}</span>
            </span>
        );
    }

    // Finished items persist across sessions — only count this session's.
    const sessionStart = info.session_start_time || 0;
    const sessionDone = sessionStart > 0
        ? items.filter((i: any) =>
            (i.status === "completed" || i.status === "failed" || i.status === "skipped") &&
            (i.end_time || 0) >= sessionStart).length
        : 0;
    const total = sessionDone + queued + (active ? 1 : 0);
    const pos = Math.min(sessionDone + 1, total);

    const paused = !!info.paused;
    const cooling = !!info.cooldown;
    const secs = info.cooldown_secs || 0;
    const breakClock = `${Math.floor(secs / 60)}:${(secs % 60).toString().padStart(2, "0")}`;
    const speed = info.current_speed || 0;
    const onBreak = cooling || onBreakNow;

    // The server's own countdown outlasts the per-item cooldown timer, so
    // prefer it — a long break otherwise reads as a short one, repeatedly.
    const breakLabel = onBreakNow ? breakText : `Server break ${breakClock}`;

    const status = paused
        ? "Paused"
        : onBreak
            ? breakLabel
            : active
                ? `Downloading…${speed > 0.05 ? ` ${speed.toFixed(1)} MB/s` : ""}`
                : "Starting…";

    return (
        <button type="button"
            onClick={() => window.dispatchEvent(new CustomEvent("kazoo:open-queue"))}
            title={`Open download queue — ${breakTip}`}
            className="flex h-7 items-center gap-1.5 rounded px-2 mr-1 text-xs text-muted-foreground hover:bg-muted hover:text-foreground transition-colors animate-in fade-in duration-300"
            style={{ "--wails-draggable": "no-drag" } as React.CSSProperties}>
            {paused
                ? <Pause className="h-3.5 w-3.5 text-blue-500" />
                : onBreak
                    ? <Timer className="h-3.5 w-3.5 text-amber-500" />
                    : <Loader2 className="h-3.5 w-3.5 animate-spin text-primary" />}
            <span className="tabular-nums font-medium">{pos}/{total}</span>
            <span className="whitespace-nowrap">{status}</span>
            {!onBreak && !paused && breakText && (
                <span className="whitespace-nowrap text-muted-foreground/70">· {breakText.replace("Next break in ", "break in ")}</span>
            )}
        </button>
    );
}
