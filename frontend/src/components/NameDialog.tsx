import { useState } from "react";
import { Button } from "@/components/ui/button";
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { openPlaylistSearch } from "@/lib/page-links";
import { PLAYLIST_LINK, type NamePrompt } from "@/lib/name-prompt";

// Asks for a playlist's name, or for its Spotify link.
export function NameDialog({ data, onClose }: { data: NamePrompt | null; onClose: () => void }) {
    const [value, setValue] = useState(data?.value || "");
    // New dialog data resets the field (during render).
    const [shownData, setShownData] = useState(data);
    if (shownData !== data) { setShownData(data); setValue(data?.value || ""); }
    if (!data) return null;
    const badLink = !!data.link && value.trim() !== "" && !PLAYLIST_LINK.test(value);
    const submit = () => { const v = value.trim(); if (badLink) return; if (v) data.submit(v); onClose(); };
    return (
        <Dialog open={!!data} onOpenChange={(o) => !o && onClose()}>
            <DialogContent className={data.link ? "max-w-lg" : "max-w-sm"}>
                <DialogHeader>
                    <DialogTitle>{data.title}</DialogTitle>
                    {data.link && <DialogDescription>Paste the playlist's link. In Spotify: Share, then Copy link to playlist.</DialogDescription>}
                </DialogHeader>
                <input autoFocus value={value} onChange={(e) => setValue(e.target.value)}
                    onKeyDown={(e) => { if (e.key === "Enter") submit(); }}
                    placeholder={data.link ? "https://open.spotify.com/playlist/…" : "Playlist name"} aria-label={data.link ? "Spotify playlist link" : "Playlist name"}
                    className="h-9 w-full rounded-md bg-muted border border-border px-3 text-sm outline-none focus:border-primary" />
                {badLink && <p className="text-sm text-muted-foreground" role="alert">That isn't a Spotify playlist link.</p>}
                <DialogFooter>
                    {data.link && <Button variant="ghost" size="sm" className="sm:mr-auto" onClick={() => { onClose(); openPlaylistSearch(); }}>Search for one instead</Button>}
                    <Button variant="secondary" size="sm" onClick={onClose}>Cancel</Button>
                    <Button size="sm" disabled={badLink} onClick={submit}>{data.link ? "Sync" : "Save"}</Button>
                </DialogFooter>
            </DialogContent>
        </Dialog>
    );
}
