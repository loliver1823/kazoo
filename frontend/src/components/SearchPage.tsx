import { useCallback, useEffect, useMemo, useRef, useState, type ReactNode } from "react";
import { Pause, Play, Search, X } from "lucide-react";
import { BackBar } from "@/components/BackBar";
import { Button } from "@/components/ui/button";
import { InputWithContext } from "@/components/ui/input-with-context";
import { Spinner } from "@/components/ui/spinner";
import { ArtistCover, Cover, OnlineCover, QualityStamp } from "@/components/LibraryArt";
import { QualityBadge } from "@/components/QualityBadge";
import { GetButton } from "@/components/GetButton";
import { ReleaseCard } from "@/components/ReleaseCard";
import { useGetMusic } from "@/hooks/useGetMusic";
import { GetUserPlaylists, SearchSpotifyByType } from "../../wailsjs/go/main/App";
import { EventsOn } from "../../wailsjs/runtime/runtime";
import { backend, main } from "../../wailsjs/go/models";
import { openLibraryAlbum, openLibraryArtist, openOnlineArtist, openOnlineItem, openSpotifyPlaylistView, takePlaylistSearch } from "@/lib/page-links";
import { playQueue, toggle, toPlayerTrack, usePlayer } from "@/lib/player";
import { excludeCleanVariants } from "@/lib/clean";
import { plural } from "@/lib/utils";
import { addOwnedMatches, EMPTY_LIBRARY, EMPTY_MATCHES, EMPTY_ONLINE, isLink, isSpotifyLink, matchLibrary, namesMatch, recentSearches, relevantTo, rememberSearch, searchLibrary, searchOnline, searchProfiles, searchQobuz, type LibraryHits, type OnlineHits, type SearchKind } from "@/lib/search";

const GRID = "repeat(auto-fill,minmax(min(150px,45%),1fr))";
const PLACEHOLDER: Partial<Record<SearchKind, string>> = { playlists: "Search Spotify playlists by name, or paste a playlist link", profiles: "Search Spotify profiles by name" };
const KINDS: { key: SearchKind; label: string }[] = [
    { key: "all", label: "Everything" },
    { key: "songs", label: "Songs" },
    { key: "albums", label: "Albums" },
    { key: "artists", label: "Artists" },
    { key: "playlists", label: "Playlists" },
    { key: "profiles", label: "Profiles" },
];
// How many of each show under Everything; choosing a kind shows the rest.
const FEW = { artists: 6, albums: 12, songs: 6, playlists: 6, profiles: 6 };

type Results = {
    query: string; // the query these results are for
    library: LibraryHits;
    online: OnlineHits;
    matches: backend.OnlineMatches;
    profiles: backend.SpotifyProfile[];
    exhausted: SearchKind[]; // kinds with nothing more to load
};
const NO_RESULTS: Results = { query: "", library: EMPTY_LIBRARY, online: EMPTY_ONLINE, matches: EMPTY_MATCHES, profiles: [], exhausted: [] };

// The page unmounts while an album or artist is open; coming back shows the
// same search.
let saved: { query: string; kind: SearchKind; results: Results } = { query: "", kind: "all", results: NO_RESULTS };

// Sent here to find a playlist, the page starts clean, on that kind.
function startingSearch() {
    if (takePlaylistSearch()) saved = { query: "", kind: "playlists", results: NO_RESULTS };
    return saved;
}

function fmtDuration(ms: number): string {
    const s = Math.floor(ms / 1000);
    return `${Math.floor(s / 60)}:${(s % 60).toString().padStart(2, "0")}`;
}
const year = (date?: string) => (date || "").slice(0, 4);

function Section({ title, note, children }: { title: string; note?: string; children: ReactNode }) {
    return (
        <section className="space-y-4" aria-label={title}>
            <div className="flex items-baseline gap-3">
                <h2 className="text-xl font-bold">{title}</h2>
                {note && <span className="text-sm text-muted-foreground">{note}</span>}
            </div>
            {children}
        </section>
    );
}

function SongRow({ cover, title, sub, badge, right, onOpen }: { cover: ReactNode; title: string; sub: string; badge?: ReactNode; right: ReactNode; onOpen: () => void }) {
    return (
        <div className="flex items-center gap-3 border-b px-1 py-2 last:border-b-0">
            <button type="button" onClick={onOpen} className="flex min-w-0 flex-1 items-center gap-3 text-left cursor-pointer">
                <div className="h-11 w-11 shrink-0">{cover}</div>
                <div className="min-w-0">
                    <div className="flex items-center gap-2 min-w-0"><span className="truncate text-sm font-medium">{title}</span>{badge}</div>
                    <div className="truncate text-xs text-muted-foreground">{sub}</div>
                </div>
            </button>
            {right}
        </div>
    );
}

export function SearchPage({ onOpenLink, onBrowseQobuzArtist }: { onOpenLink: (url: string) => void; onBrowseQobuzArtist: (name: string) => void }) {
    const [query, setQuery] = useState(() => startingSearch().query);
    const [kind, setKind] = useState<SearchKind>(saved.kind);
    const [results, setResults] = useState<Results>(saved.results);
    const [onlineFor, setOnlineFor] = useState(saved.results.query); // query whose online search has finished
    const [error, setError] = useState("");
    const [loadingMore, setLoadingMore] = useState(false);
    const [profile, setProfile] = useState<{ of: backend.SpotifyProfile; playlists: backend.ProfilePlaylist[] | null } | null>(null);
    const latest = useRef(saved.results.query);
    const { stateOf, getRelease, getTrack } = useGetMusic();
    const player = usePlayer();
    const playing = player.queue[player.index];

    useEffect(() => { saved = { query, kind, results }; }, [query, kind, results]);

    const text = query.trim();
    const recent = useMemo(() => (text ? [] : recentSearches()), [text]);
    const badLink = isLink(text) && !isSpotifyLink(text);

    useEffect(() => {
        if (!text || isLink(text) || text === latest.current) return;
        const timer = window.setTimeout(() => {
            latest.current = text;
            const current = () => latest.current === text;
            setError("");
            setProfile(null);
            // The library answers at once; the online half follows.
            const library = searchLibrary(text).catch(() => EMPTY_LIBRARY);
            void library.then((hits) => { if (current()) setResults({ ...NO_RESULTS, query: text, library: hits }); });
            void (async () => {
                try {
                    const online = await searchOnline(text);
                    const matches = await matchLibrary(online).catch(() => EMPTY_MATCHES);
                    const own = await addOwnedMatches(await library, online, matches).catch(() => library);
                    if (current()) setResults((r) => ({ ...r, query: text, library: own, online, matches }));
                } catch (e) {
                    if (current()) setError(`${e instanceof Error ? e.message : e}`);
                } finally {
                    if (current()) setOnlineFor(text);
                }
                // A slow profile lookup never holds up the rest.
                const profiles = await searchProfiles(text);
                if (current()) setResults((r) => ({ ...r, profiles }));
            })();
        }, 350);
        return () => window.clearTimeout(timer);
    }, [text]);

    // Finished downloads move into the library half.
    const refresh = useCallback(async () => {
        const { query: q, online } = saved.results;
        if (!q) return;
        try {
            const [hits, matches] = await Promise.all([searchLibrary(q), matchLibrary(online)]);
            const library = await addOwnedMatches(hits, online, matches);
            setResults((r) => (r.query === q ? { ...r, library, matches } : r));
        } catch { /* the next change tries again */ }
    }, []);
    useEffect(() => {
        let timer: ReturnType<typeof setTimeout> | null = null;
        const off = EventsOn("library:changed", () => {
            if (timer) clearTimeout(timer);
            timer = setTimeout(() => void refresh(), 1500);
        });
        return () => { off(); if (timer) clearTimeout(timer); };
    }, [refresh]);

    const change = (value: string) => {
        setQuery(value);
        if (!value.trim()) { latest.current = ""; setResults(NO_RESULTS); setOnlineFor(""); setError(""); setProfile(null); }
        // A pasted link opens by itself.
        if (isSpotifyLink(value) && value.trim().length - text.length > 10) onOpenLink(value.trim());
    };
    const submit = () => { if (isSpotifyLink(text)) onOpenLink(text); };

    const askQobuz = async () => {
        const q = results.query;
        setLoadingMore(true);
        try {
            const extra = await searchQobuz(q);
            const online = { ...results.online, ...extra };
            const matches = await matchLibrary(online).catch(() => results.matches);
            if (latest.current === q) setResults((r) => ({ ...r, online, matches }));
        } catch (e) { setError(`${e instanceof Error ? e.message : e}`); }
        finally { setLoadingMore(false); }
    };

    const loadMore = async () => {
        const type = ({ songs: "track", albums: "album", artists: "artist", playlists: "playlist" } as Partial<Record<SearchKind, string>>)[kind];
        if (!type || kind === "all" || kind === "profiles") return;
        const q = results.query;
        setLoadingMore(true);
        try {
            const more = (await SearchSpotifyByType(main.SpotifySearchByTypeRequest.createFrom({ query: q, search_type: type, limit: 50, offset: Math.max(50, results.online[kind].length) }))) || [];
            const known = new Set(results.online[kind].map((r) => r.id));
            const list = [...results.online[kind], ...more.filter((r) => !known.has(r.id))];
            const online = { ...results.online, [kind]: kind === "songs" || kind === "albums" ? relevantTo(q, results.online.artists[0]?.name, excludeCleanVariants(list)) : list };
            const matches = await matchLibrary(online).catch(() => results.matches);
            const exhausted = more.length < 50 || list.length === known.size ? [...results.exhausted, kind] : results.exhausted;
            if (latest.current === q) setResults((r) => ({ ...r, online, matches, exhausted }));
        } catch (e) { setError(`${e instanceof Error ? e.message : e}`); }
        finally { setLoadingMore(false); }
    };

    const { library, online, matches, profiles } = results;
    const shows = (k: SearchKind) => kind === "all" || kind === k;
    const few = <T,>(list: T[], k: keyof typeof FEW): T[] => (kind === "all" ? list.slice(0, FEW[k]) : list);
    const searchingOnline = !!text && !isLink(text) && onlineFor !== text;

    // Under Everything, only artists that were searched for by name.
    const named = (a: { name: string }) => kind === "artists" || namesMatch(a.name, results.query);
    const newArtists = online.artists.filter((a) => !matches.artists[a.id] && named(a));
    const newAlbums = online.albums.filter((a) => { const m = matches.albums[a.id]; return !m || m.have < (a.total_tracks || 0); });
    const newSongs = online.songs.filter((t) => !matches.tracks[t.id]);
    const newQobuzSongs = online.qobuzSongs.filter((t) => !matches.tracks[`qobuz_${t.id}`]);

    // A misspelt name still finds its artist through the online search.
    const bestArtist = online.artists[0] && matches.artists[online.artists[0].id];
    const wanted = library.artists.filter((a) => named(a) || a.name === bestArtist);
    const topArtist = wanted[0];
    const ownArtists = kind === "artists" ? library.artists : wanted.slice(1, 1 + FEW.artists);
    const ownAlbums = few(library.albums, "albums");
    const ownSongs = few(library.songs, "songs").slice(0, kind === "all" ? 5 : undefined);
    const hasOwn = (shows("artists") && (topArtist !== undefined || ownArtists.length > 0)) || (shows("albums") && ownAlbums.length > 0) || (shows("songs") && ownSongs.length > 0);
    const hasNew = (shows("artists") && newArtists.length + online.qobuzArtists.length > 0) || (shows("albums") && newAlbums.length > 0)
        || (shows("songs") && newSongs.length + newQobuzSongs.length > 0);
    const hasLists = (shows("playlists") && online.playlists.length > 0) || (shows("profiles") && profiles.length > 0);
    const askedQobuz = online.qobuzSongs.length + online.qobuzArtists.length > 0;
    const canLoadMore = !searchingOnline && !results.exhausted.includes(kind)
        && (kind === "songs" || kind === "albums" || kind === "artists" || kind === "playlists") && online[kind].length > 0;

    const playSong = (t: backend.LibraryTrack) => {
        if (playing?.id === t.id) { toggle(); return; }
        playQueue(ownSongs.map(toPlayerTrack), Math.max(0, ownSongs.indexOf(t)));
    };
    const openProfile = (p: backend.SpotifyProfile) => {
        setProfile({ of: p, playlists: null });
        const show = (playlists: backend.ProfilePlaylist[]) => setProfile((v) => (v?.of.id === p.id ? { of: p, playlists } : v));
        GetUserPlaylists(p.id).then((l) => show(l || [])).catch(() => show([]));
    };

    return (
        <div className="space-y-6" onClickCapture={(e) => { if (results.query && (e.target as HTMLElement).closest("section button")) rememberSearch(results.query); }}>
            <div>
                <div className="relative max-w-2xl">
                    <Search className="pointer-events-none absolute left-4 top-1/2 z-10 h-4 w-4 -translate-y-1/2 text-muted-foreground" />
                    <InputWithContext id="search" autoFocus aria-label="Search your library and online" placeholder={PLACEHOLDER[kind] || "Search your library and online, or paste a Spotify link"}
                        value={query} onChange={(e) => change(e.target.value)} onKeyDown={(e) => { if (e.key === "Enter") submit(); }}
                        className="h-12 rounded-xl bg-card pl-11 pr-11 text-base" />
                    {query && (
                        <button type="button" aria-label="Clear search" onClick={() => change("")}
                            className="absolute right-3 top-1/2 -translate-y-1/2 p-1 text-muted-foreground hover:text-foreground cursor-pointer">
                            <X className="h-4 w-4" />
                        </button>
                    )}
                </div>
                {badLink && <p className="mt-2 text-sm text-muted-foreground">Only Spotify links open here. Search for the name instead.</p>}
            </div>

            {!isLink(text) && (
                <div className="flex flex-wrap gap-2" role="group" aria-label="Show">
                    {KINDS.map((k) => (
                        <Button key={k.key} size="sm" className="rounded-full" variant={kind === k.key ? "default" : "secondary"} aria-pressed={kind === k.key}
                            onClick={() => { setKind(k.key); setProfile(null); }}>
                            {k.label}
                        </Button>
                    ))}
                </div>
            )}

            {!text && recent.length > 0 && (
                <div>
                    <h2 className="mb-3 text-sm font-medium text-muted-foreground">Recent searches</h2>
                    <div className="flex flex-wrap gap-2">
                        {recent.map((q) => <Button key={q} variant="secondary" className="rounded-full" onClick={() => change(q)}>{q}</Button>)}
                    </div>
                </div>
            )}

            {text && !isLink(text) && !profile && hasOwn && (
                <Section title="In your library">
                    {kind === "all" && (topArtist || ownSongs.length > 0) && (
                        <div className={topArtist && ownSongs.length > 0 ? "grid grid-cols-1 gap-5 lg:grid-cols-[minmax(0,2fr)_minmax(0,3fr)]" : ""}>
                            {topArtist && (
                                <button type="button" onClick={() => openLibraryArtist(topArtist.name, "main")}
                                    className="flex w-full flex-col justify-between gap-6 rounded-xl bg-card p-6 text-left transition hover:bg-accent cursor-pointer">
                                    <div className="h-28 w-28"><ArtistCover name={topArtist.name} fallback={topArtist.coverPath} circle /></div>
                                    <div className="min-w-0">
                                        <div className="truncate text-3xl font-bold">{topArtist.name}</div>
                                        <div className="mt-1 text-sm text-muted-foreground">Artist · {plural(topArtist.trackCount, "song")}</div>
                                    </div>
                                </button>
                            )}
                            {ownSongs.length > 0 && <div>{ownSongs.map(ownSongRow)}</div>}
                        </div>
                    )}
                    {kind === "songs" && <div>{ownSongs.map(ownSongRow)}</div>}
                    {shows("artists") && ownArtists.length > 0 && (
                        <div className="grid gap-4" style={{ gridTemplateColumns: GRID }}>
                            {ownArtists.map((a) => (
                                <ReleaseCard key={a.name} cover={<ArtistCover name={a.name} fallback={a.coverPath} circle />} title={a.name}
                                    sub={plural(a.trackCount, "song")} onOpen={() => openLibraryArtist(a.name, "main")} />
                            ))}
                        </div>
                    )}
                    {shows("albums") && ownAlbums.length > 0 && (
                        <div className="grid gap-4" style={{ gridTemplateColumns: GRID }}>
                            {ownAlbums.map((a) => (
                                <ReleaseCard key={a.id} cover={<Cover path={a.coverPath} />} title={a.title}
                                    sub={[a.albumArtist, a.year || ""].filter(Boolean).join(" · ")}
                                    footer={a.codec ? <QualityStamp codec={a.codec} sampleRate={a.sampleRate} bitrate={a.bitrate} /> : undefined}
                                    onOpen={() => openLibraryAlbum(a, "main")} />
                            ))}
                        </div>
                    )}
                </Section>
            )}

            {searchingOnline && (
                <div className="flex items-center gap-2 text-sm text-muted-foreground" role="status"><Spinner className="h-4 w-4" /> Searching online…</div>
            )}
            {error && !searchingOnline && <p className="text-sm text-muted-foreground" role="alert">Online search isn't working right now: {error}</p>}

            {text && !isLink(text) && !profile && hasNew && (
                <Section title="Not in your library" note={kind === "artists" ? undefined : "Get adds it to your library"}>
                    {shows("artists") && newArtists.length + online.qobuzArtists.length > 0 && (
                        <div className="grid gap-4" style={{ gridTemplateColumns: GRID }}>
                            {few(newArtists, "artists").map((a) => (
                                <ReleaseCard key={a.id} cover={<OnlineCover url={a.images} circle />} title={a.name} sub="Artist"
                                    onOpen={() => void openOnlineArtist({ id: a.id, name: a.name, url: a.external_urls }, "main")} />
                            ))}
                            {few(online.qobuzArtists, "artists").map((a) => (
                                <ReleaseCard key={`qobuz-${a.id}`} cover={<OnlineCover url={a.image} circle />} title={a.name}
                                    sub={`${plural(a.albumsCount, "release")} on Qobuz`} onOpen={() => onBrowseQobuzArtist(a.name)} />
                            ))}
                        </div>
                    )}
                    {shows("albums") && newAlbums.length > 0 && (
                        <div className="grid gap-4" style={{ gridTemplateColumns: GRID }}>
                            {few(newAlbums, "albums").map((a) => {
                                const have = matches.albums[a.id]?.have || 0;
                                return (
                                    <ReleaseCard key={a.id} dim={!have} cover={<OnlineCover url={a.images} />} title={a.name}
                                        sub={[a.artists, year(a.release_date)].filter(Boolean).join(" · ")}
                                        footer={<GetButton name={a.name} label={have ? `Get ${(a.total_tracks || 0) - have} more` : "Get"} state={stateOf(a.id)}
                                            onGet={() => void getRelease({ id: a.id, name: a.name, url: a.external_urls })} />}
                                        onOpen={() => openOnlineItem(a.external_urls)} />
                                );
                            })}
                        </div>
                    )}
                    {shows("songs") && newSongs.length + newQobuzSongs.length > 0 && (
                        <div>
                            {few(newSongs, "songs").map((t) => (
                                <SongRow key={t.id} cover={<OnlineCover url={t.images} />} title={t.name} badge={<QualityBadge spotifyId={t.id} />}
                                    sub={[t.artists, t.album_name, fmtDuration(t.duration_ms || 0)].filter(Boolean).join(" · ")}
                                    onOpen={() => openOnlineItem(t.external_urls)}
                                    right={<GetButton compact name={t.name} state={stateOf(t.id)}
                                        onGet={() => void getTrack(t.id, t.name, t.artists, t.album_name, t.id, undefined, t.duration_ms)} />} />
                            ))}
                            {few(newQobuzSongs, "songs").map((t) => {
                                const id = `qobuz_${t.id}`;
                                const get = () => void getTrack(id, t.title, t.artist, t.album, undefined, undefined, t.durationMs, undefined, t.albumArtist, t.releaseDate, t.coverLarge, t.trackNumber, t.discNumber, t.totalTracks, t.totalDiscs, t.copyright, t.publisher);
                                return (
                                    <SongRow key={id} cover={<OnlineCover url={t.cover} />} title={t.title}
                                        sub={[t.artist, t.album, fmtDuration(t.durationMs), "Qobuz"].filter(Boolean).join(" · ")}
                                        onOpen={get} right={<GetButton compact name={t.title} state={stateOf(id)} onGet={get} />} />
                                );
                            })}
                        </div>
                    )}
                </Section>
            )}

            {text && !isLink(text) && !profile && shows("playlists") && online.playlists.length > 0 && (
                <Section title="Playlists">
                    <div className="grid gap-4" style={{ gridTemplateColumns: GRID }}>
                        {few(online.playlists, "playlists").map((p) => (
                            <ReleaseCard key={p.id} cover={<OnlineCover url={p.images} />} title={p.name} sub={p.owner ? `By ${p.owner}` : "Playlist"}
                                onOpen={() => openSpotifyPlaylistView(p.external_urls)} />
                        ))}
                    </div>
                </Section>
            )}
            {text && !isLink(text) && !profile && shows("profiles") && profiles.length > 0 && (
                <Section title="Profiles">
                    <div className="grid gap-4" style={{ gridTemplateColumns: GRID }}>
                        {few(profiles, "profiles").map((p) => (
                            <ReleaseCard key={p.id} cover={<OnlineCover url={p.image} circle />} title={p.name} sub="Spotify profile" onOpen={() => openProfile(p)} />
                        ))}
                    </div>
                </Section>
            )}
            {profile && (
                <div className="space-y-4">
                    <BackBar label="Back to results" onBack={() => setProfile(null)} />
                    <Section title={profile.of.name} note={profile.playlists ? plural(profile.playlists.length, "public playlist") : undefined}>
                        {!profile.playlists && <Spinner />}
                        <div className="grid gap-4" style={{ gridTemplateColumns: GRID }}>
                            {(profile.playlists || []).map((p) => (
                                <ReleaseCard key={p.id} cover={<OnlineCover url={p.image} />} title={p.name}
                                    sub={p.followers > 0 ? plural(p.followers, "follower") : "Playlist"} onOpen={() => openSpotifyPlaylistView(p.url)} />
                            ))}
                        </div>
                    </Section>
                </div>
            )}

            {text && !isLink(text) && !profile && !searchingOnline && (
                <div className="space-y-3">
                    {!hasOwn && !hasNew && !hasLists && !error && <p className="text-muted-foreground">Nothing found for “{results.query}”.</p>}
                    {canLoadMore && <Button variant="outline" disabled={loadingMore} onClick={() => void loadMore()}>{loadingMore && <Spinner />} Show more</Button>}
                    {!askedQobuz && (kind === "all" || kind === "songs" || kind === "artists") && (
                        <p className="text-sm text-muted-foreground">
                            Not what you're after?{" "}
                            <button type="button" className="text-foreground underline underline-offset-4 cursor-pointer disabled:opacity-50" disabled={loadingMore} onClick={() => void askQobuz()}>Search Qobuz as well</button>
                        </p>
                    )}
                </div>
            )}
        </div>
    );

    function ownSongRow(t: backend.LibraryTrack) {
        const isPlaying = playing?.id === t.id && player.playing;
        return (
            <SongRow key={t.id} cover={<Cover path={t.path} size={96} />} title={t.title} sub={[t.artist, t.album].filter(Boolean).join(" · ")}
                onOpen={() => playSong(t)}
                right={(
                    <Button size="icon" variant="secondary" className="h-10 w-10 shrink-0 rounded-full" aria-label={`${isPlaying ? "Pause" : "Play"} ${t.title}`} onClick={() => playSong(t)}>
                        {isPlaying ? <Pause className="h-4 w-4 fill-current" /> : <Play className="h-4 w-4 fill-current" />}
                    </Button>
                )} />
        );
    }
}
