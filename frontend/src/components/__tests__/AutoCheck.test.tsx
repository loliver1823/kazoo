import { act, render } from '@testing-library/react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

const mocks = vi.hoisted(() => ({ needed: true, worked: false, connected: true, atPC: false, start: vi.fn() }))
vi.mock('@/hooks/useDownloadProgress', () => ({ useDownloadProgress: () => ({ needs_person: mocks.needed, pass_worked: mocks.worked }) }))
vi.mock('../../../wailsjs/go/main/App', () => ({
    HomeStatus: () => Promise.resolve({ connected: mocks.connected }),
    SomeoneAtPC: () => Promise.resolve(mocks.atPC),
    StartVerification: () => { mocks.start(); return Promise.resolve() },
}))
vi.mock('@/lib/toast-with-sound', () => ({ toastWithSound: { info: vi.fn() } }))

import { AutoCheck } from '../AutoCheck'
import { AFTER_PASSED, AFTER_UNFINISHED, noteCheck } from '@/lib/auto-check'

let focused = true
const move = () => window.dispatchEvent(new Event('pointermove'))
const wait = (ms: number) => act(() => vi.advanceTimersByTimeAsync(ms))
const waitActive = async (ms: number) => {
    for (let left = ms; left > 0; left -= 30_000) { move(); await wait(Math.min(left, 30_000)) }
}

describe('AutoCheck', () => {
    beforeEach(() => {
        vi.useFakeTimers()
        localStorage.clear()
        mocks.needed = mocks.connected = focused = true
        mocks.worked = mocks.atPC = false
        mocks.start.mockClear()
        vi.spyOn(document, 'hasFocus').mockImplementation(() => focused)
    })
    afterEach(() => { vi.useRealTimers(); vi.restoreAllMocks() })

    it('opens once while someone uses Kazoo, and again an hour later if it was left', async () => {
        render(<AutoCheck />)
        await waitActive(AFTER_UNFINISHED - 60_000)
        expect(mocks.start).toHaveBeenCalledTimes(1)
        await waitActive(120_000)
        expect(mocks.start).toHaveBeenCalledTimes(2)
    })

    it('waits until someone is there', async () => {
        render(<AutoCheck />)
        await wait(10_000)
        expect(mocks.start).not.toHaveBeenCalled()
        focused = false
        await waitActive(60_000)
        expect(mocks.start).not.toHaveBeenCalled()
        focused = true
        move()
        await wait(1_500)
        expect(mocks.start).toHaveBeenCalledTimes(1)
    })

    it('does not open another one right after a check that passed', async () => {
        noteCheck(true)
        render(<AutoCheck />)
        await waitActive(AFTER_PASSED - 30_000)
        expect(mocks.start).not.toHaveBeenCalled()
        await waitActive(60_000)
        expect(mocks.start).toHaveBeenCalledTimes(1)
    })

    it('opens the next one at once after a check that brought songs', async () => {
        noteCheck(true)
        mocks.worked = true
        render(<AutoCheck />)
        await waitActive(2_000)
        expect(mocks.start).toHaveBeenCalledTimes(1)
    })

    it('opens while another program is used, but only once', async () => {
        focused = false
        mocks.atPC = true
        mocks.worked = true
        render(<AutoCheck />)
        await wait(1_500)
        expect(mocks.start).toHaveBeenCalledTimes(1)
        noteCheck(false) // left alone
        await wait(AFTER_UNFINISHED - 60_000)
        expect(mocks.start).toHaveBeenCalledTimes(1)
    })

    it('stays quiet when no song needs it or without a home library', async () => {
        mocks.needed = false
        const { unmount } = render(<AutoCheck />)
        await waitActive(60_000)
        unmount()
        mocks.needed = true
        mocks.connected = false
        render(<AutoCheck />)
        await waitActive(60_000)
        expect(mocks.start).not.toHaveBeenCalled()
    })
})
