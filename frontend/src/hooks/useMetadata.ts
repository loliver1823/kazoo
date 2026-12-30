import { useEffect, useRef, useState } from "react";
import { fetchSpotifyMetadata } from "@/lib/api";
import { toastWithSound as toast } from "@/lib/toast-with-sound";
import { logger } from "@/lib/logger";
import { GetQobuzArtistDiscography, SearchSpotifyByType } from "../../wailsjs/go/main/App";
import { EventsOff, EventsOn } from "../../wailsjs/runtime/runtime";
import type { SpotifyMetadataResponse, TrackMetadata } from "@/types/api";
// "metadata-stream" events: first the release/artist header (a metadata
// response whose track list may not have arrived yet), then track batches.
type MetadataStreamEvent = TrackMetadata[] | (SpotifyMetadataResponse & { track_list?: TrackMetadata[] }) | null;
export function useMetadata() {
    const [loading, setLoading] = useState(false);
    const [metadata, setMetadata] = useState<SpotifyMetadataResponse | null>(null);
    // URL of the most recent playlist fetch — lets the playlist page offer
    // "Sync to Library" without threading the URL through every component.
    const [lastPlaylistUrl, setLastPlaylistUrl] = useState("");
    const [showVpnAdviceDialog, setShowVpnAdviceDialog] = useState(false);
    const [fetchFailureReason, setFetchFailureReason] = useState("");
    // Back stack: drilling Track → Album → Artist pushes each view so Back
    // returns to the previous one instead of dumping to home.
    const metadataRef = useRef<SpotifyMetadataResponse | null>(null);
    // Leaving for the search page abandons a fetch that's still running.
    const requestSeq = useRef(0);
    // Every fetch streams its songs to all listeners, including ones that only
    // fill the queue; they are shown only while this hook is opening something.
    const showStream = useRef(false);
    const viewStack = useRef<SpotifyMetadataResponse[]>([]);
    useEffect(() => {
        metadataRef.current = metadata;
    }, [metadata]);
    const pushView = (view: SpotifyMetadataResponse | null) => {
        if (!view) return;
        viewStack.current.push(view);
        if (viewStack.current.length > 20) viewStack.current.shift();
    };
    const showFetchFailureAdvice = (errorMsg: string) => {
        setFetchFailureReason(errorMsg);
        setShowVpnAdviceDialog(true);
    };
    const resolveArtistUrlBySearch = async (artistName: string): Promise<string | null> => {
        const query = artistName.trim();
        if (!query) {
            return null;
        }
        const results = await SearchSpotifyByType({
            query,
            search_type: "artist",
            limit: 1,
            offset: 0,
        });
        return results[0]?.external_urls || null;
    };
    useEffect(() => {
        const handler = (data: MetadataStreamEvent) => {
            if (!data || !showStream.current) {
                return;
            }
            setMetadata(prev => {
                if (Array.isArray(data)) {
                    if (!prev || !("track_list" in prev)) {
                        return prev;
                    }
                    return {
                        ...prev,
                        track_list: [...prev.track_list, ...data]
                    };
                }
                if (prev && "track_list" in prev && prev.track_list.length > 0) {
                    return prev;
                }
                const baseInfo = data;
                if (!("track_list" in baseInfo)) {
                    baseInfo.track_list = [];
                }
                return baseInfo;
            });
        };
        EventsOn("metadata-stream", handler);
        return () => EventsOff("metadata-stream");
    }, []);
    const getUrlType = (url: string): string => {
        if (url.includes("/track/"))
            return "track";
        if (url.includes("/album/"))
            return "album";
        if (url.includes("/playlist/"))
            return "playlist";
        if (url.includes("/artist/"))
            return "artist";
        return "unknown";
    };
    const fetchMetadataDirectly = async (url: string): Promise<boolean> => {
        const urlType = getUrlType(url);
        logger.info(`fetching ${urlType} metadata...`);
        logger.debug(`url: ${url}`);
        const previousView = metadataRef.current;
        const request = ++requestSeq.current;
        setLoading(true);
        showStream.current = true;
        // Metadata must be nulled here: streamed track chunks append to whatever
        // view is current, so the old view can't stay up during a streaming fetch.
        setMetadata(null);
        try {
            const startTime = Date.now();
            const timeout = urlType === "artist" ? 60 : 300;
            const data = await fetchSpotifyMetadata(url, true, 1.0, timeout);
            if (request !== requestSeq.current) return true;
            const elapsed = ((Date.now() - startTime) / 1000).toFixed(2);
            if ("playlist_info" in data) {
                const playlistInfo = data.playlist_info;
                if (!playlistInfo.owner.name && playlistInfo.tracks.total === 0 && data.track_list.length === 0) {
                    logger.warning("playlist appears to be empty or private");
                    toast.error("Playlist not found or may be private");
                    setMetadata(previousView);
                    return false;
                }
            }
            else if ("album_info" in data) {
                const albumInfo = data.album_info;
                if (!albumInfo.name && albumInfo.total_tracks === 0 && data.track_list.length === 0) {
                    logger.warning("album appears to be empty or not found");
                    toast.error("Album not found or may be private");
                    setMetadata(previousView);
                    return false;
                }
            }
            pushView(previousView);
            setMetadata(data);
            if ("playlist_info" in data) setLastPlaylistUrl(url);
            if ("track" in data) {
                logger.success(`fetched track: ${data.track.name} - ${data.track.artists}`);
                logger.debug(`duration: ${data.track.duration_ms}ms`);
            }
            else if ("album_info" in data) {
                logger.success(`fetched album: ${data.album_info.name}`);
                logger.debug(`${data.track_list.length} tracks, released: ${data.album_info.release_date}`);
            }
            else if ("playlist_info" in data) {
                logger.success(`fetched playlist: ${data.track_list.length} tracks`);
                logger.debug(`by ${data.playlist_info.owner.display_name || data.playlist_info.owner.name}`);
            }
            else if ("artist_info" in data) {
                logger.success(`fetched artist: ${data.artist_info.name}`);
                logger.debug(`${data.album_list.length} albums, ${data.track_list.length} tracks`);
            }
            logger.info(`fetch completed in ${elapsed}s`);
            return true;
        }
        catch (err) {
            if (request !== requestSeq.current) return true;
            const errorMsg = err instanceof Error ? err.message : "Failed to fetch metadata";
            logger.error(`fetch failed: ${errorMsg}`);
            toast.error(errorMsg);
            showFetchFailureAdvice(errorMsg);
            setMetadata(previousView);
            return false;
        }
        finally {
            if (request === requestSeq.current) {
                showStream.current = false;
                setLoading(false);
            }
        }
    };
    // Fallback catalog: assemble the artist's discography from Qobuz when
    // Spotify's listing is missing or sparse (artists who pulled their music).
    const fetchQobuzArtist = async (artistName: string) => {
        const previousView = metadataRef.current;
        const request = ++requestSeq.current;
        setLoading(true);
        setMetadata(null);
        logger.info(`fetching ${artistName} discography from Qobuz...`);
        try {
            const jsonString = await GetQobuzArtistDiscography(artistName);
            if (request !== requestSeq.current) return;
            const data = JSON.parse(jsonString);
            // Switching catalog source shouldn't lose the artist's identity —
            // keep the richer Spotify profile (bio, banner, gallery, stats)
            // and only swap the discography underneath it.
            const prev = previousView;
            if (prev && "artist_info" in prev && prev.artist_info) {
                const p = prev.artist_info;
                data.artist_info = {
                    ...data.artist_info,
                    name: p.name || data.artist_info.name,
                    images: p.images || data.artist_info.images,
                    header: p.header,
                    gallery: p.gallery,
                    biography: p.biography,
                    followers: p.followers || 0,
                    verified: p.verified,
                    listeners: p.listeners,
                    rank: p.rank,
                    genres: (p.genres && p.genres.length) ? p.genres : data.artist_info.genres,
                };
            }
            pushView(previousView);
            setMetadata(data);
            logger.success(`Qobuz discography: ${data.album_list?.length || 0} releases, ${data.track_list?.length || 0} tracks`);
            toast.success(`Loaded ${data.album_list?.length || 0} releases from Qobuz`);
        }
        catch (err) {
            if (request !== requestSeq.current) return;
            const msg = err instanceof Error ? err.message : `${err}`;
            logger.error(`Qobuz discography failed: ${msg}`);
            toast.error(msg);
            setMetadata(previousView);
        }
        finally {
            if (request === requestSeq.current) setLoading(false);
        }
    };
    const handleFetchMetadata = async (url: string) => {
        if (!url.trim()) {
            logger.warning("empty url provided");
            toast.error("Please enter a Spotify URL");
            return false;
        }
        let urlToFetch = url.trim();
        if (urlToFetch.includes("/artist/") && !urlToFetch.includes("/discography")) {
            urlToFetch = urlToFetch.replace(/\/$/, "") + "/discography/all";
            logger.debug("converted to discography url");
        }
        return fetchMetadataDirectly(urlToFetch);
    };
    const handleAlbumClick = async (album: {
        id: string;
        name: string;
        external_urls: string;
    }) => {
        // Qobuz-sourced albums: every track is already in the artist payload —
        // synthesize the album view locally instead of fetching Spotify.
        if (album.id?.startsWith("qobuz_album_")) {
            const cur = metadataRef.current;
            if (cur && "track_list" in cur) {
                const tracks = (cur.track_list || []).filter((t) => t.album_id === album.id);
                if (tracks.length > 0) {
                    const first = tracks[0];
                    pushView(metadataRef.current);
                    setMetadata({
                        album_info: {
                            total_tracks: tracks.length,
                            name: album.name,
                            release_date: first.release_date || "",
                            artists: first.album_artist || first.artists || "",
                            images: first.images || "",
                        },
                        track_list: tracks,
                    });
                    return album.external_urls;
                }
            }
        }
        const albumUrl = album.external_urls;
        if (!albumUrl) {
            toast.error("Album link unavailable");
            return "";
        }
        logger.info(`fetching album: ${album.name}...`);
        logger.debug(`url: ${albumUrl}`);
        const request = ++requestSeq.current;
        setLoading(true);
        // Keep the current view visible while the album loads, then swap to it —
        // nulling metadata here blanks to the home screen and causes a flash.
        const opening = toast.silentInfo(`Opening ${album.name}…`, { duration: Infinity });
        try {
            const startTime = Date.now();
            const data = await fetchSpotifyMetadata(albumUrl);
            if (request !== requestSeq.current) return "";
            const elapsed = ((Date.now() - startTime) / 1000).toFixed(2);
            if ("album_info" in data) {
                const albumInfo = data.album_info;
                if (!albumInfo.name && albumInfo.total_tracks === 0 && data.track_list.length === 0) {
                    logger.warning("album appears to be empty or not found");
                    toast.error("Album not found or may be private");
                    return albumUrl;
                }
            }
            pushView(metadataRef.current);
            setMetadata(data);
            if ("album_info" in data) {
                logger.success(`fetched album: ${data.album_info.name}`);
                logger.debug(`${data.track_list.length} tracks, released: ${data.album_info.release_date}`);
            }
            logger.info(`fetch completed in ${elapsed}s`);
            return albumUrl;
        }
        catch (err) {
            if (request !== requestSeq.current) return "";
            const errorMsg = err instanceof Error ? err.message : "Failed to fetch album metadata";
            logger.error(`fetch failed: ${errorMsg}`);
            toast.error(errorMsg);
            showFetchFailureAdvice(errorMsg);
            return "";
        }
        finally {
            toast.dismiss(opening);
            if (request === requestSeq.current) setLoading(false);
        }
    };
    const handleArtistClick = async (artist: {
        id: string;
        name: string;
        external_urls: string;
    }) => {
        logger.debug(`artist clicked: ${artist.name}`);
        const resolvedArtistUrl = artist.external_urls.trim() || (await resolveArtistUrlBySearch(artist.name)) || "";
        if (!resolvedArtistUrl) {
            toast.error(`Artist not found: ${artist.name}`);
            return "";
        }
        const artistUrl = resolvedArtistUrl.includes("/discography")
            ? resolvedArtistUrl
            : resolvedArtistUrl.replace(/\/$/, "") + "/discography/all";
        await fetchMetadataDirectly(artistUrl);
        return resolvedArtistUrl;
    };
    // Pops the previous view off the back stack; lands on home once it's
    // empty. Returns the view landed on (null = back at the search page).
    const goBack = () => {
        const previous = viewStack.current.pop() || null;
        setMetadata(previous);
        return previous;
    };
    return {
        loading,
        metadata,
        lastPlaylistUrl,
        showVpnAdviceDialog,
        setShowVpnAdviceDialog,
        fetchFailureReason,
        handleFetchMetadata,
        fetchQobuzArtist,
        handleAlbumClick,
        handleArtistClick,
        goBack,
        resetMetadata: () => {
            requestSeq.current++;
            showStream.current = false;
            viewStack.current = [];
            metadataRef.current = null;
            setLoading(false);
            setMetadata(null);
        },
    };
}
