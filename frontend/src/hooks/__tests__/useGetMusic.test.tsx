// The Get button's states: queued only when something reached the queue, and
// free to try again when nothing did.
import { describe, it, expect, vi, beforeEach } from 'vitest'
import { act, renderHook } from '@testing-library/react'

const m = vi.hoisted(() => ({ handleDownloadAll: vi.fn(), handleDownloadTrack: vi.fn(), fetchSpotifyMetadata: vi.fn() }))
vi.mock('@/hooks/useDownload', () => ({ useDownload: () => m }))
vi.mock('@/lib/api', () => ({ fetchSpotifyMetadata: m.fetchSpotifyMetadata }))
vi.mock('@/lib/toast-with-sound', () => ({ toastWithSound: { error: vi.fn() } }))

import { useGetMusic } from '@/hooks/useGetMusic'

const release = { id: 'r', name: 'R', url: 'u' }
beforeEach(() => { vi.clearAllMocks(); m.fetchSpotifyMetadata.mockResolvedValue({ track_list: [{}] }) })

describe('useGetMusic', () => {
    it('marks a release queued once, however often it is clicked', async () => {
        m.handleDownloadAll.mockResolvedValue(true)
        const { result } = renderHook(() => useGetMusic())
        await act(async () => { await Promise.all([result.current.getRelease(release), result.current.getRelease(release)]) })
        expect(result.current.stateOf('r')).toBe('queued')
        expect(m.handleDownloadAll).toHaveBeenCalledTimes(1)
    })
    it.each([['only', { only: ['b'] }], ['all but', { skip: ['a'] }]])('gets %s the songs named', async (_, choice) => {
        m.handleDownloadAll.mockResolvedValue(true)
        m.fetchSpotifyMetadata.mockResolvedValue({ track_list: [{ spotify_id: 'a' }, { spotify_id: 'b' }] })
        const { result } = renderHook(() => useGetMusic())
        await act(async () => { await result.current.getRelease({ ...release, ...choice }) })
        expect(m.handleDownloadAll).toHaveBeenCalledWith([{ spotify_id: 'b' }])
    })
    it.each([
        ['nothing could be queued', () => m.handleDownloadAll.mockResolvedValue(false)],
        ['the release has no songs', () => m.fetchSpotifyMetadata.mockResolvedValue({ track_list: [] })],
        ['the lookup fails', () => m.fetchSpotifyMetadata.mockRejectedValue(new Error('offline'))],
    ])('can be tried again when %s', async (_, arrange) => {
        arrange()
        const { result } = renderHook(() => useGetMusic())
        await act(async () => { await result.current.getRelease(release) })
        expect(result.current.stateOf('r')).toBe('idle')
        const before = m.fetchSpotifyMetadata.mock.calls.length
        await act(async () => { await result.current.getRelease(release) })
        expect(m.fetchSpotifyMetadata.mock.calls.length).toBe(before + 1)
    })
})
