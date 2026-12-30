// What's on screen: only a fetch this hook started may show its songs, and
// leaving or failing never strands the page.
import { describe, it, expect, vi, beforeEach } from 'vitest'
import { act, renderHook } from '@testing-library/react'

const m = vi.hoisted(() => ({ fetch: vi.fn(), stream: null as null | ((d: unknown) => void) }))
vi.mock('@/lib/api', () => ({ fetchSpotifyMetadata: m.fetch }))
vi.mock('@/lib/toast-with-sound', () => ({ toastWithSound: { error: vi.fn(), success: vi.fn(), silentInfo: vi.fn(), dismiss: vi.fn() } }))
vi.mock('../../../wailsjs/go/main/App', () => ({ GetQobuzArtistDiscography: vi.fn(), SearchSpotifyByType: vi.fn() }))
vi.mock('../../../wailsjs/runtime/runtime', () => ({ EventsOn: (_: string, cb: (d: unknown) => void) => { m.stream = cb }, EventsOff: () => { } }))

import { useMetadata } from '@/hooks/useMetadata'

const album = (name: string) => ({ album_info: { name, total_tracks: 1 }, track_list: [{ name: 'song' }] })
const url = 'https://open.spotify.com/album/1'
beforeEach(() => { vi.clearAllMocks() })

describe('useMetadata', () => {
    it('ignores songs streamed for a download started elsewhere', () => {
        const { result } = renderHook(() => useMetadata())
        act(() => m.stream!(album('queued only')))
        expect(result.current.metadata).toBeNull()
    })
    it('shows songs as they stream in while opening', async () => {
        let finish!: (v: unknown) => void
        m.fetch.mockReturnValue(new Promise((r) => { finish = r }))
        const { result } = renderHook(() => useMetadata())
        let opened!: Promise<boolean>
        act(() => { opened = result.current.handleFetchMetadata(url) })
        act(() => m.stream!(album('early')))
        expect(result.current.metadata).toMatchObject({ album_info: { name: 'early' } })
        await act(async () => { finish(album('done')); expect(await opened).toBe(true) })
        expect(result.current.metadata).toMatchObject({ album_info: { name: 'done' } })
    })
    it('drops an answer that arrives after leaving', async () => {
        let finish!: (v: unknown) => void
        m.fetch.mockReturnValue(new Promise((r) => { finish = r }))
        const { result } = renderHook(() => useMetadata())
        act(() => { void result.current.handleFetchMetadata(url) })
        act(() => result.current.resetMetadata())
        await act(async () => { finish(album('late')) })
        expect(result.current.metadata).toBeNull()
        expect(result.current.loading).toBe(false)
    })
    it('returns to what was open when a fetch fails', async () => {
        m.fetch.mockResolvedValueOnce(album('first')).mockRejectedValueOnce(new Error('offline'))
        const { result } = renderHook(() => useMetadata())
        await act(async () => { await result.current.handleFetchMetadata(url) })
        await act(async () => { expect(await result.current.handleFetchMetadata(url)).toBe(false) })
        expect(result.current.metadata).toMatchObject({ album_info: { name: 'first' } })
    })
})
