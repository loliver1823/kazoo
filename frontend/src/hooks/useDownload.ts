import { useState, useRef, useEffect } from "react";
import { getSettings, getAlbumCategoryLabel } from "@/lib/settings";
import { getCachedQuality, getCachedAlbumQuality } from "@/lib/quality";
import { toastWithSound as toast } from "@/lib/toast-with-sound";
import { getFirstArtist } from "@/lib/utils";
import { logger } from "@/lib/logger";
import { keepSet, keepUnchanged } from "@/lib/poll-feed";
import { fetchDownloadQueue } from "@/lib/queue-changes";
import { useServeCapabilities } from "@/lib/serve-mode";
import { buildPlaylistFolderName, type PlaylistContext } from "@/lib/playlist";
import type { TrackMetadata } from "@/types/api";
import type { ServeCapabilities } from "@/lib/serve-mode";
import { CreateLogFile, CreateM3U8File, EnqueueDownload, ForceStopDownloads, GetDownloadQueue, RemoveDownloadItems } from "../../wailsjs/go/main/App";
import type { backend } from "../../wailsjs/go/models";

// Downloads are executed by the backend queue runner. This hook only
// enqueues items (with full metadata) and watches the queue to keep the
// per-component UI state (spinners, checkmarks, batch progress) alive.

/**
 * Production gating predicate: returns true only when the settings flag,
 * actual data, AND the serve-mode capability all agree. Used by
 * finishBatchExtras and tested directly by the behavioral test suite.
 */
export function shouldExportM3u(caps: ServeCapabilities, createM3u8File: boolean, pathCount: number): boolean {
    return createM3u8File && pathCount > 0 && caps.m3uExport;
}

/**
 * Production gating predicate for failure-log exports.
 */
export function shouldExportLog(caps: ServeCapabilities, exportLogsFile: boolean, failureCount: number): boolean {
    return exportLogsFile && failureCount > 0 && caps.logExport;
}


interface EnqueueMeta {
    id: string;
    trackName?: string;
    artistName?: string;
    albumName?: string;
    spotifyId?: string;
    durationMs?: number;
    position?: number;
    albumArtist?: string;
    releaseDate?: string;
    coverUrl?: string;
    trackNumber?: number;
    discNumber?: number;
    totalTracks?: number;
    totalDiscs?: number;
    copyright?: string;
    publisher?: string;
    albumType?: string;
    upc?: string;
    isrc?: string;
    albumId?: string;
    applyFolder: boolean;
    /** Set only for tracks queued from a playlist (not albums or artists). */
    playlist?: PlaylistContext;
}

async function enqueue(meta: EnqueueMeta): Promise<string> {
    const qobuzDirect = meta.id.startsWith("qobuz_");
    // The badge the user saw IS the source contract: when the Source dropdown
    // is Auto and this track's quality badge is cached, pin its source on the
    // item so the queue skips the backend re-probe ("Preparing...") entirely.
    let badgeService = "";
    if (!qobuzDirect && (getSettings().downloader || "auto") === "auto") {
        // Album pages show one album-level badge instead of per-track ones,
        // so fall back to the album's cached quality.
        const q = getCachedQuality(meta.spotifyId || meta.id) ?? getCachedAlbumQuality(meta.albumId);
        if (q?.found && q.source) badgeService = q.source.toLowerCase();
    }
    // The backend assigns id/status/progress; send only what the UI knows.
    const item: Partial<backend.DownloadItem> = {
        track_name: meta.trackName || "",
        artist_name: meta.artistName || "",
        album_name: meta.albumName || "",
        spotify_id: qobuzDirect ? "" : (meta.spotifyId || meta.id),
        artists: meta.artistName || "",
        album_artist: meta.albumArtist || "",
        release_date: meta.releaseDate || "",
        cover_url: meta.coverUrl || "",
        duration_ms: meta.durationMs || 0,
        track_no: meta.trackNumber || 0,
        disc_no: meta.discNumber || 0,
        total_tracks: meta.totalTracks || 0,
        total_discs: meta.totalDiscs || 0,
        copyright: meta.copyright || "",
        publisher: meta.publisher || "",
        isrc: qobuzDirect ? meta.id : (meta.isrc || ""),
        album_id: qobuzDirect ? "" : (meta.albumId || ""),
        category: meta.albumType ? getAlbumCategoryLabel(meta.albumType) : "",
        upc: meta.upc || "",
        position: meta.position || 0,
        service: qobuzDirect ? "qobuz" : badgeService,
        apply_folder: meta.applyFolder,
        // Persisted with the queue item: the backend files the audio by the
        // same playlist folder rule as covers, lyrics and the M3U, even
        // after a restart.
        playlist_name: meta.playlist?.name?.trim() || "",
        playlist_owner: meta.playlist?.owner?.trim() || "",
    };
    return EnqueueDownload(item as backend.DownloadItem);
}

type ItemState = { status: string; file: string; error: string };

export function useDownload() {
    const [downloadProgress, setDownloadProgress] = useState<number>(0);
    const [downloadRemainingCount, setDownloadRemainingCount] = useState<number>(0);
    const [isDownloading, setIsDownloading] = useState(false);
    // isEnqueuing: true only while a batch is being handed to the queue (the
    // brief synchronous enqueue loop). Buttons key their disabled/spinner
    // state off THIS, not isDownloading — the queue processes in the
    // background (and may be paused on a server break), so a download in
    // flight must never stop you from queueing more.
    const [isEnqueuing, setIsEnqueuing] = useState(false);
    const [downloadingTrack, setDownloadingTrack] = useState<string | null>(null);
    const [bulkDownloadType, setBulkDownloadType] = useState<"all" | "selected" | null>(null);
    const [downloadedTracks, setDownloadedTracks] = useState<Set<string>>(new Set());
    const [failedTracks, setFailedTracks] = useState<Set<string>>(new Set());
    const [skippedTracks, setSkippedTracks] = useState<Set<string>>(new Set());
    const [currentDownloadInfo, setCurrentDownloadInfo] = useState<{ name: string; artists: string } | null>(null);

    // Serve-mode capabilities: gate M3U/log exports on actual capability
    // flags rather than a blanket isServeMode() check. The ref lets async
    // callbacks (finishBatchExtras) read the latest value.
    const caps = useServeCapabilities();
    const capsRef = useRef<ServeCapabilities>(caps);
    useEffect(() => { capsRef.current = caps; }, [caps]);

    // itemID -> the caller-facing track key (spotify id / qobuz_ pseudo id).
    const trackedRef = useRef<Map<string, string>>(new Map());
    const notifiedRef = useRef<Set<string>>(new Set());
    const batchRef = useRef<{ folderName?: string; total: number } | null>(null);
    const pollRef = useRef<number | null>(null);

    useEffect(() => () => { if (pollRef.current) window.clearInterval(pollRef.current); }, []);

    const finishBatchExtras = async (states: Map<string, ItemState>) => {
        const batch = batchRef.current;
        batchRef.current = null;
        if (!batch?.folderName) return;
        const settings = getSettings();
        const paths: string[] = [];
        const failures: string[] = [];
        for (const [itemID, key] of trackedRef.current) {
            const st = states.get(itemID);
            if (!st) continue;
            if ((st.status === "completed" || st.status === "skipped") && st.file) paths.push(st.file);
            if (st.status === "failed") failures.push(`${key}: ${st.error || "failed"}`);
        }
        if (shouldExportM3u(capsRef.current, !!settings.createM3u8File, paths.length)) {
            try {
                await CreateM3U8File(batch.folderName, settings.downloadPath, paths);
                toast.success("M3U8 playlist created");
            } catch (err) {
                logger.error(`failed to create m3u8 playlist: ${err}`);
            }
        }
        if (shouldExportLog(capsRef.current, !!settings.exportLogsFile, failures.length)) {
            const lines = [`Download Report - ${new Date().toLocaleString()}`, "-".repeat(50), "", ...failures];
            try { await CreateLogFile(batch.folderName, settings.downloadPath, lines); } catch { /* ignore */ }
        }
    };

    const stopPolling = () => {
        if (pollRef.current) {
            window.clearInterval(pollRef.current);
            pollRef.current = null;
        }
    };

    const ensurePolling = () => {
        if (pollRef.current) return;
        pollRef.current = window.setInterval(async () => {
            const tracked = trackedRef.current;
            if (tracked.size === 0) { stopPolling(); return; }
            let info: backend.DownloadQueueInfo;
            try { info = await fetchDownloadQueue(); } catch { return; }
            const states = new Map<string, ItemState>();
            for (const q of info?.queue || []) {
                if (tracked.has(q.id)) states.set(q.id, { status: q.status, file: q.file_path || "", error: q.error_message || "" });
            }
            let done = 0, failed = 0, skipped = 0, downloading: string | null = null, current: { name: string; artists: string } | null = null;
            const nextDownloaded = new Set<string>(), nextFailed = new Set<string>(), nextSkipped = new Set<string>();
            for (const [itemID, key] of tracked) {
                const st = states.get(itemID);
                if (!st) { skipped++; nextSkipped.add(key); continue; } // removed from queue by the user
                switch (st.status) {
                    case "completed":
                        done++; nextDownloaded.add(key);
                        if (!notifiedRef.current.has(itemID)) notifiedRef.current.add(itemID);
                        break;
                    case "skipped": skipped++; nextSkipped.add(key); nextDownloaded.add(key); break;
                    case "failed": failed++; nextFailed.add(key); break;
                    case "downloading": {
                        downloading = key;
                        const q = (info?.queue || []).find((x) => x.id === itemID);
                        if (q) current = { name: q.track_name, artists: q.artist_name };
                        break;
                    }
                }
            }
            // Same songs as last time: keep the old value, so nothing redraws.
            setDownloadedTracks((before) => keepSet(before, nextDownloaded));
            setFailedTracks((before) => keepSet(before, nextFailed));
            setSkippedTracks((before) => keepSet(before, nextSkipped));
            setDownloadingTrack(downloading);
            setCurrentDownloadInfo((before) => keepUnchanged(before, current));
            const total = tracked.size;
            const terminal = done + failed + skipped;
            setDownloadProgress(total > 0 ? Math.round((terminal / total) * 100) : 0);
            setDownloadRemainingCount(Math.max(0, total - terminal));
            if (terminal >= total) {
                setIsDownloading(false);
                setBulkDownloadType(null);
                setDownloadingTrack(null);
                setCurrentDownloadInfo(null);
                stopPolling();
                if (batchRef.current) {
                    const parts = [];
                    if (done > 0) parts.push(`${done} downloaded`);
                    if (skipped > 0) parts.push(`${skipped} skipped`);
                    if (failed > 0) parts.push(`${failed} failed`);
                    if (failed > 0) toast.warning(parts.join(", "));
                    else if (done > 0) toast.success(parts.join(", "));
                    else if (skipped > 0) toast.info(skipped === 1 ? "1 track already exists" : `${skipped} tracks already exist`);
                    await finishBatchExtras(states);
                }
                trackedRef.current = new Map();
                notifiedRef.current = new Set();
            }
        }, 800);
    };

    const trackMetaToEnqueue = (track: TrackMetadata, position: number, applyFolder: boolean, playlist?: PlaylistContext): EnqueueMeta => ({
        id: track.spotify_id || "",
        trackName: track.name,
        artistName: track.artists,
        albumName: track.album_name,
        spotifyId: track.spotify_id,
        durationMs: track.duration_ms,
        position,
        albumArtist: track.album_artist,
        releaseDate: track.release_date,
        coverUrl: track.images,
        trackNumber: track.track_number,
        discNumber: track.disc_number,
        totalTracks: track.total_tracks,
        totalDiscs: track.total_discs,
        copyright: track.copyright,
        publisher: track.publisher,
        albumType: track.album_type,
        upc: track.upc,
        isrc: track.isrc,
        albumId: track.album_id,
        applyFolder,
        playlist,
    });

    // The queueing functions report whether anything reached the queue.
    const queueSingle = async (key: string, meta: EnqueueMeta): Promise<boolean> => {
        const settings = getSettings();
        const displayArtist = settings.useFirstArtistOnly && meta.artistName ? getFirstArtist(meta.artistName) : meta.artistName;
        logger.info(`queued download: ${meta.trackName} - ${displayArtist}`);
        try {
            const itemID = await enqueue(meta);
            trackedRef.current.set(itemID, key);
            setIsDownloading(true);
            ensurePolling();
            return true;
        } catch (err) {
            toast.error(`Failed to queue download: ${err}`);
            return false;
        }
    };

    // _folderName is the page's folder label (album, artist or playlist
    // name). It does not decide where audio goes: only an explicit playlist
    // context does, so album and artist pages never file into a "playlist".
    const handleDownloadTrack = async (id: string, trackName?: string, artistName?: string, albumName?: string, spotifyId?: string, _folderName?: string, durationMs?: number, position?: number, albumArtist?: string, releaseDate?: string, coverUrl?: string, spotifyTrackNumber?: number, spotifyDiscNumber?: number, spotifyTotalTracks?: number, spotifyTotalDiscs?: number, copyright?: string, publisher?: string, albumTypeHint?: string, upcHint?: string, albumIdHint?: string, isrcHint?: string, playlist?: PlaylistContext) => {
        if (!id) {
            toast.error("No ID found for this track");
            return false;
        }
        return queueSingle(id, {
            id, trackName, artistName, albumName, spotifyId, durationMs, position,
            albumArtist, releaseDate, coverUrl,
            trackNumber: spotifyTrackNumber, discNumber: spotifyDiscNumber,
            totalTracks: spotifyTotalTracks, totalDiscs: spotifyTotalDiscs,
            copyright, publisher, albumType: albumTypeHint, upc: upcHint,
            albumId: albumIdHint, isrc: isrcHint,
            applyFolder: false,
            playlist,
        });
    };

    /** handleDownloadTrack with a playlist bound, for playlist track lists. */
    const downloadTrackForPlaylist = (playlist: PlaylistContext): typeof handleDownloadTrack =>
        (id, trackName, artistName, albumName, spotifyId, folderName, durationMs, position, albumArtist, releaseDate, coverUrl, trackNumber, discNumber, totalTracks, totalDiscs, copyright, publisher, albumType, upc, albumId, isrc) =>
            handleDownloadTrack(id, trackName, artistName, albumName, spotifyId, folderName, durationMs, position, albumArtist, releaseDate, coverUrl, trackNumber, discNumber, totalTracks, totalDiscs, copyright, publisher, albumType, upc, albumId, isrc, playlist);

    /** Queue one track from a playlist surface that has no full TrackMetadata. */
    const handleDownloadPlaylistTrack = async (playlist: PlaylistContext, track: { id: string; name?: string; artists?: string; album?: string; durationMs?: number }) => {
        if (!track.id) {
            toast.error("No ID found for this track");
            return;
        }
        await queueSingle(track.id, {
            id: track.id, trackName: track.name, artistName: track.artists, albumName: track.album,
            spotifyId: track.id, durationMs: track.durationMs,
            applyFolder: false,
            playlist,
        });
    };

    const enqueueBatch = async (tracks: TrackMetadata[], folderName?: string, kind: "all" | "selected" = "all", playlist?: PlaylistContext) => {
        const withIds = tracks.filter((t) => t.spotify_id);
        if (withIds.length === 0) {
            toast.error("No tracks available for download");
            return false;
        }
        logger.info(`queueing batch: ${withIds.length} tracks`);
        setBulkDownloadType(kind);
        setIsEnqueuing(true);
        setIsDownloading(true);
        setDownloadProgress(0);
        setDownloadRemainingCount(withIds.length);
        // A playlist batch's M3U carries the same name as its folder.
        const extrasName = playlist
            ? buildPlaylistFolderName(playlist.name, playlist.owner, !!getSettings().playlistOwnerFolderName) || folderName
            : folderName;
        batchRef.current = { folderName: extrasName, total: withIds.length };
        // The backend returns the existing item's ID for a track that is
        // already queued (the same track can be listed on several releases),
        // so distinct IDs are the real count.
        const queuedIDs = new Set<string>();
        let failed = 0;
        try {
            for (let i = 0; i < withIds.length; i++) {
                try {
                    const itemID = await enqueue(trackMetaToEnqueue(withIds[i], i + 1, true, playlist));
                    trackedRef.current.set(itemID, withIds[i].spotify_id || "");
                    queuedIDs.add(itemID);
                } catch (err) {
                    failed++;
                    logger.error(`failed to queue ${withIds[i].name}: ${err}`);
                }
            }
        } finally {
            setIsEnqueuing(false);
        }
        ensurePolling();
        const added = queuedIDs.size;
        const duplicates = withIds.length - added - failed;
        const extra = [
            duplicates > 0 ? `${duplicates} already queued` : "",
            failed > 0 ? `${failed} could not be queued` : "",
        ].filter(Boolean).join(", ");
        toast.info(`${added} track${added === 1 ? "" : "s"} added to the queue${extra ? ` (${extra})` : ""}`);
        return added > 0;
    };

    const handleDownloadAll = async (tracks: TrackMetadata[], folderName?: string, _isAlbum?: boolean, playlist?: PlaylistContext) => {
        return enqueueBatch(tracks, folderName, "all", playlist);
    };

    const handleDownloadSelected = async (selectedTracks: string[], allTracks: TrackMetadata[], folderName?: string, _isAlbum?: boolean, playlist?: PlaylistContext) => {
        if (selectedTracks.length === 0) {
            toast.error("No tracks selected");
            return;
        }
        const chosen = selectedTracks
            .map((id) => allTracks.find((t) => t.spotify_id === id))
            .filter((t): t is TrackMetadata => t !== undefined);
        await enqueueBatch(chosen, folderName, "selected", playlist);
    };

    const handleStopDownload = () => {
        logger.info("download stopped by user");
        void (async () => {
            try {
                // Drop this hook's still-queued items, then cancel the active one.
                const info = await GetDownloadQueue();
                const mineQueued = (info?.queue || [])
                    .filter((q) => trackedRef.current.has(q.id) && q.status === "queued")
                    .map((q) => q.id);
                if (mineQueued.length > 0) await RemoveDownloadItems(mineQueued);
                await ForceStopDownloads();
            } catch (err) {
                console.error("Failed to stop downloads:", err);
            }
        })();
        toast.info("Stopping download...");
    };

    const resetDownloadedTracks = () => {
        setDownloadedTracks(new Set());
        setFailedTracks(new Set());
        setSkippedTracks(new Set());
    };

    return {
        downloadProgress,
        downloadRemainingCount,
        isDownloading,
        isEnqueuing,
        downloadingTrack,
        bulkDownloadType,
        downloadedTracks,
        failedTracks,
        skippedTracks,
        currentDownloadInfo,
        handleDownloadTrack,
        downloadTrackForPlaylist,
        handleDownloadPlaylistTrack,
        handleDownloadSelected,
        handleDownloadAll,
        handleStopDownload,
        resetDownloadedTracks,
    };
}
