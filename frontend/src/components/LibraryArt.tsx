import { useState } from "react";
import { Music } from "lucide-react";
import { artistArtURL, coverURL, fmtQualityStamp } from "@/lib/art";

export function Cover({ path, circle, size = 320 }: { path: string; circle?: boolean; size?: number }) {
    const [failed, setFailed] = useState(false);
    // A new path gets a fresh load attempt (reset during render).
    const [shownPath, setShownPath] = useState(path);
    if (shownPath !== path) { setShownPath(path); setFailed(false); }
    const r = circle ? "rounded-full" : "rounded-md";
    if (!path || failed) {
        return (
            <div className={`${r} w-full h-full flex items-center justify-center bg-gradient-to-br from-muted to-card`}>
                <Music className="h-1/3 w-1/3 text-muted-foreground/40" />
            </div>
        );
    }
    return <img src={coverURL(path, size)} alt="" loading="lazy" decoding="async"
        className={`${r} object-cover w-full h-full bg-gradient-to-br from-muted to-card`}
        draggable={false} onError={() => setFailed(true)} />;
}

export function ArtistCover({ name, fallback, circle }: { name: string; fallback: string; circle?: boolean }) {
    const [failed, setFailed] = useState(false);
    // A new artist gets a fresh load attempt (reset during render).
    const [shownName, setShownName] = useState(name);
    if (shownName !== name) { setShownName(name); setFailed(false); }
    if (failed) return <Cover path={fallback} circle={circle} />;
    const r = circle ? "rounded-full" : "rounded-md";
    return <img src={artistArtURL(name)} alt="" loading="lazy" decoding="async"
        className={`${r} object-cover w-full h-full bg-gradient-to-br from-muted to-card`}
        draggable={false} onError={() => setFailed(true)} />;
}

// Remote art (search results, releases not in the library).
export function OnlineCover({ url, circle }: { url?: string; circle?: boolean }) {
    const r = circle ? "rounded-full" : "rounded-md";
    if (!url) return <div className={`${r} h-full w-full bg-muted`} />;
    return <img src={url} alt="" loading="lazy" decoding="async" draggable={false} className={`${r} h-full w-full object-cover bg-muted`} />;
}

export function QualityStamp({ codec, sampleRate, bitrate, className }: { codec?: string; sampleRate?: number; bitrate?: number; className?: string }) {
    const text = fmtQualityStamp(codec, sampleRate, bitrate);
    if (!text) return null;
    return (
        <span className={`inline-flex items-center rounded px-1.5 py-0.5 text-[10px] font-medium leading-none whitespace-nowrap bg-muted text-muted-foreground ${className || ""}`}>
            {text}
        </span>
    );
}
