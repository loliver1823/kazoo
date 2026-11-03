import { useCallback, useEffect, useRef, useState } from "react";
import { GetPreviewURL } from "@/../wailsjs/go/main/App";
import { getPreviewVolume } from "@/lib/preview";
import { createPreviewPlayback, type PreviewPlayback } from "@/lib/preview-player";
import { toast } from "sonner";
// One preview at a time per hook. Every request takes a new generation number;
// a newer request, stopPreview() or unmount bumps it, and each async step
// (URL fetch, playback creation, play()) re-checks it before touching playback
// or state. A late result for a superseded request is destroyed instead of
// replacing the newer preview, and its failures are not reported.
export function usePreview() {
    const [loadingPreview, setLoadingPreview] = useState<string | null>(null);
    const [playingTrack, setPlayingTrack] = useState<string | null>(null);
    const currentPlaybackRef = useRef<PreviewPlayback | null>(null);
    const generationRef = useRef(0);
    // The track that owns the preview slot (loading or playing). A ref so rapid
    // clicks see the latest owner, not the one from the last render.
    const activeTrackRef = useRef<string | null>(null);
    const releasePlayback = useCallback(() => {
        const playback = currentPlaybackRef.current;
        currentPlaybackRef.current = null;
        playback?.destroy();
    }, []);
    // Supersede whatever is in flight and release the current playback.
    const invalidate = useCallback(() => {
        generationRef.current++;
        activeTrackRef.current = null;
        releasePlayback();
    }, [releasePlayback]);
    useEffect(() => {
        return () => invalidate();
    }, [invalidate]);
    const stopPreview = useCallback(() => {
        invalidate();
        setLoadingPreview(null);
        setPlayingTrack(null);
    }, [invalidate]);
    const playPreview = useCallback(async (trackId: string, trackName: string) => {
        // Clicking the track that is loading or playing stops it.
        if (activeTrackRef.current === trackId) {
            stopPreview();
            return;
        }
        const generation = ++generationRef.current;
        const isCurrent = () => generationRef.current === generation;
        releasePlayback();
        activeTrackRef.current = trackId;
        setPlayingTrack(null);
        setLoadingPreview(trackId);
        const finish = () => {
            activeTrackRef.current = null;
            releasePlayback();
            setLoadingPreview(null);
            setPlayingTrack(null);
        };
        let playback: PreviewPlayback | null = null;
        try {
            const previewURL = await GetPreviewURL(trackId);
            if (!isCurrent()) {
                return;
            }
            if (!previewURL) {
                finish();
                toast.error("Preview not available", {
                    description: `No preview found for "${trackName}"`,
                });
                return;
            }
            playback = await createPreviewPlayback(previewURL, getPreviewVolume());
            if (!isCurrent()) {
                playback.destroy();
                return;
            }
            const owned = playback;
            const audio = owned.audio;
            const ownsPlayback = () => isCurrent() && currentPlaybackRef.current === owned;
            audio.addEventListener("loadeddata", () => {
                if (!ownsPlayback()) {
                    return;
                }
                setLoadingPreview(null);
                setPlayingTrack(trackId);
            });
            audio.addEventListener("ended", () => {
                if (!ownsPlayback()) {
                    return;
                }
                finish();
            });
            audio.addEventListener("error", () => {
                if (!ownsPlayback()) {
                    return;
                }
                finish();
                toast.error("Failed to play preview", {
                    description: `Could not play preview for "${trackName}"`,
                });
            });
            currentPlaybackRef.current = owned;
            await audio.play();
        }
        catch (error: unknown) {
            if (!isCurrent()) {
                // Superseded while in flight (e.g. play() aborted because a
                // newer preview destroyed this one): nothing to report.
                playback?.destroy();
                return;
            }
            finish();
            console.error("Preview error:", error);
            toast.error("Preview not available", {
                description: error instanceof Error ? error.message : `Could not load preview for "${trackName}"`,
            });
        }
    }, [releasePlayback, stopPreview]);
    return {
        playPreview,
        stopPreview,
        loadingPreview,
        playingTrack,
    };
}
