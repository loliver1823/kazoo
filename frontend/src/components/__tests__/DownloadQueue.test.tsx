// Download queue view: the session timer follows the wall clock on every
// poll, and the paused / waiting banners follow the backend flags.
import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { render, screen, cleanup, act } from '@testing-library/react'
import { createElement } from 'react'

const backend = vi.hoisted(() => ({
    GetDownloadQueue: vi.fn(),
    ClearCompletedDownloads: vi.fn(),
    ClearAllDownloads: vi.fn(),
    ExportFailedDownloads: vi.fn(),
    SetQueuePaused: vi.fn(),
    RemoveDownloadItems: vi.fn(),
    RequeueDownloadItems: vi.fn(),
    ForceStopDownloads: vi.fn(),
}))
vi.mock('../../../wailsjs/go/main/App', () => backend)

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

    it('hides both banners when the queue runs normally', async () => {
        backend.GetDownloadQueue.mockResolvedValue(queueInfo())
        render(createElement(DownloadQueueView))
        await act(async () => { await vi.advanceTimersByTimeAsync(0) })
        expect(screen.queryByText('Queue paused — downloads hold until you resume.')).toBeNull()
        expect(screen.queryByText(/No source can deliver these tracks right now/)).toBeNull()
        expect(screen.getByText('Pause all')).toBeInTheDocument()
    })
})
