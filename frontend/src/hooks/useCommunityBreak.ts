import { useState, useEffect, useRef } from "react";
import { GetCommunityBreakStatuses } from "../../wailsjs/go/main/App";

// The community API takes scheduled breaks. Its /api/break endpoint counts
// down to the NEXT state change either way: while up, remaining_minutes is
// the time until a break starts; while on break, the time until it ends.
// That makes breaks predictable instead of a surprise mid-queue.

export interface BreakInfo {
    /** A break is on right now. */
    onBreak: boolean;
    /** Minutes until the current break ends (onBreak) or the next one starts. */
    minutes: number;
    /** The status endpoint answered at all. */
    known: boolean;
}

// The Go CommunityBreakStatus (app.go). Its generated model is missing from
// wailsjs/go/models.ts, so the binding's value type is unchecked.
interface CommunityBreakStatus {
    enabled?: boolean;
    is_break?: boolean;
    remaining_minutes?: number;
    available?: boolean;
    error?: string;
}

const POLL_MS = 120_000;
/** Below this, an imminent break is worth warning about before a big queue. */
export const BREAK_SOON_MINUTES = 20;

export function useCommunityBreak(): BreakInfo {
    const [info, setInfo] = useState<BreakInfo>({ onBreak: false, minutes: 0, known: false });
    const timer = useRef<number | null>(null);

    useEffect(() => {
        let cancelled = false;
        const poll = async () => {
            try {
                const statuses: Record<string, CommunityBreakStatus | null | undefined> | null = await GetCommunityBreakStatuses();
                const entries = Object.values(statuses || {}).filter((s): s is CommunityBreakStatus => !!(s?.available && s?.enabled));
                if (cancelled || entries.length === 0) {
                    if (!cancelled) setInfo({ onBreak: false, minutes: 0, known: false });
                    return;
                }
                // The sources share one schedule, but if they ever diverge,
                // report the state that actually blocks downloading.
                const active = entries.filter((s) => s.is_break);
                if (active.length > 0) {
                    const worst = Math.max(...active.map((s) => s.remaining_minutes || 0));
                    setInfo({ onBreak: true, minutes: worst, known: true });
                } else {
                    const soonest = Math.min(...entries.map((s) => s.remaining_minutes || 0));
                    setInfo({ onBreak: false, minutes: soonest, known: true });
                }
            } catch {
                if (!cancelled) setInfo({ onBreak: false, minutes: 0, known: false });
            }
        };
        void poll();
        timer.current = window.setInterval(poll, POLL_MS);
        return () => {
            cancelled = true;
            if (timer.current) window.clearInterval(timer.current);
        };
    }, []);

    return info;
}

/** "1h 42m" / "8m" — compact enough for a banner or a chip. */
export function formatBreakDuration(minutes: number): string {
    if (minutes <= 0) return "under a minute";
    if (minutes < 60) return `${minutes}m`;
    const h = Math.floor(minutes / 60);
    const m = minutes % 60;
    return m === 0 ? `${h}h` : `${h}h ${m}m`;
}
