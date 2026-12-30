// PlayerBar per-track state: the cover fallback, the codec/bit-depth line and
// the queue panel's render window all follow the current track. A late
// backend answer for a previous track must never show against the new one.
import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { render, screen, fireEvent, cleanup, act } from '@testing-library/react'
import { createElement } from 'react'

type Track = { id: number; path: string; title: string; artist: string; album: string; duration: number; uid?: number }
type State = {
    queue: Track[]
    index: number
    playing: boolean
    loading: boolean
    position: number
    duration: number
    volume: number
    shuffle: boolean
    repeat: 'off' | 'all' | 'one'
}

const player = vi.hoisted(() => {
    const initial: State = {
        queue: [], index: -1, playing: false, loading: false, position: 0, duration: 0,
        volume: 1, shuffle: false, repeat: 'off',
    }
    let state = initial
    const listeners = new Set<() => void>()
    return {
        get: () => state,
        set: (patch: Partial<State>) => {
            state = { ...state, ...patch }
            listeners.forEach((l) => l())
        },
        reset: () => { state = initial },
        subscribe: (cb: () => void) => {
            listeners.add(cb)
            return () => { listeners.delete(cb) }
        },
    }
})

vi.mock('@/lib/player', async () => {
    const { useSyncExternalStore } = await import('react')
    return {
        usePlayer: () => useSyncExternalStore(player.subscribe, player.get, player.get),
        toggle: vi.fn(), next: vi.fn(), prev: vi.fn(), seekFrac: vi.fn(), setVolume: vi.fn(),
        toggleShuffle: vi.fn(), cycleRepeat: vi.fn(), jumpTo: vi.fn(), removeFromQueue: vi.fn(),
        clearQueue: vi.fn(), moveInQueue: vi.fn(),
    }
})

const backend = vi.hoisted(() => ({
    GetTrackWaveform: vi.fn(),
    GetTrackAudioInfo: vi.fn(),
    FindLibraryArtistName: vi.fn(async (n: string) => n.toUpperCase()),
    FindLibraryAlbum: vi.fn(async (title: string, artist: string) => ({ id: `${artist}-${title}` })),
    GetLibraryTracksByIDs: vi.fn(async () => [{ albumArtist: 'Various Artists' }]),
}))
const links = vi.hoisted(() => ({ openLibraryArtist: vi.fn(), openLibraryAlbum: vi.fn() }))
vi.mock('@/lib/page-links', () => links)
vi.mock('@/lib/toast-with-sound', () => ({ toastWithSound: { info: vi.fn() } }))
vi.mock('../../../wailsjs/go/main/App', () => backend)

import { PlayerBar } from '@/components/PlayerBar'

type Info = { codec: string; bitDepth: number; sampleRate: number; bitrate: number }

function deferred<T>() {
    let resolve!: (v: T) => void
    const promise = new Promise<T>((r) => { resolve = r })
    return { promise, resolve }
}

function track(i: number): Track {
    return { id: i + 1, path: `/music/${i}.flac`, title: `Track ${i}`, artist: 'Artist', album: 'Album', duration: 200, uid: i + 1 }
}

const flac16: Info = { codec: 'flac', bitDepth: 16, sampleRate: 44100, bitrate: 0 }
const flac24: Info = { codec: 'flac', bitDepth: 24, sampleRate: 96000, bitrate: 0 }

beforeEach(() => {
    player.reset()
    vi.clearAllMocks()
    backend.GetTrackWaveform.mockResolvedValue([])
    Element.prototype.scrollIntoView = vi.fn()
    vi.stubGlobal('IntersectionObserver', class {
        observe() { }
        disconnect() { }
    })
})

afterEach(() => {
    cleanup()
    vi.unstubAllGlobals()
})

describe('PlayerBar per-track state', () => {
    it('replaces the audio-info line when the track changes', async () => {
        const answers = new Map([[1, deferred<Info>()], [2, deferred<Info>()]])
        backend.GetTrackAudioInfo.mockImplementation((id: number) => answers.get(id)!.promise)
        player.set({ queue: [track(0), track(1)], index: 0 })
        render(createElement(PlayerBar))

        await act(async () => { answers.get(1)!.resolve(flac16) })
        expect(screen.getByText('FLAC · 16-bit/44.1 kHz')).toBeInTheDocument()

        await act(async () => { player.set({ index: 1 }) })
        expect(screen.queryByText('FLAC · 16-bit/44.1 kHz')).toBeNull()

        await act(async () => { answers.get(2)!.resolve(flac24) })
        expect(screen.getByText('FLAC · 24-bit/96 kHz')).toBeInTheDocument()
    })

    it('ignores a late audio-info answer for the previous track', async () => {
        const answers = new Map([[1, deferred<Info>()], [2, deferred<Info>()]])
        backend.GetTrackAudioInfo.mockImplementation((id: number) => answers.get(id)!.promise)
        player.set({ queue: [track(0), track(1)], index: 0 })
        render(createElement(PlayerBar))

        await act(async () => { player.set({ index: 1 }) })
        await act(async () => { answers.get(1)!.resolve(flac16) })
        expect(screen.queryByText('FLAC · 16-bit/44.1 kHz')).toBeNull()

        await act(async () => { answers.get(2)!.resolve(flac24) })
        expect(screen.getByText('FLAC · 24-bit/96 kHz')).toBeInTheDocument()
        expect(screen.queryByText('FLAC · 16-bit/44.1 kHz')).toBeNull()
    })

    it('retries the cover image after a failure once the track changes', async () => {
        backend.GetTrackAudioInfo.mockResolvedValue(flac16)
        player.set({ queue: [track(0), track(1)], index: 0 })
        const { container } = render(createElement(PlayerBar))

        const cover = () => container.querySelector('img[src^="/cover"]')
        expect(cover()).not.toBeNull()
        fireEvent.error(cover()!)
        expect(cover()).toBeNull()

        await act(async () => { player.set({ index: 1 }) })
        expect(cover()?.getAttribute('src')).toContain(encodeURIComponent('/music/1.flac'))
    })

    it('opens each credited artist, and the album from its cover', async () => {
        backend.GetTrackAudioInfo.mockResolvedValue(flac16)
        player.set({ queue: [{ ...track(0), artist: 'Diamante;Tyler, The Creator', album: 'Hits' }], index: 0 })
        render(createElement(PlayerBar, { page: 'settings' }))
        await act(async () => { fireEvent.click(screen.getByRole('button', { name: 'Tyler, The Creator' })) })
        expect(links.openLibraryArtist).toHaveBeenCalledWith('TYLER, THE CREATOR', 'settings')
        await act(async () => { fireEvent.click(screen.getByRole('button', { name: 'Open the album Hits' })) })
        expect(links.openLibraryAlbum).toHaveBeenCalledWith({ id: 'Various Artists-Hits' }, 'settings')
    })

    it('fetches the waveform for each track it shows', async () => {
        backend.GetTrackAudioInfo.mockResolvedValue(flac16)
        player.set({ queue: [track(0), track(1)], index: 0 })
        render(createElement(PlayerBar))
        await act(async () => { player.set({ index: 1 }) })
        expect(backend.GetTrackWaveform.mock.calls.map((c) => c[0])).toEqual([1, 2])
    })

    it('queue panel keeps its render window ahead of the current track', async () => {
        backend.GetTrackAudioInfo.mockResolvedValue(flac16)
        const queue = Array.from({ length: 400 }, (_, i) => track(i))
        player.set({ queue, index: 300 })
        render(createElement(PlayerBar))
        await act(async () => { fireEvent.click(screen.getByTitle('Queue')) })

        // Window starts at max(250, index + 50) rows.
        expect(screen.getByText('Track 349')).toBeInTheDocument()
        expect(screen.queryByText('Track 350')).toBeNull()

        // Moving within 20 rows of the edge extends it to index + 50.
        await act(async () => { player.set({ index: 340 }) })
        expect(screen.getByText('Track 389')).toBeInTheDocument()
        expect(screen.queryByText('Track 390')).toBeNull()
        expect(screen.getByText('10 more…')).toBeInTheDocument()
    })
})
