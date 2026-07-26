import { useState } from "react";
import { Clock, X } from "lucide-react";
import { useDownloadProgress } from "@/hooks/useDownloadProgress";
import { useCommunityBreak, formatBreakDuration, BREAK_SOON_MINUTES } from "@/hooks/useCommunityBreak";
const DISMISSED_KEY = "kazoo_cooldown_dismissed_event";
export function CooldownBanner() {
    const progress = useDownloadProgress();
    const breakInfo = useCommunityBreak();
    const isCooldown = Boolean(progress.cooldown) && (progress.cooldown_secs ?? 0) > 0;
    const eventID = progress.cooldown_event_id ?? 0;
    const [dismissedEventID, setDismissedEventID] = useState(() => {
        const stored = Number(localStorage.getItem(DISMISSED_KEY));
        return Number.isFinite(stored) ? stored : 0;
    });
    const dismiss = (id: number) => {
        setDismissedEventID(id);
        localStorage.setItem(DISMISSED_KEY, String(id));
    };

    // Scheduled break, known ahead of time from the server's own countdown.
    // Shown whether or not a download has hit it yet — the point is to know
    // before queueing an album, not after.
    const breakSoon = breakInfo.known && !breakInfo.onBreak && breakInfo.minutes > 0 && breakInfo.minutes <= BREAK_SOON_MINUTES;
    if (!isCooldown && (breakInfo.onBreak || breakSoon)) {
        const onBreak = breakInfo.onBreak;
        const text = onBreak
            ? `Server is on a scheduled break — downloads resume in ${formatBreakDuration(breakInfo.minutes)}. You can keep queueing.`
            : `Scheduled server break starts in ${formatBreakDuration(breakInfo.minutes)}.`;
        return (<div className="fixed top-12 left-1/2 z-50 -translate-x-1/2 animate-in fade-in slide-in-from-top-2">
          <div className={`flex items-center gap-2.5 rounded-lg border px-3.5 py-2 shadow-lg ${onBreak
            ? "border-amber-300 bg-amber-50 text-amber-700 dark:border-amber-800 dark:bg-amber-950 dark:text-amber-300"
            : "border-border bg-background text-muted-foreground"}`}>
            <Clock className="h-4 w-4 shrink-0"/>
            <p className="text-xs font-medium leading-tight">{text}</p>
          </div>
        </div>);
    }

    if (!isCooldown || dismissedEventID === eventID) {
        return null;
    }
    // A live break countdown beats the server's one-shot "try again in N
    // minutes" message, which goes stale the moment it's printed.
    const cooldownMessage = breakInfo.known && breakInfo.onBreak
        ? `Server is on a scheduled break — downloads resume in ${formatBreakDuration(breakInfo.minutes)}. You can keep queueing.`
        : progress.cooldown_message?.trim() || "The server is taking a scheduled short break.";
    return (<div className="fixed top-12 left-1/2 z-50 -translate-x-1/2 animate-in fade-in slide-in-from-top-2">
      <div className="flex items-center gap-2.5 rounded-lg border border-amber-300 bg-amber-50 px-3.5 py-2 text-amber-700 shadow-lg dark:border-amber-800 dark:bg-amber-950 dark:text-amber-300">
        <Clock className="h-4 w-4 shrink-0"/>
        <p className="text-xs font-medium leading-tight">
          {cooldownMessage}
        </p>
        <button type="button" onClick={() => dismiss(eventID)} aria-label="Dismiss" className="ml-1 shrink-0 rounded-md p-1 text-amber-600/70 transition-colors hover:bg-amber-100 hover:text-amber-700 dark:text-amber-400/70 dark:hover:bg-amber-900 dark:hover:text-amber-300">
          <X className="h-3.5 w-3.5"/>
        </button>
      </div>
    </div>);
}
