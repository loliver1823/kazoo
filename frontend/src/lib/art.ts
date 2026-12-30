// Art is served over HTTP (/cover, /artistart) instead of base64 across the
// JS bridge: the browser lazy-loads offscreen images, decodes off the main
// thread, and caches thumbnails — this is what keeps big grids snappy.
// Bump artVersion (via bustArt) after cover/photo edits to refresh URLs.
let artVersion = 1;
export function bustArt() { artVersion++; }
export function coverURL(path: string, size = 320): string {
    return `/cover?path=${encodeURIComponent(path)}&s=${size}&v=${artVersion}`;
}
export function artistArtURL(name: string): string {
    return `/artistart?name=${encodeURIComponent(name)}&v=${artVersion}`;
}

// Quality stamp from scan-time DB fields: "FLAC · 44.1 kHz" for lossless,
// "MP3 · 320 kbps" for lossy, "" when unknown.
export function fmtQualityStamp(codec?: string, sampleRate?: number, bitrate?: number): string {
    const c = (codec || "").toUpperCase();
    if (!c) return "";
    if (c === "MIXED") return "Mixed";
    const lossy = ["MP3", "AAC", "M4A", "OGG", "OPUS", "VORBIS", "WMA"].includes(c);
    if (lossy) return bitrate && bitrate > 0 ? `${c} · ${bitrate} kbps` : c;
    if (sampleRate && sampleRate > 0) {
        const khz = sampleRate / 1000;
        return `${c} · ${Number.isInteger(khz) ? khz : khz.toFixed(1)} kHz`;
    }
    return c;
}

// Artists already looked up on Spotify this session, so ones that simply
// aren't there aren't asked about on every page open.
export const enrichAttempted = new Set<string>();
