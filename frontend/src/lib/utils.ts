import { clsx, type ClassValue } from "clsx";
import { twMerge } from "tailwind-merge";
import { BrowserOpenURL } from "../../wailsjs/runtime/runtime";
import type { Settings } from "./settings";
export function cn(...inputs: ClassValue[]) {
    return twMerge(clsx(inputs));
}
export function sanitizePath(input: string, _os: string): string {
    const sanitized = input.trim();
    return sanitized.replace(/[<>:"/\\|?*]/g, "_");
}
export function joinPath(os: string, ...parts: string[]): string {
    const sep = os === "Windows" ? "\\" : "/";
    const filtered = parts.filter(Boolean);
    if (filtered.length === 0)
        return "";
    const joined = filtered
        .map((p, i) => {
        if (i === 0) {
            return p.replace(/[/\\]+$/g, "");
        }
        return p.replace(/^[/\\]+|[/\\]+$/g, "");
    })
        .filter(Boolean)
        .join(sep);
    return joined;
}
export function buildOutputPath(settings: Settings, folder?: string) {
    const os = settings.operatingSystem;
    const base = settings.downloadPath || "";
    const sanitized = folder ? sanitizePath(folder, os) : undefined;
    return sanitized ? joinPath(os, base, sanitized) : base;
}
export function openExternal(url: string) {
    if (!url)
        return;
    try {
        BrowserOpenURL(url);
    }
    catch (error) {
        if (typeof window !== "undefined") {
            window.open(url, "_blank", "noopener,noreferrer");
        }
    }
}
export function plural(count: number, noun: string): string {
    return `${count.toLocaleString()} ${noun}${count === 1 ? "" : "s"}`;
}
// Only ";" separates artists in a serialized artist field (CLAUDE.md
// "Artist separators"; the fullwidth form is accepted like the library
// scanner does). Commas, "&", "/" and "feat." live inside real names —
// "Chunk! No, Captain Chunk!", "Simon & Garfunkel", "AC/DC" — so they never
// split. Mirrors backend SplitArtistField.
export const ARTIST_FIELD_SEPARATOR = "; ";
export function splitArtistField(value: string): string[] {
    if (!value)
        return [];
    return value.split(/\s*[;；]\s*/).map((part) => part.trim()).filter(Boolean);
}
// Serializes names into one artist field that splitArtistField recovers.
export function joinArtistField(names: readonly string[]): string {
    return names.map((name) => (name || "").trim()).filter(Boolean).join(ARTIST_FIELD_SEPARATOR);
}
// First (primary) artist of a serialized credit, for "use first artist only"
// and template previews. Mirrors backend GetFirstArtist, so cover/lyrics
// sidecars are named exactly like the audio file the backend writes.
export function getFirstArtist(artistString: string): string {
    if (!artistString)
        return artistString;
    return splitArtistField(artistString)[0] ?? artistString.trim();
}
