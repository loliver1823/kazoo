import { useState } from "react";
import { ListMusic, ListPlus, Plus } from "lucide-react";
import { Button } from "@/components/ui/button";
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuSeparator, DropdownMenuTrigger } from "@/components/ui/dropdown-menu";
import { NameDialog } from "@/components/NameDialog";
import { AddTracksToPlaylist, CreatePlaylist, GetPlaylists } from "../../wailsjs/go/main/App";
import type { backend } from "../../wailsjs/go/models";
import type { NamePrompt } from "@/lib/name-prompt";
import { PLAYLISTS_CHANGED } from "@/lib/page-links";
import { toastWithSound as toast } from "@/lib/toast-with-sound";

// Adds one song to a playlist, a new one included.
export function AddToPlaylistMenu({ track }: { track: { id: number; title: string } }) {
    const [playlists, setPlaylists] = useState<backend.Playlist[]>([]);
    const [naming, setNaming] = useState<NamePrompt | null>(null);
    const add = async (id: number, name: string) => {
        try {
            const added = await AddTracksToPlaylist(id, [track.id]);
            toast.success(added > 0 ? `Added to ${name}` : `Already in ${name}`);
            window.dispatchEvent(new CustomEvent(PLAYLISTS_CHANGED));
        } catch (e) { toast.error(`${e}`); }
    };
    const addToNew = () => setNaming({
        title: "New playlist", value: "",
        submit: (name) => { void CreatePlaylist(name).then((id) => add(id, name)).catch((e) => toast.error(`${e}`)); },
    });
    return (
        <>
            <DropdownMenu onOpenChange={(open) => { if (open) GetPlaylists().then((l) => setPlaylists(l || [])).catch(() => setPlaylists([])); }}>
                <DropdownMenuTrigger asChild>
                    <Button variant="ghost" size="icon" className="h-8 w-8 shrink-0 text-muted-foreground hover:text-foreground" title="Add to playlist" aria-label={`Add ${track.title} to a playlist`}>
                        <ListPlus className="h-4 w-4" />
                    </Button>
                </DropdownMenuTrigger>
                <DropdownMenuContent side="top" align="start" className="max-h-80 w-56">
                    <DropdownMenuItem onSelect={addToNew}><Plus className="h-4 w-4" /> New playlist…</DropdownMenuItem>
                    {playlists.length > 0 && <DropdownMenuSeparator />}
                    {playlists.map((p) => (
                        <DropdownMenuItem key={p.id} onSelect={() => void add(p.id, p.name)}><ListMusic className="h-4 w-4" /> <span className="truncate">{p.name}</span></DropdownMenuItem>
                    ))}
                </DropdownMenuContent>
            </DropdownMenu>
            <NameDialog data={naming} onClose={() => setNaming(null)} />
        </>
    );
}
