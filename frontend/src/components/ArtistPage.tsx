import { useCallback, useEffect, useMemo, useState, type ReactNode } from "react";
import { Disc3, Download, Link2, ListEnd, ListMusic, Pencil, Play } from "lucide-react";
import { Button } from "@/components/ui/button";
import { Spinner } from "@/components/ui/spinner";
import { ContextMenu, ContextMenuTrigger, ContextMenuContent, ContextMenuItem } from "@/components/ui/context-menu";
import { AlbumCard } from "@/components/AlbumGrid";
import { ArtistCover, OnlineCover, QualityStamp } from "@/components/LibraryArt";
import { FixTrackMatchDialog } from "@/components/FixTrackMatchDialog";
import { GetButton } from "@/components/GetButton";
import { MissingSongsDialog } from "@/components/MissingSongsDialog";
import { ReleaseCard } from "@/components/ReleaseCard";
import {
    EnrichLibraryArtist, FindLibraryAlbum, GetArtistBanner, GetArtistCatalog, GetArtistMeta, GetArtistSpotifyPlaylists,
    GetArtistTopTracks, GetLibraryTracks, GetLibraryTracksByIDs,
} from "../../wailsjs/go/main/App";
import { EventsOn } from "../../wailsjs/runtime/runtime";
import { backend } from "../../wailsjs/go/models";
import { useGetMusic } from "@/hooks/useGetMusic";
import { fetchSpotifyMetadata } from "@/lib/api";
import { enrichAttempted } from "@/lib/art";
import { openOnlineItem, openSpotifyPlaylistView } from "@/lib/page-links";
import { addToQueue, playQueue, toPlayerTrack } from "@/lib/player";
import { isSpareEdition, mergeReleases, onlineTypeLabel, releaseSections, type ReleaseItem } from "@/lib/releases";
import { toastWithSound as toast } from "@/lib/toast-with-sound";
import { plural } from "@/lib/utils";

type Album = backend.LibraryAlbum;

const GRID = "repeat(auto-fill,minmax(min(160px,45%),1fr))";

// One kind of release under its own heading. A short one starts with the first
// few and offers the rest: some artists have a hundred singles.
const SHORT_COUNT = 12;
function ReleaseSection({ title, cards, short }: { title: string; cards: ReactNode[]; short: boolean }) {
    const [all, setAll] = useState(false);
    if (cards.length === 0) return null;
    const cut = short && !all && cards.length > SHORT_COUNT;
    return (
        <section className="mb-7" aria-label={title}>
            <h3 className="mb-3 text-lg font-bold">{title} <span className="text-sm font-normal text-muted-foreground">{cards.length.toLocaleString()}</span></h3>
            <div className="grid gap-4" style={{ gridTemplateColumns: GRID }}>{cut ? cards.slice(0, SHORT_COUNT) : cards}</div>
            {cut && <Button size="sm" variant="secondary" className="mt-3 rounded-full" onClick={() => setAll(true)}>Show all {cards.length.toLocaleString()}</Button>}
        </section>
    );
}

// Bio with a character cap and Show more/Show less. When expanded inside the
// fixed-height banner it scrolls instead of overflowing.
function BioText({ text, limit, className, buttonClass, scrollWhenExpanded }: {
    text: string; limit: number; className: string; buttonClass: string; scrollWhenExpanded?: boolean;
}) {
    const [expanded, setExpanded] = useState(false);
    // New text starts collapsed (reset during render).
    const [shownText, setShownText] = useState(text);
    if (shownText !== text) { setShownText(text); setExpanded(false); }
    if (!text) return null;
    const needsClamp = text.length > limit;
    const shown = !needsClamp || expanded ? text : text.slice(0, limit).trimEnd() + "…";
    return (
        <p className={`${className} ${expanded && scrollWhenExpanded ? "max-h-24 overflow-y-auto pr-2" : ""}`}>
            {shown}
            {needsClamp && (
                <button type="button" onClick={(e) => { e.stopPropagation(); setExpanded((v) => !v); }}
                    className={`ml-1.5 font-semibold hover:underline cursor-pointer ${buttonClass}`}>
                    {expanded ? "Show less" : "Show more"}
                </button>
            )}
        </p>
    );
}

type Show = "all" | "own" | "missing";
type CatalogState = { name: string; data: backend.ArtistCatalog | null; error: string };

// An artist's page, whether or not any of their music is in the library: what
// is owned and what isn't sit in one list, newest first.
export function ArtistPage({ releases, name, bust, onOpenAlbum, onAllSongs, onArtist, onEdit, onEditArtist, onFixMatch, onArtChanged, selectedKeys, onToggle }: {
    releases: backend.ArtistReleases; name: string; bust: number;
    onOpenAlbum: (a: Album) => void; onAllSongs: () => void; onArtist: (name: string) => void; onEdit: (a: Album) => void; onEditArtist: () => void;
    onFixMatch: () => void;
    onArtChanged: () => void;
    selectedKeys: Set<string>; onToggle: (key: string) => void;
}) {
    const [banner, setBanner] = useState("");
    const [bannerRatio, setBannerRatio] = useState<number | null>(null);
    const [bio, setBio] = useState("");
    const [topTracks, setTopTracks] = useState<backend.ArtistTopTrack[]>([]);
    // Tagged with their artist: a new artist clears them during render, and an
    // answer for any other artist is never shown.
    const [artistPlaylists, setArtistPlaylists] = useState<{ name: string; playlists: backend.ProfilePlaylist[] }>({ name, playlists: [] });
    if (artistPlaylists.name !== name) setArtistPlaylists({ name, playlists: [] });
    const spotifyPlaylists = artistPlaylists.name === name ? artistPlaylists.playlists : [];
    const [catalog, setCatalog] = useState<CatalogState>({ name, data: null, error: "" });
    if (catalog.name !== name) setCatalog({ name, data: null, error: "" });
    // What was picked for this artist; until then, what is owned.
    const [picked, setPicked] = useState<{ name: string; show: Show } | null>(null);
    const show: Show = picked?.name === name ? picked.show : releases.own?.length ? "own" : "all";
    const [allPopular, setAllPopular] = useState(false);
    // Which missing songs are being picked: every release's, or one's.
    const [asking, setAsking] = useState<string | null>(null);
    const [enriching, setEnriching] = useState(false);
    const { stateOf, getRelease, getReleases, getTrack } = useGetMusic();
    const downloadPopular = (t: backend.ArtistTopTrack) => {
        // t.artist carries the FULL credited artists ("Lana Del Rey, Bleachers")
        // — the page artist may only be featured on the track.
        void getTrack(t.spotifyId, t.title, t.artist || name, t.album, t.spotifyId);
    };
    const [fixTrack, setFixTrack] = useState<backend.ArtistTopTrack | null>(null);
    const reloadTopTracks = () => GetArtistTopTracks(name).then((t) => setTopTracks(t || [])).catch(() => { });

    // The saved release list answers at once; an old one is refreshed behind it.
    const loadCatalog = useCallback(async () => {
        const settle = (data: backend.ArtistCatalog | null, error = "") => setCatalog((c) => (c.name === name ? { name, data: data ?? c.data, error } : c));
        try {
            const data = await GetArtistCatalog(name, false);
            settle(data);
            if (data.stale) GetArtistCatalog(name, true).then((d) => settle(d)).catch(() => { /* the saved list stands */ });
        } catch (e) { settle(null, `${e instanceof Error ? e.message : e}`); }
    }, [name]);
    useEffect(() => { void loadCatalog(); }, [loadCatalog, bust]);
    useEffect(() => EventsOn("artist:catalog", (e: { name: string; catalog: backend.ArtistCatalog }) => {
        if (e?.name === name) setCatalog((c) => (c.name === name && !c.data ? { name, data: e.catalog, error: "" } : c));
    }), [name]);

    // Prefer the library album; fall back to fetching it on the Search page.
    const goToPopularAlbum = async (t: backend.ArtistTopTrack) => {
        if (t.album) {
            const alb = await FindLibraryAlbum(t.album, name).catch(() => null);
            if (alb) { onOpenAlbum(alb); return; }
        }
        if (t.spotifyId) {
            try {
                const meta = await fetchSpotifyMetadata(`https://open.spotify.com/track/${t.spotifyId}`, false, 0, 10);
                const albumId = ("track" in meta && meta.track) ? meta.track.album_id : "";
                if (albumId) {
                    openOnlineItem(`https://open.spotify.com/album/${albumId}`);
                    return;
                }
            }
            catch { /* fall through */ }
        }
        toast.info("Couldn't find this track's album");
    };
    // Downloads auto-import — refresh the Popular badges as tracks land
    // (debounced: one refresh per burst, not one per file).
    useEffect(() => {
        let timer: ReturnType<typeof setTimeout> | null = null;
        const off = EventsOn("library:changed", () => {
            if (timer) clearTimeout(timer);
            timer = setTimeout(() => {
                timer = null;
                GetArtistTopTracks(name).then((t) => setTopTracks(t || [])).catch(() => { });
                void loadCatalog();
            }, 2500);
        });
        return () => { off(); if (timer) clearTimeout(timer); };
    }, [name, loadCatalog]);
    useEffect(() => {
        let alive = true;
        GetArtistSpotifyPlaylists(name).then((p) => { if (alive) setArtistPlaylists({ name, playlists: p || [] }); }).catch(() => { });
        return () => { alive = false; };
    }, [name]);
    useEffect(() => {
        let alive = true;
        GetArtistBanner(name).then((u) => { if (alive) setBanner(u || ""); }).catch(() => { });
        GetArtistMeta(name).then((m) => { if (alive) setBio(m.bio || ""); }).catch(() => { });
        GetArtistTopTracks(name).then((t) => { if (alive) setTopTracks(t || []); }).catch(() => { });
        return () => { alive = false; };
    }, [name, bust]);
    // Play the artist's in-library popular tracks, in displayed rank order,
    // starting from the clicked one — the queue mirrors the Popular list.
    const playPopular = async (rank: number) => {
        const inLib = topTracks.filter((t) => t.inLibrary && t.libraryTrackId);
        if (inLib.length === 0) return;
        try {
            const tracks = await GetLibraryTracksByIDs(inLib.map((t) => t.libraryTrackId!));
            if (tracks.length === 0) return;
            const idx = inLib.findIndex((t) => t.rank === rank);
            playQueue(tracks.map(toPlayerTrack), Math.max(0, idx));
        } catch (e) { toast.error(`${e}`); }
    };
    const queuePopular = async (t: backend.ArtistTopTrack) => {
        if (!t.libraryTrackId) return;
        try {
            const tracks = await GetLibraryTracksByIDs([t.libraryTrackId]);
            if (tracks.length) { addToQueue(tracks.map(toPlayerTrack)); toast.success("Added to queue"); }
        } catch (e) { toast.error(`${e}`); }
    };
    // Plex-style on-demand enrichment: first time an artist page opens with no
    // Spotify data yet, pull photo/banner/bio/top-tracks in the background.
    useEffect(() => {
        let alive = true;
        (async () => {
            if (enrichAttempted.has(name)) return;
            enrichAttempted.add(name);
            try {
                const existing = await GetArtistTopTracks(name);
                if (!alive || (existing || []).length > 0) return;
                setEnriching(true);
                const r = await EnrichLibraryArtist(name);
                if (!alive) return;
                if (r.photo || r.banner || r.bio || r.topTracks > 0) {
                    onArtChanged();
                    const t = await GetArtistTopTracks(name);
                    if (alive) setTopTracks(t || []);
                }
            } catch { /* offline or not on Spotify — fine */ }
            finally { if (alive) setEnriching(false); }
        })();
        return () => { alive = false; };
    }, [name]); // eslint-disable-line react-hooks/exhaustive-deps
    const own = useMemo(() => releases.own || [], [releases]);
    const lists = useMemo(() => mergeReleases(own, catalog.data?.releases || []), [own, catalog.data]);
    const settled = !!catalog.data && !catalog.data.partial;
    const checking = !catalog.error && !settled;
    const songCount = own.reduce((n, a) => n + a.trackCount, 0);
    const toGet = lists.missing.filter((r) => stateOf(r.id) === "idle");
    const releaseTotal = own.length + lists.main.filter((r) => r.kind === "online").length;
    const sections = useMemo(() => releaseSections(lists, show), [lists, show]);
    const cover = own[0]?.coverPath || releases.appearsOn?.[0]?.coverPath || "";
    const appearsOn = releases.appearsOn || [];

    const playArtist = async () => {
        try {
            const all = (await GetLibraryTracks(backend.LibraryQuery.createFrom({ search: "", filters: { artist: name }, sort: "title", desc: false, limit: 2000, offset: 0 }))) || [];
            const rank = new Map(topTracks.filter((t) => t.libraryTrackId).map((t) => [t.libraryTrackId!, t.rank]));
            all.sort((a, b) => (rank.get(a.id) ?? 999) - (rank.get(b.id) ?? 999));
            if (all.length) playQueue(all.map(toPlayerTrack));
        } catch (e) { toast.error(`${e}`); }
    };

    const summary = own.length === 0
        ? (settled ? `${plural(lists.main.length, "release")}, none in your library yet` : "Not in your library yet")
        : settled ? `You have ${own.length} of ${plural(releaseTotal, "release")}, ${plural(songCount, "song")}` : `${plural(own.length, "release")}, ${plural(songCount, "song")} in your library`;
    const actions = (onPicture: boolean) => {
        const link = `text-sm inline-flex items-center gap-1 cursor-pointer ${onPicture ? "text-white/80 hover:text-white" : "text-muted-foreground hover:text-foreground"}`;
        return (
            <div className="mt-3 flex flex-wrap items-center gap-x-4 gap-y-2">
                {own.length > 0 && <Button onClick={() => void playArtist()}><Play className="h-4 w-4 fill-current" /> Play</Button>}
                {settled && toGet.length > 0 && (
                    <Button variant={own.length > 0 ? "secondary" : "default"} onClick={() => setAsking("all")}>
                        <Download className="h-4 w-4" /> Get {toGet.length.toLocaleString()} missing
                    </Button>
                )}
                {own.length > 0 && <button type="button" onClick={onAllSongs} className={link}><ListMusic className="h-3.5 w-3.5" /> All songs</button>}
                {own.length > 0 && <button type="button" onClick={onEditArtist} className={link}><Pencil className="h-3.5 w-3.5" /> Edit</button>}
                <button type="button" onClick={onFixMatch} className={link}><Link2 className="h-3.5 w-3.5" /> Fix match</button>
                {catalog.data?.spotifyId && (
                    <button type="button" className={link} title="Every song, the picture gallery and the Qobuz catalogue"
                        onClick={() => openOnlineItem(`https://open.spotify.com/artist/${catalog.data!.spotifyId}`)}>More online</button>
                )}
            </div>
        );
    };
    const getButton = (r: backend.ArtistReleaseCheck) => (
        <GetButton name={r.name} state={stateOf(r.id)} disabled={!settled} onGet={() => {
            // A partly owned release shows what it lacks first.
            if (r.type !== "appears_on" && r.haveTracks > 0) setAsking(r.id);
            else void getRelease(r.type === "appears_on" ? { ...r, only: r.missing?.map((s) => s.id) } : r);
        }}
            label={r.haveTracks > 0 ? `Get ${(r.totalTracks - r.haveTracks).toLocaleString()} more` : "Get"} />
    );
    // A record by someone else is only here for the songs named on its card.
    const newSongs = (r: backend.ArtistReleaseCheck) => (r.missing?.length === 1 ? r.missing[0].name : plural(r.missing?.length || 0, "song"));
    const onlineCard = (r: backend.ArtistReleaseCheck, type = "") => (
        <ReleaseCard key={r.id} dim={r.haveTracks === 0} cover={<OnlineCover url={r.cover} />} title={r.name}
            sub={[r.releaseDate.slice(0, 4), type, r.type === "appears_on" ? newSongs(r) : r.totalTracks > 0 ? plural(r.totalTracks, "song") : ""].filter(Boolean).join(" · ")}
            footer={getButton(r)} onOpen={() => openOnlineItem(r.url)} />
    );
    const albumCard = (a: Album, extra?: ReactNode, sub?: string) => (
        <AlbumCard key={a.id} album={a} onOpen={onOpenAlbum} onArtist={onArtist} onEdit={onEdit} selectedKeys={selectedKeys} onToggle={onToggle} sub={sub} extra={extra} />
    );
    const releaseCard = (r: ReleaseItem) => (r.kind === "online" ? onlineCard(r.online)
        : albumCard(r.album, r.online && !r.online.inLibrary && !r.online.extra ? getButton(r.online) : undefined,
            [r.album.year || "", plural(r.album.trackCount, "song")].filter(Boolean).join(" · ")));
    const guestCards = [...(show === "missing" ? [] : appearsOn.map((a) => albumCard(a))), ...(settled && show !== "own" ? lists.appearsOn.map((r) => onlineCard(r)) : [])];
    const spare = settled && show !== "own" ? lists.other.filter(isSpareEdition) : [];

    return (
        <div>
            {/* Wide windows: hero on the left, Popular fills the empty right
                side; below 1600px everything stacks back vertically. */}
            <div className="flex flex-col min-[1600px]:flex-row min-[1600px]:items-start min-[1600px]:gap-10">
            <div className="min-w-0 min-[1600px]:w-full min-[1600px]:max-w-[1080px] min-[1600px]:shrink-0">
            {banner ? (
                // Sized to the image's own aspect ratio (capped) so the full
                // banner picture is visible instead of a fixed-height crop.
                <div className="relative mb-6 flex w-full items-end rounded-xl overflow-clip sm:max-h-[420px] sm:min-h-[260px]"
                    style={{ aspectRatio: bannerRatio ? String(bannerRatio) : "7 / 3" }}>
                    <img src={banner} alt="" className="absolute inset-0 w-full h-full object-cover"
                        onLoad={(e) => {
                            const im = e.currentTarget;
                            if (im.naturalWidth > 0 && im.naturalHeight > 0) setBannerRatio(im.naturalWidth / im.naturalHeight);
                        }} />
                    <div className="absolute inset-0 bg-gradient-to-t from-black/85 via-black/40 to-black/10" />
                    <div className="relative flex w-full items-end gap-4 p-5">
                        <div className="hidden h-24 w-24 shrink-0 rounded-full overflow-hidden ring-2 ring-white/20 sm:block"><ArtistCover name={name} fallback={cover} circle /></div>
                        <div className="min-w-0 flex-1">
                            <h1 className="text-4xl font-bold text-white drop-shadow-lg">{name}</h1>
                            <div className="mt-1 text-sm text-white/85 drop-shadow">{summary}</div>
                            {bio && <BioText text={bio} limit={160} scrollWhenExpanded
                                className="text-sm text-white/85 mt-1.5 max-w-2xl drop-shadow"
                                buttonClass="text-white" />}
                            {actions(true)}
                        </div>
                    </div>
                </div>
            ) : (
                <div className="mb-6">
                    <div className="flex items-center gap-5">
                        <div className="h-28 w-28 shrink-0"><ArtistCover name={name} fallback={cover} circle /></div>
                        <div className="min-w-0">
                            <h1 className="text-4xl font-bold">{name}</h1>
                            <div className="mt-1 text-sm text-muted-foreground">{summary}</div>
                            {actions(false)}
                        </div>
                    </div>
                    {bio && <BioText text={bio} limit={400}
                        className="text-sm text-muted-foreground mt-4 max-w-3xl leading-relaxed whitespace-pre-line"
                        buttonClass="text-primary" />}
                </div>
            )}
            {enriching && (
                <div className="mb-4 flex items-center gap-2 text-xs text-muted-foreground">
                    <Spinner className="h-3.5 w-3.5" /> Fetching artist info from Spotify…
                </div>
            )}
            </div>
            {topTracks.length > 0 && (
                <div className="mb-7 min-w-0 min-[1600px]:flex-1">
                    <div className="text-xl font-bold mb-3">Popular</div>
                    <div className="max-w-2xl min-[1600px]:max-w-none">
                        {(allPopular ? topTracks : topTracks.slice(0, 5)).map((t) => (
                            <ContextMenu key={t.rank}>
                              <ContextMenuTrigger asChild>
                                <div
                                    className={`group flex items-center gap-3 px-3 py-1.5 rounded-md hover:bg-accent/50 ${t.inLibrary ? "cursor-pointer" : ""}`}
                                    onDoubleClick={() => t.inLibrary && playPopular(t.rank)}
                                    onClick={(e) => { if (e.detail === 1 && t.inLibrary && (e.target as Element).closest("[data-pop-play]")) playPopular(t.rank); }}>
                                    <span className={`w-5 text-right text-sm text-muted-foreground tabular-nums ${t.inLibrary ? "group-hover:hidden" : ""}`}>{t.rank}</span>
                                    {t.inLibrary && <span data-pop-play className="w-5 hidden group-hover:flex justify-end cursor-pointer"><Play className="h-3.5 w-3.5 fill-current hover:text-primary" /></span>}
                                    <div className="flex-1 min-w-0">
                                        <div className="flex items-center gap-1.5 min-w-0">
                                            <span className="truncate text-sm">{t.title}</span>
                                            {t.inLibrary && <QualityStamp codec={t.codec} sampleRate={t.sampleRate} bitrate={t.bitrate} className="shrink-0" />}
                                        </div>
                                        <div className="truncate text-xs text-muted-foreground">
                                            {t.artist}{t.album ? ` · ${t.album}` : ""}
                                        </div>
                                    </div>
                                    {!t.inLibrary && t.spotifyId && <GetButton compact name={t.title} state={stateOf(t.spotifyId)} onGet={() => downloadPopular(t)} />}
                                </div>
                              </ContextMenuTrigger>
                              <ContextMenuContent>
                                {t.inLibrary && (
                                    <ContextMenuItem onClick={() => playPopular(t.rank)}>
                                        <Play className="h-4 w-4 mr-2" /> Play
                                    </ContextMenuItem>
                                )}
                                {t.inLibrary && t.libraryTrackId && (
                                    <ContextMenuItem onClick={() => void queuePopular(t)}>
                                        <ListEnd className="h-4 w-4 mr-2" /> Add to queue
                                    </ContextMenuItem>
                                )}
                                {!t.inLibrary && t.spotifyId && (
                                    <ContextMenuItem onClick={() => downloadPopular(t)}>
                                        <Download className="h-4 w-4 mr-2" /> Download
                                    </ContextMenuItem>
                                )}
                                {t.spotifyId && (
                                    <ContextMenuItem onClick={() => setFixTrack(t)}>
                                        <Link2 className="h-4 w-4 mr-2" /> Fix match…
                                    </ContextMenuItem>
                                )}
                                <ContextMenuItem onClick={() => goToPopularAlbum(t)}>
                                    <Disc3 className="h-4 w-4 mr-2" /> Go to album
                                </ContextMenuItem>
                              </ContextMenuContent>
                            </ContextMenu>
                        ))}
                        {topTracks.length > 5 && (
                            <button type="button" className="mt-1 px-3 py-1.5 text-sm text-muted-foreground hover:text-foreground cursor-pointer" onClick={() => setAllPopular((v) => !v)}>
                                {allPopular ? "Show fewer" : `Show all ${topTracks.length}`}
                            </button>
                        )}
                        {fixTrack && (
                            <FixTrackMatchDialog
                                open
                                spotifyId={fixTrack.spotifyId}
                                initialQuery={fixTrack.title}
                                currentTrackId={fixTrack.libraryTrackId ? Number(fixTrack.libraryTrackId) : undefined}
                                onClose={() => setFixTrack(null)}
                                onApplied={reloadTopTracks}
                            />
                        )}
                    </div>
                </div>
            )}
            </div>

            <div className="mb-4 flex flex-wrap items-center gap-x-4 gap-y-2">
                <h2 className="text-xl font-bold">Releases</h2>
                {checking && <span className="flex items-center gap-1.5 text-sm text-muted-foreground" role="status"><Spinner className="h-3.5 w-3.5" /> Checking for releases you don't have…</span>}
                {settled && (
                    <div className="ml-auto flex gap-2" role="group" aria-label="Show">
                        {([["own", "In library"], ["missing", `Missing (${lists.missing.length.toLocaleString()})`], ["all", "Everything"]] as [Show, string][]).map(([key, label]) => (
                            <Button key={key} size="sm" className="rounded-full" variant={show === key ? "default" : "secondary"} aria-pressed={show === key} onClick={() => setPicked({ name, show: key })}>{label}</Button>
                        ))}
                    </div>
                )}
            </div>
            {catalog.error && <p className="mb-4 text-sm text-muted-foreground">Couldn't check for missing releases: {catalog.error}</p>}
            {sections.length === 0 && !checking && (
                <p className="mb-7 text-sm text-muted-foreground">{show === "missing" ? "You have every release." : show === "own" ? "Nothing in your library yet." : "No releases."}</p>
            )}
            {sections.map((s) => <ReleaseSection key={`${name} ${show} ${s.name}`} title={s.name} cards={s.items.map(releaseCard)} short={show !== "own" && s.name !== "Albums"} />)}
            <ReleaseSection key={`${name} ${show} guests`} title="Appears on" cards={guestCards} short={show !== "own"} />
            {spare.length > 0 && (
                <details className="mb-7">
                    <summary className="mb-3 cursor-pointer text-lg font-bold">Other editions <span className="text-sm font-normal text-muted-foreground">{spare.length.toLocaleString()}</span></summary>
                    <div className="grid gap-4" style={{ gridTemplateColumns: GRID }}>{spare.map((r) => onlineCard(r, onlineTypeLabel(r.type)))}</div>
                </details>
            )}
            {spotifyPlaylists.length > 0 && (
                <div className="mb-7">
                    <div className="text-xl font-bold mb-3">On Spotify</div>
                    <div className="flex gap-4 flex-wrap">
                        {spotifyPlaylists.map((p) => (
                            <button key={p.id} type="button" title={`Open ${p.name}`}
                                onClick={() => openSpotifyPlaylistView(p.url)}
                                className="group w-36 text-left rounded-lg p-2.5 bg-card hover:bg-accent transition cursor-pointer">
                                <div className="relative aspect-square mb-2 rounded-md overflow-hidden bg-muted">
                                    {p.image && <img src={p.image} alt="" loading="lazy" className="w-full h-full object-cover" />}
                                    <div className="absolute bottom-1.5 right-1.5 h-9 w-9 rounded-full bg-primary text-primary-foreground shadow-lg flex items-center justify-center opacity-0 group-hover:opacity-100 transition">
                                        <ListMusic className="h-4 w-4" />
                                    </div>
                                </div>
                                <div className="text-sm font-medium truncate">{p.name}</div>
                                <div className="text-[11px] text-muted-foreground truncate">by {p.owner}</div>
                            </button>
                        ))}
                    </div>
                </div>
            )}

            {asking && (
                <MissingSongsDialog artist={name} releases={asking === "all" ? toGet : lists.missing.filter((r) => r.id === asking)}
                    onClose={() => setAsking(null)} onGet={(list) => void getReleases(list)} onFixed={() => void loadCatalog()} />
            )}
        </div>
    );
}
