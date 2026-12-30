import type { backend } from "../../wailsjs/go/models";

export type ResultTab = "tracks" | "albums" | "artists" | "playlists" | "profiles" | "podcasts" | "audiobooks";
export type SearchSource = "spotify" | "qobuz";

export type SearchCache = {
    query: string;
    lastSearchedQuery: string;
    results: backend.SearchResponse | null;
    profiles: backend.SpotifyProfile[];
    profileView: { profile: backend.SpotifyProfile; items: backend.ProfilePlaylist[] | null } | null;
    activeTab: ResultTab;
    hasMore: Record<ResultTab, boolean>;
    source: SearchSource;
    qobuzTracks: backend.QobuzSearchTrack[];
    qobuzArtists: backend.QobuzArtistHit[];
};

// Search state survives page switches (e.g. opening a playlist and coming
// back) — the SearchBar unmounts, so results are cached at module level.
let searchCache: SearchCache | null = null;

export function getSearchCache(): SearchCache | null {
    return searchCache;
}

export function setSearchCache(next: SearchCache): void {
    searchCache = next;
}

// True when there are cached search results to return to — used by the
// back button on fetched items to land on the results instead of fetch mode.
export function hasCachedSearchResults(): boolean {
    if (!searchCache)
        return false;
    const r = searchCache.results;
    return !!(r && (r.tracks?.length || r.albums?.length || r.artists?.length || r.playlists?.length))
        || searchCache.profiles.length > 0
        || searchCache.qobuzTracks.length > 0;
}
