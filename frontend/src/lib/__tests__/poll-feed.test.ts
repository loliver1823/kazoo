import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { createPollFeed, keepSet, keepUnchanged } from '@/lib/poll-feed'

type Value = { busy: boolean; queue: { id: string; status: string }[] }

beforeEach(() => { vi.useFakeTimers() })
afterEach(() => { vi.useRealTimers() })

describe('keepUnchanged', () => {
    it('returns the old object when nothing changed', () => {
        const before = { a: 1, queue: [{ id: '1', status: 'queued' }] }
        expect(keepUnchanged(before, { a: 1, queue: [{ id: '1', status: 'queued' }] })).toBe(before)
    })

    it('replaces only the songs that changed, also when they move', () => {
        const before = [{ id: '1', status: 'queued' }, { id: '2', status: 'queued' }, { id: '3', status: 'queued' }]
        const after = keepUnchanged(before, [{ id: '2', status: 'downloading' }, { id: '3', status: 'queued' }])
        expect(after).toEqual([{ id: '2', status: 'downloading' }, { id: '3', status: 'queued' }])
        expect(after).not.toBe(before)
        expect(after[1]).toBe(before[2])
    })

    it('notices a removed field and a changed order', () => {
        const before: { a: number; note?: string } = { a: 1, note: 'x' }
        expect(keepUnchanged(before, { a: 1 })).toEqual({ a: 1 })
        const list = [{ id: '1' }, { id: '2' }]
        expect(keepUnchanged(list, [{ id: '2' }, { id: '1' }])).toEqual([{ id: '2' }, { id: '1' }])
    })
})

describe('keepSet', () => {
    it('keeps the old set only for the same entries', () => {
        const before = new Set(['a', 'b'])
        expect(keepSet(before, new Set(['b', 'a']))).toBe(before)
        expect(keepSet(before, new Set(['a', 'c']))).toEqual(new Set(['a', 'c']))
    })
})

describe('createPollFeed', () => {
    function feedOf(fetch: () => Promise<Value>) {
        return createPollFeed<Value>({ initial: { busy: false, queue: [] }, fetch, delay: (v) => (v.busy ? 500 : 1000), label: 'test' })
    }

    it('asks once for all listeners and tells them only about changes', async () => {
        const fetch = vi.fn(async (): Promise<Value> => ({ busy: true, queue: [{ id: '1', status: 'queued' }] }))
        const feed = feedOf(fetch)
        const first = vi.fn(), second = vi.fn()
        const stopFirst = feed.subscribe(first), stopSecond = feed.subscribe(second)
        await vi.advanceTimersByTimeAsync(0)
        expect(fetch).toHaveBeenCalledTimes(1)
        await vi.advanceTimersByTimeAsync(2000)
        expect(fetch).toHaveBeenCalledTimes(5)
        expect(first).toHaveBeenCalledTimes(1)
        expect(second).toHaveBeenCalledTimes(1)
        stopFirst(); stopSecond()
        await vi.advanceTimersByTimeAsync(5000)
        expect(fetch).toHaveBeenCalledTimes(5)
    })

    it('never lets a slow old answer replace a newer one', async () => {
        const answers: ((v: Value) => void)[] = []
        const feed = feedOf(() => new Promise<Value>((resolve) => { answers.push(resolve) }))
        const stop = feed.subscribe(() => {})
        const refreshed = feed.refresh()
        answers[1]({ busy: false, queue: [{ id: 'new', status: 'queued' }] })
        await refreshed
        answers[0]({ busy: false, queue: [{ id: 'old', status: 'queued' }] })
        await vi.advanceTimersByTimeAsync(0)
        expect(feed.get().queue[0].id).toBe('new')
        stop()
    })

    it('goes on after an error and after no answer at all', async () => {
        const quiet = vi.spyOn(console, 'error').mockImplementation(() => {})
        const fetch = vi.fn<() => Promise<Value>>()
            .mockRejectedValueOnce(new Error('down'))
            .mockImplementationOnce(() => new Promise<Value>(() => {}))
            .mockResolvedValue({ busy: false, queue: [{ id: '1', status: 'queued' }] })
        const feed = feedOf(fetch)
        const stop = feed.subscribe(() => {})
        await vi.advanceTimersByTimeAsync(1000 + 15_000 + 1000)
        expect(feed.get().queue).toHaveLength(1)
        stop()
        quiet.mockRestore()
    })
})
