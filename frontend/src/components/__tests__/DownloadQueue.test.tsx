// Download queue view: the session timer follows the wall clock on every
// poll, and the paused / waiting banners follow the backend flags.
import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { render, screen, cleanup, act, fireEvent } from '@testing-library/react'
import { createElement } from 'react'

const backend = vi.hoisted(() => ({
    GetDownloadQueue: vi.fn(),
    GetDownloadQueueChanges: vi.fn(async () => { throw new Error("older home library") }),
    ClearCompletedDownloads: vi.fn(),
    ClearAllDownloads: vi.fn(),
    ExportFailedDownloads: vi.fn(),
    SetQueuePaused: vi.fn(),
    RemoveDownloadItems: vi.fn(),
    RequeueDownloadItems: vi.fn(),
    ForceStopDownloads: vi.fn(),
}))
vi.mock('../../../wailsjs/go/main/App', () => backend)
const progress = vi.hoisted(() => ({ needs_person: false }))
vi.mock('@/hooks/useDownloadProgress', () => ({ useDownloadProgress: () => progress }))

import { DownloadQueueView } from '@/components/DownloadQueue'

const T0 = new Date('2026-11-03T10:00:00Z').getTime()

function queueInfo(extra: Record<string, unknown> = {}) {
    return {
        is_downloading: true,
        queue: [],
        current_speed: 0,
        total_downloaded: 0,
        session_start_time: Math.floor(T0 / 1000) - 65,
        queued_count: 0,
        completed_count: 0,
        failed_count: 0,
        skipped_count: 0,
        cooldown: false,
        cooldown_secs: 0,
        cooldown_message: '',
        paused: false,
        ...extra,
    }
}

beforeEach(() => {
    vi.useFakeTimers()
    vi.setSystemTime(T0)
    vi.clearAllMocks()
})

afterEach(() => {
    cleanup()
    vi.useRealTimers()
})

describe('DownloadQueueView', () => {
    it('shows the session duration and keeps it ticking with each poll', async () => {
        // The bridge decodes a fresh object for every poll.
        backend.GetDownloadQueue.mockImplementation(async () => queueInfo())
        render(createElement(DownloadQueueView))
        await act(async () => { await vi.advanceTimersByTimeAsync(0) })
        expect(screen.getByText('1m 5s')).toBeInTheDocument()

        await act(async () => { await vi.advanceTimersByTimeAsync(2000) })
        expect(screen.getByText('1m 7s')).toBeInTheDocument()
    })

    it('shows the paused and waiting banners from the queue flags', async () => {
        backend.GetDownloadQueue.mockResolvedValue(queueInfo({ paused: true, cooldown: true, cooldown_secs: 125 }))
        render(createElement(DownloadQueueView))
        await act(async () => { await vi.advanceTimersByTimeAsync(0) })
        expect(screen.getByText('Queue paused — downloads hold until you resume.')).toBeInTheDocument()
        expect(screen.getByText('Resume')).toBeInTheDocument()
        expect(screen.getByText(/No source can deliver these tracks right now/).textContent).toContain('tries again in 3m.')
    })

    it('offers the check while other songs are still being tried', async () => {
        progress.needs_person = true
        backend.GetDownloadQueue.mockResolvedValue(queueInfo())
        render(createElement(DownloadQueueView))
        await act(async () => { await vi.advanceTimersByTimeAsync(0) })
        expect(screen.getByText('Do the check now')).toBeInTheDocument()
        progress.needs_person = false
    })

    it('hides both banners when the queue runs normally', async () => {
        backend.GetDownloadQueue.mockResolvedValue(queueInfo())
        render(createElement(DownloadQueueView))
        await act(async () => { await vi.advanceTimersByTimeAsync(0) })
        expect(screen.queryByText('Queue paused — downloads hold until you resume.')).toBeNull()
        expect(screen.queryByText(/No source can deliver these tracks right now/)).toBeNull()
        expect(screen.getByText('Pause all')).toBeInTheDocument()
    })

    // Looking a song up, fetching it and tagging it are one download to the
    // person waiting for it.
    it('shows one bar for the current song from start to finish', async () => {
        const song = (extra: Record<string, unknown>) => queueInfo({ queue: [
            { id: 'old', track_name: 'Older', status: 'completed', progress: 9, end_time: 10 },
            { id: 'new', track_name: 'Newer', status: 'completed', progress: 9, end_time: 20 },
            { id: 'next', track_name: 'Next', status: 'queued' },
            { id: 'now', track_name: 'Now', status: 'downloading', progress: 0, total_size: 0, ...extra },
        ] })
        backend.GetDownloadQueue.mockResolvedValue(song({}))
        render(createElement(DownloadQueueView))
        await act(async () => { await vi.advanceTimersByTimeAsync(0) })
        expect(screen.getAllByText(/^(Now|Next|Newer|Older)$/).map((e) => e.textContent)).toEqual(['Now', 'Next', 'Newer', 'Older'])
        for (const [extra, value] of [[{}, '0'], [{ progress: 5, total_size: 10 }, '50'], [{ progress: 10, total_size: 10 }, '100']] as const) {
            backend.GetDownloadQueue.mockResolvedValue(song(extra))
            await act(async () => { await vi.advanceTimersByTimeAsync(400) })
            expect(screen.getByRole('progressbar')).toHaveAttribute('aria-valuenow', value)
            expect(screen.queryByText(/Preparing|resolving|tagging/i)).toBeNull()
        }
    })

    it('retries all failed songs, or all but the ones removed', async () => {
        const row = (id: string, status: string) => ({ id, track_name: id, status, retry_at: 1 })
        backend.GetDownloadQueue.mockResolvedValue(queueInfo({ failed_count: 2, queue: [row('Bad', 'failed'), row('Worse', 'failed'), row('Next', 'queued'), row('Done', 'completed')].map((r) => ({ ...r, progress: 1 })) }))
        render(createElement(DownloadQueueView))
        await act(async () => { await vi.advanceTimersByTimeAsync(0) })
        expect(screen.queryByText(/by itself/)).toBeNull()
        const press = (name: string | RegExp) => act(async () => { fireEvent.click(screen.getByRole('button', { name })); await vi.advanceTimersByTimeAsync(0) })

        await press(/^Retry all \(2\)$/)
        expect(backend.RequeueDownloadItems).toHaveBeenLastCalledWith(['Bad', 'Worse'])
        await press('Retry Bad')
        expect(backend.RequeueDownloadItems).toHaveBeenLastCalledWith(['Bad'])
        expect(screen.queryByRole('button', { name: 'Retry Next' })).toBeNull()

        backend.GetDownloadQueue.mockResolvedValue(queueInfo({ failed_count: 1, queue: [row('Bad', 'failed')] }))
        await press('Remove Worse from the queue')
        expect(backend.RemoveDownloadItems).toHaveBeenLastCalledWith(['Worse'])
        await press(/^Retry all \(1\)$/)
        expect(backend.RequeueDownloadItems).toHaveBeenLastCalledWith(['Bad'])
        // A button on a song does not also select it.
        expect(screen.queryByText(/ selected$/)).toBeNull()
    })

    it('offers the backup while everything waits for the fast source, unless it takes no checks', async () => {
        const secs = Math.floor(T0 / 1000)
        const limits = { hour_used: 120, hour_limit: 120, day_used: 120, day_limit: 0, frees_at: 0, blocked_to: secs + 600, arcod_down: false, pass_until: 0, refused_until: 0, pass_refused: false }
        const waiting = { cooldown: true, cooldown_secs: 600, cooldown_message: 'The fast source has reached its hourly limit.' }
        backend.GetDownloadQueue.mockResolvedValue(queueInfo({ ...waiting, limits }))
        render(createElement(DownloadQueueView))
        await act(async () => { await vi.advanceTimersByTimeAsync(1000) })
        expect(screen.getByText('Use the backup now (needs a check)')).toBeInTheDocument()

        backend.GetDownloadQueue.mockResolvedValue(queueInfo({ ...waiting, limits: { ...limits, refused_until: secs + 900 } }))
        await act(async () => { await vi.advanceTimersByTimeAsync(2000) })
        expect(screen.queryByText('Use the backup now (needs a check)')).toBeNull()
    })
})
