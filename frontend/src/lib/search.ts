import { FindLibraryArtistName, GetArtistTopTracks, GetLibraryAlbums, GetLibraryArtistsList, GetLibraryTracks, GetLibraryTracksByIDs, MatchOnline, SearchQobuzArtists, SearchQobuzTracks, SearchSpotify, SearchSpotifyProfiles } from "../../wailsjs/go/main/App";
import { backend, main } from "../../wailsjs/go/models";
import { excludeCleanVariants } from "@/lib/clean";

export type SearchKind = "all" | "songs" | "albums" | "artists" | "playlists" | "profiles";

export interface LibraryHits {
    artists: backend.LibraryArtist[];
    albums: backend.LibraryAlbum[];
    songs: backend.LibraryTrack[];
}

export interface OnlineHits {
    artists: backend.SearchResult[];
    albums: backend.SearchResult[];
    songs: backend.SearchResult[];
    playlists: backend.SearchResult[];
    qobuzSongs: backend.QobuzSearchTrack[];
    qobuzArtists: backend.QobuzArtistHit[];
}

export const EMPTY_LIBRARY: LibraryHits = { artists: [], albums: [], songs: [] };
export const EMPTY_ONLINE: OnlineHits = { artists: [], albums: [], songs: [], playlists: [], qobuzSongs: [], qobuzArtists: [] };
export const EMPTY_MATCHES = backend.OnlineMatches.createFrom({ artists: {}, albums: {}, tracks: {} });

const PAGE = 50;

export function isLink(text: string): boolean {
    return /^(https?:\/\/|www\.)\S+$/i.test(text.trim()) || /^spotify:\S+$/i.test(text.trim());
}
export function isSpotifyLink(text: string): boolean {
    return isLink(text) && /spotify\.com|spotify\.link|^spotify:/i.test(text.trim());
}

// Names as people type them: no case, accents or punctuation.
function fold(s: string): string {
    return s.normalize("NFD").replace(/\p{M}/gu, "").toLowerCase().replace(/[^\p{L}\p{N}]+/gu, " ").trim();
}

// Exact names first, then names starting with the query, then the rest in the
// order they came.
export function rankByName<T>(items: T[], query: string, name: (item: T) => string): T[] {
    const q = fold(query);
    const score = (item: T) => {
        const n = fold(name(item));
        return n === q ? 0 : n.startsWith(q) ? 1 : ` ${n}`.includes(` ${q}`) ? 2 : 3;
    };
    return items.map((item, i) => ({ item, i, s: score(item) })).sort((a, b) => a.s - b.s || a.i - b.i).map((x) => x.item);
}

// Whether a name is part of what was typed, or the other way around: online
// search also lists similar artists, and the library lists everyone credited.
export function namesMatch(name: string, query: string): boolean {
    const n = ` ${fold(name)} `, q = ` ${fold(query)}`;
    return n.trim() !== "" && (n.includes(q) || `${q} `.includes(n));
}

// Spotify pads its results with music by similar artists. Kept are the ones
// by the best matching artist or named after them; when the query isn't just
// an artist's name, also the top few and any that share a word with it.
export function relevantTo<T extends { name: string; artists?: string }>(query: string, artist: string | undefined, items: T[]): T[] {
    const q = fold(query), best = fold(artist || "");
    if (!q || !best) return items;
    const words = new Set(q.split(" ").filter((w) => w.length > 2));
    return items.filter((item, i) => {
        const text = ` ${fold(item.name)} ${fold(item.artists || "")} `;
        return text.includes(` ${best} `) || (q !== best && (i < 5 || text.split(" ").some((w) => words.has(w))));
    });
}

const RECENT_KEY = "kazoo_recent_searches";
export function recentSearches(): string[] {
    try {
        const list: unknown = JSON.parse(localStorage.getItem(RECENT_KEY) || "[]");
        return Array.isArray(list) ? list.filter((q) => typeof q === "string") : [];
    } catch { return []; }
}
export function rememberSearch(query: string) {
    const rest = recentSearches().filter((q) => fold(q) !== fold(query));
    try { localStorage.setItem(RECENT_KEY, JSON.stringify([query, ...rest].slice(0, 12))); } catch { /* storage full or off */ }
}

export async function searchLibrary(query: string): Promise<LibraryHits> {
    const [artists, albums, songs] = await Promise.all([
        GetLibraryArtistsList(query, "count", true, false),
        GetLibraryAlbums(query, "year", true, false),
        GetLibraryTracks(backend.LibraryQuery.createFrom({ search: query, filters: {}, sort: "title", desc: false, limit: 200, offset: 0 })),
    ]);
    const hits: LibraryHits = {
        artists: rankByName(artists || [], query, (a) => a.name),
        albums: rankByName(albums || [], query, (a) => a.title),
        songs: rankByName(songs || [], query, (t) => t.title),
    };
    // Searching for an artist means their best-known songs, not A to Z.
    const top = hits.artists[0];
    if (top && fold(top.name) === fold(query)) {
        const ids = ((await GetArtistTopTracks(top.name).catch(() => [])) || []).filter((t) => t.inLibrary && t.libraryTrackId).map((t) => t.libraryTrackId!);
        if (ids.length > 0) {
            const popular = (await GetLibraryTracksByIDs(ids)) || [];
            const seen = new Set(popular.map((t) => t.id));
            hits.songs = [...popular, ...hits.songs.filter((t) => !seen.has(t.id))];
        }
    }
    return hits;
}

export async function searchQobuz(query: string): Promise<Pick<OnlineHits, "qobuzSongs" | "qobuzArtists">> {
    const [songs, artists] = await Promise.all([SearchQobuzTracks(query), SearchQobuzArtists(query).catch(() => [])]);
    return { qobuzSongs: songs || [], qobuzArtists: artists || [] };
}

// Spotify has the widest catalogue; Qobuz answers when it finds nothing or
// can't be reached.
export async function searchOnline(query: string): Promise<OnlineHits> {
    let failure: unknown = null;
    const r = await SearchSpotify(main.SpotifySearchRequest.createFrom({ query, limit: PAGE })).catch((e) => { failure = e; return null; });
    const hits: OnlineHits = {
        ...EMPTY_ONLINE,
        artists: r?.artists || [],
        albums: relevantTo(query, r?.artists?.[0]?.name, excludeCleanVariants(r?.albums || [])),
        songs: relevantTo(query, r?.artists?.[0]?.name, excludeCleanVariants(r?.tracks || [])),
        playlists: r?.playlists || [],
    };
    if (hits.artists.length + hits.albums.length + hits.songs.length > 0) return hits;
    try { return { ...hits, ...(await searchQobuz(query)) }; }
    catch (e) { throw failure ?? e; }
}

export async function searchProfiles(query: string): Promise<backend.SpotifyProfile[]> {
    return (await SearchSpotifyProfiles(query).catch(() => [])) || [];
}

export async function matchLibrary(hits: OnlineHits): Promise<backend.OnlineMatches> {
    const item = (r: backend.SearchResult) => ({ id: r.id, name: r.name, artist: r.artists || "", durationMs: r.duration_ms || 0, totalTracks: r.total_tracks || 0 });
    return MatchOnline(backend.OnlineMatchRequest.createFrom({
        artists: hits.artists.map(item),
        albums: hits.albums.map(item),
        tracks: [
            ...hits.songs.map(item),
            ...hits.qobuzSongs.map((t) => ({ id: `qobuz_${t.id}`, name: t.title, artist: t.artist, durationMs: t.durationMs, totalTracks: 0 })),
        ],
    }));
}

// Online search forgives typos and finds "song artist" together; what it finds
// in the library is added to the library's own hits. Of the artists only the
// best match counts: the rest are ones Spotify thinks are similar.
export async function addOwnedMatches(library: LibraryHits, online: OnlineHits, matches: backend.OnlineMatches): Promise<LibraryHits> {
    const haveArtist = new Set(library.artists.map((a) => fold(a.name)));
    const haveAlbum = new Set(library.albums.map((a) => a.id));
    const haveSong = new Set(library.songs.map((t) => t.id));
    const best = online.artists[0] && matches.artists[online.artists[0].id];
    const names = best && !haveArtist.has(fold(best)) ? [best] : [];
    const artists = await Promise.all(names.map(async (n) => {
        const spelled = (await FindLibraryArtistName(n)) || n;
        return ((await GetLibraryArtistsList(spelled, "count", true, false)) || []).find((a) => a.name === spelled);
    }));
    const albums = new Map(Object.values(matches.albums).map((m) => [m.album.id, m.album]));
    const ids = [...new Set(Object.values(matches.tracks))].filter((id) => !haveSong.has(id));
    return {
        artists: [...library.artists, ...artists.filter((a) => a !== undefined)],
        albums: [...library.albums, ...[...albums.values()].filter((a) => !haveAlbum.has(a.id))],
        songs: ids.length > 0 ? [...library.songs, ...((await GetLibraryTracksByIDs(ids)) || [])] : library.songs,
    };
}
