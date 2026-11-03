// Fix Match dialog: opening seeds the search box with the song, every new
// query shows the spinner at once and searches after a 250 ms debounce, and
// reopening for another song starts over.
import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { render, screen, cleanup, act, fireEvent } from '@testing-library/react'
import { createElement } from 'react'

const backend = vi.hoisted(() => ({
    GetLibraryTracks: vi.fn(),
    SetTrackMatch: vi.fn(),
}))
vi.mock('../../../wailsjs/go/main/App', () => backend)
vi.mock('@/lib/toast-with-sound', () => ({ toastWithSound: { success: vi.fn(), error: vi.fn() } }))

import { FixTrackMatchDialog } from '@/components/FixTrackMatchDialog'

type Props = Parameters<typeof FixTrackMatchDialog>[0]

function props(over: Partial<Props> = {}): Props {
    return {
        open: true,
        spotifyId: 'sp1',
        initialQuery: 'Golden',
        onClose: vi.fn(),
        onApplied: vi.fn(),
        ...over,
    }
}

const searchedFor = () => backend.GetLibraryTracks.mock.calls.map((c) => (c[0] as { search: string }).search)
const input = () => screen.getByPlaceholderText('Search your library…') as HTMLInputElement

beforeEach(() => {
    vi.useFakeTimers()
    vi.clearAllMocks()
    backend.GetLibraryTracks.mockImplementation(async (q: { search: string }) => [
        { id: 7, title: `${q.search} (track)`, artist: 'Artist', album: 'Album' },
    ])
})

afterEach(() => {
    cleanup()
    vi.useRealTimers()
})

describe('FixTrackMatchDialog', () => {
    it('opens seeded with the song and searches it after the debounce', async () => {
        render(createElement(FixTrackMatchDialog, props()))
        expect(input().value).toBe('Golden')
        expect(screen.getByText('Searching…')).toBeInTheDocument()
        expect(backend.GetLibraryTracks).not.toHaveBeenCalled()

        await act(async () => { await vi.advanceTimersByTimeAsync(250) })
        expect(searchedFor()).toEqual(['Golden'])
        expect(screen.queryByText('Searching…')).toBeNull()
        expect(screen.getByText('Golden (track)')).toBeInTheDocument()
    })

    it('typing shows the spinner at once and only the last query is searched', async () => {
        render(createElement(FixTrackMatchDialog, props()))
        await act(async () => { await vi.advanceTimersByTimeAsync(250) })

        fireEvent.change(input(), { target: { value: 'Gol' } })
        expect(screen.getByText('Searching…')).toBeInTheDocument()
        await act(async () => { await vi.advanceTimersByTimeAsync(100) })
        fireEvent.change(input(), { target: { value: 'Gold' } })
        await act(async () => { await vi.advanceTimersByTimeAsync(250) })

        expect(searchedFor()).toEqual(['Golden', 'Gold'])
        expect(screen.getByText('Gold (track)')).toBeInTheDocument()
    })

    it('reopening for another song re-seeds the box and searches again', async () => {
        const { rerender } = render(createElement(FixTrackMatchDialog, props()))
        await act(async () => { await vi.advanceTimersByTimeAsync(250) })
        fireEvent.change(input(), { target: { value: 'typed' } })

        rerender(createElement(FixTrackMatchDialog, props({ open: false })))
        await act(async () => { await vi.advanceTimersByTimeAsync(500) })
        rerender(createElement(FixTrackMatchDialog, props({ open: true, initialQuery: 'Starboy' })))

        expect(input().value).toBe('Starboy')
        expect(screen.getByText('Searching…')).toBeInTheDocument()
        await act(async () => { await vi.advanceTimersByTimeAsync(250) })
        expect(searchedFor()).toEqual(['Golden', 'Starboy'])
    })
})
