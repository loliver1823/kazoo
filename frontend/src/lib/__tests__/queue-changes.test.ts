import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'

const app = vi.hoisted(() => ({ GetDownloadQueue: vi.fn(), GetDownloadQueueChanges: vi.fn() }))
vi.mock('../../../wailsjs/go/main/App', () => app)

beforeEach(() => { vi.resetModules(); vi.resetAllMocks(); vi.useFakeTimers() })
afterEach(() => { vi.useRealTimers() })

describe('fetchDownloadQueue', () => {
    it('fills in the known list and the progress of the running song', async () => {
        const { fetchDownloadQueue } = await import('@/lib/queue-changes')
        app.GetDownloadQueueChanges.mockResolvedValueOnce({ version: 'v1', queue: [{ id: 'a', progress: 1 }, { id: 'b', progress: 0 }], queued_count: 1 })
        expect((await fetchDownloadQueue()).queue).toHaveLength(2)
        app.GetDownloadQueueChanges.mockResolvedValueOnce({ version: 'v1', unchanged: true, queue: [], active: [{ id: 'a', progress: 5 }], queued_count: 1 })
        const next = await fetchDownloadQueue()
        expect(app.GetDownloadQueueChanges).toHaveBeenLastCalledWith('v1')
        expect(next.queue).toEqual([{ id: 'a', progress: 5 }, { id: 'b', progress: 0 }])
    })

    it('asks an older home library for the whole queue, and tries again later', async () => {
        const { fetchDownloadQueue } = await import('@/lib/queue-changes')
        app.GetDownloadQueueChanges.mockRejectedValueOnce(new Error('unknown method'))
        app.GetDownloadQueue.mockResolvedValue({ queue: [{ id: 'a' }] })
        expect((await fetchDownloadQueue()).queue).toHaveLength(1)
        expect((await fetchDownloadQueue()).queue).toHaveLength(1)
        expect(app.GetDownloadQueueChanges).toHaveBeenCalledTimes(1)
        vi.advanceTimersByTime(5 * 60_000)
        app.GetDownloadQueueChanges.mockResolvedValueOnce({ version: 'v1', queue: [] })
        expect((await fetchDownloadQueue()).queue).toHaveLength(0)
    })
})
