import { useSyncExternalStore } from "react";
import { getSettings, saveSettings, settingsErrorMessage } from "./settings";
import { toastWithSound as toast } from "./toast-with-sound";

// Synced wrapper around the download-source setting so the inline picker and the
// quality badges stay in lock-step without prop drilling.

let current: string = (() => {
    try { return getSettings().downloader || "auto"; } catch { return "auto"; }
})();
const listeners = new Set<() => void>();

export function setSource(v: string): void {
    if (v === current) return;
    const previous = current;
    current = v;
    const s = getSettings();
    saveSettings({ ...s, downloader: v as typeof s.downloader }).catch((error) => {
        // Not saved, so the queue still uses the old source: the picker
        // must not keep claiming the new one.
        if (current === v) {
            current = previous;
            listeners.forEach((l) => l());
        }
        toast.error(`Failed to save download source: ${settingsErrorMessage(error)}`);
    });
    listeners.forEach((l) => l());
}

export function useSource(): string {
    return useSyncExternalStore(
        (cb) => { listeners.add(cb); return () => { listeners.delete(cb); }; },
        () => current,
        () => current,
    );
}

// Whether a source has free, exact quality metadata (Qobuz / Auto use Qobuz).
export function sourceHasExactQuality(source: string): boolean {
    return source === "qobuz" || source === "auto" || source === "";
}

export function sourceLabel(source: string): string {
    switch (source) {
        case "tidal": return "Tidal";
        case "amazon": return "Amazon";
        case "qobuz": return "Qobuz";
        default: return "";
    }
}
