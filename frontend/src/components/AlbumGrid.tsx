import type { ReactNode } from "react";
import { Bookmark, Check, Disc3, ListEnd, Pencil, Play, RefreshCw, Trash2, User } from "lucide-react";
import { ContextMenu, ContextMenuTrigger, ContextMenuContent, ContextMenuItem, ContextMenuSeparator } from "@/components/ui/context-menu";
import { Cover, QualityStamp } from "@/components/LibraryArt";
import { GetAlbumTracks } from "../../wailsjs/go/main/App";
import type { backend } from "../../wailsjs/go/models";
import { addToQueue, playQueue, toPlayerTrack } from "@/lib/player";
import { toastWithSound as toast } from "@/lib/toast-with-sound";

type Album = backend.LibraryAlbum;

async function playAlbumNow(a: Album) {
    try {
        const ts = await GetAlbumTracks(a.id);
        if (ts.length) playQueue(ts.map(toPlayerTrack));
    } catch (e) { toast.error(`${e}`); }
}
async function queueAlbumTracks(a: Album) {
    try {
        const ts = await GetAlbumTracks(a.id);
        if (ts.length) { addToQueue(ts.map(toPlayerTrack)); toast.success(`Added ${ts.length} track${ts.length === 1 ? "" : "s"} to queue`); }
    } catch (e) { toast.error(`${e}`); }
}

export function SelectBox({ checked, onToggle }: { checked: boolean; onToggle: () => void }) {
    const stop = (e: { stopPropagation: () => void; preventDefault: () => void }) => { e.stopPropagation(); e.preventDefault(); };
    return (
        <div
            onPointerDown={stop}
            onMouseDown={stop}
            onClick={(e) => { e.stopPropagation(); e.preventDefault(); onToggle(); }}
            className={`absolute top-2 left-2 h-6 w-6 rounded-md border-2 flex items-center justify-center cursor-pointer transition z-20 ${checked ? "bg-primary border-primary text-primary-foreground opacity-100" : "bg-background/70 border-foreground/60 opacity-0 group-hover:opacity-100 hover:border-primary"}`}>
            {checked && <Check className="h-4 w-4" />}
        </div>
    );
}


interface AlbumActions {
    onOpen: (a: Album) => void; onArtist?: (name: string) => void; onEdit?: (a: Album) => void;
    onDelete?: (a: Album) => void; onRefresh?: (a: Album) => void;
    // "My library" of a home library; the item shows only with a label.
    saveLabel?: string; onSave?: (a: Album) => void;
    selectedKeys?: Set<string>; onToggle?: (key: string) => void;
}

// One library album: cover, title and quality, with play on hover and its
// actions on right-click. extra goes under the card (it may hold a button).
export function AlbumCard({ album: a, sub, extra, onOpen, onArtist, onEdit, onDelete, onRefresh, saveLabel, onSave, selectedKeys, onSelect, onToggle }: AlbumActions & {
    album: Album; sub?: string; extra?: ReactNode; onSelect?: (e: { shiftKey: boolean; ctrlKey: boolean; metaKey: boolean }) => void;
}) {
    const card = (
        <ContextMenu>
            <ContextMenuTrigger asChild>
                <button onClick={(e) => { if (onSelect && (e.ctrlKey || e.metaKey || e.shiftKey)) onSelect(e); else onOpen(a); }}
                    className={`group flex w-full flex-1 flex-col items-stretch justify-start text-left rounded-lg p-3 transition ${selectedKeys?.has(a.id) ? "bg-accent ring-2 ring-primary" : "bg-card hover:bg-accent"}`}>
                    <div className="relative aspect-square min-h-0 mb-3">
                        <Cover path={a.coverPath} />
                        {onToggle && <SelectBox checked={!!selectedKeys?.has(a.id)} onToggle={() => onToggle(a.id)} />}
                        <div role="button" tabIndex={-1}
                            onClick={(e) => { e.stopPropagation(); void playAlbumNow(a); }}
                            className="absolute bottom-2 right-2 h-12 w-12 rounded-full bg-primary text-primary-foreground shadow-xl flex items-center justify-center opacity-0 translate-y-2 group-hover:opacity-100 group-hover:translate-y-0 transition cursor-pointer hover:scale-105">
                            <Play className="h-5 w-5 fill-current ml-0.5" />
                        </div>
                    </div>
                    <div className="font-semibold truncate text-sm">{a.title}</div>
                    <div className="text-xs text-muted-foreground truncate mt-0.5">{sub ?? `${a.year ? `${a.year} · ` : ""}${a.albumArtist}`}</div>
                    <div className="mt-1"><QualityStamp codec={a.codec} sampleRate={a.sampleRate} bitrate={a.bitrate} /></div>
                </button>
            </ContextMenuTrigger>
            <ContextMenuContent className="w-48">
                <ContextMenuItem onSelect={() => void playAlbumNow(a)}><Play className="h-4 w-4 mr-2" /> Play</ContextMenuItem>
                <ContextMenuItem onSelect={() => void queueAlbumTracks(a)}><ListEnd className="h-4 w-4 mr-2" /> Add to queue</ContextMenuItem>
                {saveLabel && onSave && <ContextMenuItem onSelect={() => onSave(a)}><Bookmark className="h-4 w-4 mr-2" /> {saveLabel}</ContextMenuItem>}
                <ContextMenuSeparator />
                <ContextMenuItem onSelect={() => onOpen(a)}><Disc3 className="h-4 w-4 mr-2" /> Go to album</ContextMenuItem>
                {onArtist && a.albumArtist && <ContextMenuItem onSelect={() => onArtist(a.albumArtist)}><User className="h-4 w-4 mr-2" /> Go to artist</ContextMenuItem>}
                {onEdit && <><ContextMenuSeparator /><ContextMenuItem onSelect={() => onEdit(a)}><Pencil className="h-4 w-4 mr-2" /> Edit album metadata</ContextMenuItem></>}
                {onRefresh && <ContextMenuItem onSelect={() => onRefresh(a)}><RefreshCw className="h-4 w-4 mr-2" /> Refresh metadata</ContextMenuItem>}
                {onDelete && <><ContextMenuSeparator /><ContextMenuItem className="text-destructive focus:text-destructive" onSelect={() => onDelete(a)}><Trash2 className="h-4 w-4 mr-2" /> Delete from library</ContextMenuItem></>}
            </ContextMenuContent>
        </ContextMenu>
    );
    if (!extra) return card;
    return <div className="flex flex-col gap-2">{card}<div className="px-3">{extra}</div></div>;
}

export function AlbumGrid({ albums, onSelect, ...actions }: AlbumActions & {
    albums: Album[]; onSelect?: (index: number, e: { shiftKey: boolean; ctrlKey: boolean; metaKey: boolean }) => void;
}) {
    return (
        <div className="grid gap-4" style={{ gridTemplateColumns: "repeat(auto-fill,minmax(min(160px,45%),1fr))" }}>
            {albums.map((a, i) => <AlbumCard key={a.id} album={a} {...actions} onSelect={onSelect ? (e) => onSelect(i, e) : undefined} />)}
        </div>
    );
}
