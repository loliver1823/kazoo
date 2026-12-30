import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { renderHook, act } from '@testing-library/react'
import type { TrackMetadata } from '@/types/api'

vi.mock('@/lib/toast-with-sound', () => {
    const noop = () => undefined
    return { toastWithSound: { success: noop, error: noop, warning: noop, info: noop, message: noop } }
})

import { useDownload } from '../useDownload'

// What the hook hands to EnqueueDownload is what the backend persists in
// queue.json and files the audio by: playlist pages must send the playlist
// context, and album/artist pages must not (their folder label is not a
// playlist).

let enqueued: Record<string, unknown>[]
const win = window as unknown as { go?: unknown }

beforeEach(() => {
    enqueued = []
    localStorage.clear()
    win.go = {
        main: {
            App: {
                EnqueueDownload: vi.fn(async (item: Record<string, unknown>) => {
                    enqueued.push(item)
                    return `item-${enqueued.length}`
                }),
                GetDownloadQueue: vi.fn(async () => ({ queue: [] })),
                GetDownloadQueueChanges: vi.fn(async () => ({ queue: [] })),
            },
        },
    }
})

afterEach(() => {
    delete win.go
    vi.restoreAllMocks()
})

const track = (id: string): TrackMetadata => ({
    spotify_id: id, name: `Song ${id}`, artists: 'Artist', album_name: 'Album', album_id: 'alb1', duration_ms: 1000,
} as unknown as TrackMetadata)

const playlistFields = () => enqueued.map((i) => [i.playlist_name, i.playlist_owner])

describe('useDownload playlist context', () => {
    it('sends name and owner for a playlist batch (download all / selected)', async () => {
        const { result, unmount } = renderHook(() => useDownload())
        const ctx = { name: 'Road Trip', owner: 'alice' }
        await act(async () => {
            await result.current.handleDownloadAll([track('a'), track('b')], 'Road Trip', false, ctx)
        })
        await act(async () => {
            await result.current.handleDownloadSelected(['c'], [track('c')], 'Road Trip', false, ctx)
        })
        expect(playlistFields()).toEqual([['Road Trip', 'alice'], ['Road Trip', 'alice'], ['Road Trip', 'alice']])
        expect(enqueued.every((i) => i.apply_folder === true)).toBe(true)
        unmount()
    })

    it('sends it for a single track from a playlist page and from Playlist Sync', async () => {
        const { result, unmount } = renderHook(() => useDownload())
        const ctx = { name: 'Road Trip', owner: 'alice' }
        await act(async () => {
            await result.current.downloadTrackForPlaylist(ctx)('a', 'Song a', 'Artist', 'Album', 'a', 'Road Trip, alice')
        })
        await act(async () => {
            await result.current.handleDownloadPlaylistTrack(ctx, { id: 'b', name: 'Song b', artists: 'Artist', album: 'Album', durationMs: 1000 })
        })
        expect(playlistFields()).toEqual([['Road Trip', 'alice'], ['Road Trip', 'alice']])
        expect(enqueued.every((i) => i.apply_folder === false)).toBe(true)
        unmount()
    })

    it('sends none for album and artist pages, whatever their folder label', async () => {
        const { result, unmount } = renderHook(() => useDownload())
        await act(async () => {
            await result.current.handleDownloadAll([track('a')], 'Some Album', true)
        })
        await act(async () => {
            await result.current.handleDownloadTrack('b', 'Song b', 'Artist', 'Album', 'b', 'Some Artist')
        })
        expect(playlistFields()).toEqual([['', ''], ['', '']])
        unmount()
    })
})
