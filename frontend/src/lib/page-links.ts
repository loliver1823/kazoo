import type { backend } from "../../wailsjs/go/models";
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
export type LibraryLinkRoute = { kind: "artist"; name: string } | { kind: "album"; album: backend.LibraryAlbum };
let pendingLibraryRoute: LibraryLinkRoute | null = null;
function openLibraryRoute(route: LibraryLinkRoute) {
    pendingLibraryRoute = route;
    window.dispatchEvent(new CustomEvent("kazoo:open-library"));
}
export function openLibraryArtist(name: string) {
    openLibraryRoute({ kind: "artist", name });
}
export function openLibraryAlbum(album: backend.LibraryAlbum) {
    openLibraryRoute({ kind: "album", album });
}
export function takePendingLibraryRoute(): LibraryLinkRoute | null {
    const route = pendingLibraryRoute;
    pendingLibraryRoute = null;
    return route;
}
