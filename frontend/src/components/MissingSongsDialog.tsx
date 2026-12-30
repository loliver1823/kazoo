import { useState } from "react";
import { Download } from "lucide-react";
import { Button } from "@/components/ui/button";
import { Checkbox } from "@/components/ui/checkbox";
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { OnlineCover } from "@/components/LibraryArt";
import { FixTrackMatchDialog } from "@/components/FixTrackMatchDialog";
import type { backend } from "../../wailsjs/go/models";
import type { OnlineRelease } from "@/hooks/useGetMusic";
import { onlineTypeLabel } from "@/lib/releases";
import { plural } from "@/lib/utils";

type Release = backend.ArtistReleaseCheck;
type Song = backend.MissingSong;

// A song on a single and its album is one choice, so it goes by name.
const songKey = (s: Song) => s.name.toLowerCase();
const releaseKey = (r: Release) => `release:${r.id}`;
const keysOf = (r: Release) => (r.missing?.length ? r.missing.map(songKey) : [releaseKey(r)]);
const length = (seconds: number) => (seconds > 0 ? `${Math.floor(seconds / 60)}:${(seconds % 60).toString().padStart(2, "0")}` : "");

// What "Get missing" is about to fetch, song by song: untick what isn't
// wanted, or point out the copy that is already in the library.
export function MissingSongsDialog({ artist, releases, onClose, onGet, onFixed }: {
    artist: string; releases: Release[]; onClose: () => void; onGet: (list: OnlineRelease[]) => void; onFixed: () => void;
}) {
    const [skipped, setSkipped] = useState<Set<string>>(new Set());
    const [fixing, setFixing] = useState<Song | null>(null);
    const all = [...new Set(releases.flatMap(keysOf))];
    const picked = all.filter((k) => !skipped.has(k));
    const set = (keys: string[], on: boolean) => setSkipped((old) => {
        const next = new Set(old);
        for (const k of keys) { if (on) next.delete(k); else next.add(k); }
        return next;
    });
    const get = () => {
        onGet(releases.filter((r) => keysOf(r).some((k) => !skipped.has(k)))
            .map((r) => ({ id: r.id, name: r.name, url: r.url, skip: (r.missing || []).filter((s) => skipped.has(songKey(s))).map((s) => s.id) })));
        onClose();
    };
    return (
        <Dialog open onOpenChange={(o) => { if (!o) onClose(); }}>
            <DialogContent className="flex max-h-[85vh] max-w-2xl flex-col sm:max-w-2xl">
                <DialogHeader>
                    <DialogTitle>Missing songs by {artist}</DialogTitle>
                    <DialogDescription>Untick anything you don't want. If you already have a song, use Fix match to show Kazoo which one it is.</DialogDescription>
                </DialogHeader>
                {releases.length === 0 && <p className="py-6 text-center text-sm text-muted-foreground">Nothing is missing any more.</p>}
                <div className="-mr-3 min-h-0 flex-1 space-y-5 overflow-y-auto pr-3">
                    {releases.map((r) => {
                        const keys = keysOf(r), on = keys.filter((k) => !skipped.has(k)).length;
                        return (
                            <section key={r.id} aria-label={r.name}>
                                <label className="flex cursor-pointer items-center gap-3 rounded-md p-2 hover:bg-accent">
                                    <Checkbox className="size-5" checked={on === 0 ? false : on === keys.length ? true : "indeterminate"} onCheckedChange={() => set(keys, on < keys.length)} aria-label={`All of ${r.name}`} />
                                    <span className="h-11 w-11 shrink-0"><OnlineCover url={r.cover} /></span>
                                    <span className="min-w-0">
                                        <span className="block truncate font-semibold">{r.name}</span>
                                        <span className="block text-xs text-muted-foreground">
                                            {[r.releaseDate.slice(0, 4), onlineTypeLabel(r.type), r.haveTracks > 0 ? `you have ${r.haveTracks} of ${r.totalTracks}` : plural(r.totalTracks, "song")].filter(Boolean).join(" · ")}
                                        </span>
                                    </span>
                                </label>
                                {(r.missing || []).map((s, i) => (
                                    <div key={s.id || i} className="flex items-center gap-2 rounded-md pl-8 pr-1 hover:bg-accent">
                                        <label className="flex min-w-0 flex-1 cursor-pointer items-center gap-3 py-2">
                                            <Checkbox className="size-5" checked={!skipped.has(songKey(s))} onCheckedChange={(c) => set([songKey(s)], c === true)} aria-label={s.name} />
                                            <span className="truncate text-sm">{s.name}</span>
                                            <span className="ml-auto shrink-0 text-xs tabular-nums text-muted-foreground">{length(s.seconds)}</span>
                                        </label>
                                        {s.id && <Button variant="ghost" size="sm" className="shrink-0 text-muted-foreground" aria-label={`Fix match for ${s.name}`} onClick={() => setFixing(s)}>Fix match</Button>}
                                    </div>
                                ))}
                            </section>
                        );
                    })}
                </div>
                <DialogFooter>
                    <Button variant="ghost" className="sm:mr-auto" onClick={() => set(all, picked.length === 0)}>{picked.length === 0 ? "Tick all" : "Untick all"}</Button>
                    <Button variant="outline" onClick={onClose}>Cancel</Button>
                    <Button disabled={picked.length === 0} onClick={get}><Download className="h-4 w-4" /> Get {picked.some((k) => k.startsWith("release:")) ? "them" : plural(picked.length, "song")}</Button>
                </DialogFooter>
                {fixing && (
                    <FixTrackMatchDialog open spotifyId={fixing.id} initialQuery={fixing.name} onClose={() => setFixing(null)} onApplied={onFixed} />
                )}
            </DialogContent>
        </Dialog>
    );
}
