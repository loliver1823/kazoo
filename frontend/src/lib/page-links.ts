import type { PageType } from "@/components/Sidebar";
import type { backend } from "../../wailsjs/go/models";
import { LinkOnlineArtist } from "../../wailsjs/go/main/App";
// Cross-page "open X" requests. The target page may not be mounted (or, being
// lazy-loaded, even fetched yet), so the target is stashed here and App is
// told to switch pages; the page takes it on mount, or from the event when it
// is already open. Living outside the page modules means opening a page never
// statically imports it into the main bundle (AUD-034).

// Search results, profile playlists and On Spotify cards open a playlist in
// the Playlist Sync page. Opening is metadata-style — retrieved and cached,
// NOT added to the sync list.
let pendingPlaylistUrl: string | null = null;
export function openSpotifyPlaylistView(url: string) {
    pendingPlaylistUrl = url;
    window.dispatchEvent(new CustomEvent("kazoo:open-playlist-sync"));
}
export function takePendingPlaylistUrl(): string | null {
    const url = pendingPlaylistUrl;
    pendingPlaylistUrl = null;
    return url;
}

// Other pages (e.g. the synced-playlist context menu) land on a library view.
// "from" is the page Back returns to.
export type LibraryLinkRoute = ({ kind: "artist"; name: string } | { kind: "album"; album: backend.LibraryAlbum }) & { from?: PageType };
let pendingLibraryRoute: LibraryLinkRoute | null = null;
function openLibraryRoute(route: LibraryLinkRoute) {
    pendingLibraryRoute = route;
    window.dispatchEvent(new CustomEvent("kazoo:open-library"));
}
export function openLibraryArtist(name: string, from?: PageType) {
    openLibraryRoute({ kind: "artist", name, from });
}
export function openLibraryAlbum(album: backend.LibraryAlbum, from?: PageType) {
    openLibraryRoute({ kind: "album", album, from });
}
// Every artist has one page, in the library or not. An artist whose name is
// taken by a different one in the library opens as a plain online listing.
export async function openOnlineArtist(artist: { id: string; name: string; url: string }, from?: PageType) {
    const name = await LinkOnlineArtist(artist.name, artist.id).catch(() => "");
    if (name) openLibraryArtist(name, from);
    else openOnlineItem(artist.url);
}
// Shows a Spotify link (album, song, artist) on the Search page.
export function openOnlineItem(url: string) {
    window.dispatchEvent(new CustomEvent("kazoo:fetch-url", { detail: url }));
}
// Opens the Search page ready to look for Spotify playlists by name.
let playlistSearchWanted = false;
export function openPlaylistSearch() {
    playlistSearchWanted = true;
    goToPage("main");
}
export function takePlaylistSearch(): boolean {
    const wanted = playlistSearchWanted;
    playlistSearchWanted = false;
    return wanted;
}
// Sent when a playlist changed outside the library page.
export const PLAYLISTS_CHANGED = "kazoo:playlists-changed";
export function goToPage(page: PageType) {
    window.dispatchEvent(new CustomEvent("kazoo:go-page", { detail: page }));
}
export function takePendingLibraryRoute(): LibraryLinkRoute | null {
    const route = pendingLibraryRoute;
    pendingLibraryRoute = null;
    return route;
}
