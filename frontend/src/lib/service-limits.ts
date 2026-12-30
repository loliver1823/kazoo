import { backend } from "../../wailsjs/go/models";
import { formatWait } from "@/lib/wait";

// "4:52 am", with the day when it is not today.
export function clockTime(unixSecs: number, nowSecs: number): string {
    const at = new Date(unixSecs * 1000);
    const time = at.toLocaleTimeString([], { hour: "numeric", minute: "2-digit" });
    if (at.toDateString() === new Date(nowSecs * 1000).toDateString()) return time;
    return `${at.toLocaleDateString([], { weekday: "short" })} ${time}`;
}

export function arcodText(l: backend.ServiceLimits, nowSecs: number): string {
    const when = (at: number) => `${clockTime(at, nowSecs)} (in ${formatWait(at - nowSecs)})`;
    if (l.blocked_to > nowSecs) return `${l.arcod_down ? "not delivering songs right now" : "limit reached"}, tries again at ${when(l.blocked_to)}`;
    const used = `${l.hour_used} of ${l.hour_limit} songs used this hour`;
    if (l.hour_used >= l.hour_limit && l.frees_at > nowSecs) return `${used}, more from ${when(l.frees_at)}`;
    return l.hour_used > 0 && l.frees_at > nowSecs ? `${used}, first one frees up at ${clockTime(l.frees_at, nowSecs)}` : used;
}

export function zarzText(l: backend.ServiceLimits, nowSecs: number): string {
    const when = (at: number) => `${clockTime(at, nowSecs)} (in ${formatWait(at - nowSecs)})`;
    if (l.pass_until > nowSecs) return `check done, good until ${when(l.pass_until)}`;
    if (l.refused_until > nowSecs) {
        return l.pass_refused
            ? `took your check but then refused it, next try at ${when(l.refused_until)}`
            : `too many tries, no checks until ${when(l.refused_until)}`;
    }
    return "needs a check before the next song from there";
}
