import { act, renderHook } from '@testing-library/react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

// AUD-016: preview requests resolve asynchronously; a superseded request must
// never start playback, replace the newer preview, or report its failure.

const mocks = vi.hoisted(() => ({
    getPreviewURL: vi.fn<(trackId: string) => Promise<string>>(),
    createPreviewPlayback: vi.fn(),
    toastError: vi.fn(),
}))

vi.mock('@/../wailsjs/go/main/App', () => ({ GetPreviewURL: mocks.getPreviewURL }))
vi.mock('@/lib/preview-player', () => ({ createPreviewPlayback: mocks.createPreviewPlayback }))
vi.mock('@/lib/preview', () => ({ getPreviewVolume: () => 1 }))
vi.mock('sonner', () => ({ toast: { error: mocks.toastError } }))

import { usePreview } from '../usePreview'

interface Deferred<T> {
    promise: Promise<T>
    resolve: (value: T) => void
    reject: (reason: unknown) => void
}

function deferred<T>(): Deferred<T> {
    let resolve!: (value: T) => void
    let reject!: (reason: unknown) => void
    const promise = new Promise<T>((res, rej) => {
        resolve = res
        reject = rej
    })
    return { promise, resolve, reject }
}

class FakePreviewAudio extends EventTarget {
    playResult: Promise<void> = Promise.resolve()
    play = vi.fn(() => this.playResult)
    constructor(readonly url: string) {
        super()
    }
}

interface FakePlayback {
    audio: FakePreviewAudio
    destroy: ReturnType<typeof vi.fn>
}

let playbacks: FakePlayback[]
let urlRequests: Map<string, Deferred<string>>

function makePlayback(url: string): FakePlayback {
    const playback = { audio: new FakePreviewAudio(url), destroy: vi.fn() }
    playbacks.push(playback)
    return playback
}

function playbackFor(url: string): FakePlayback {
    const found = playbacks.filter((p) => p.audio.url === url)
    expect(found).toHaveLength(1)
    return found[0]
}

// Playbacks that were started and are still alive (not destroyed).
function livePlaying(): FakePlayback[] {
    return playbacks.filter((p) => p.audio.play.mock.calls.length > 0 && p.destroy.mock.calls.length === 0)
}

async function flush() {
    for (let i = 0; i < 5; i++) await Promise.resolve()
}

function setup() {
    const hook = renderHook(() => usePreview())
    // Fire-and-forget, like a button onClick: the request stays in flight
    // until the test resolves its deferred URL/playback.
    const click = async (trackId: string) => {
        await act(async () => {
            void hook.result.current.playPreview(trackId, `Track ${trackId}`)
            await flush()
        })
    }
    const resolveURL = async (trackId: string, url = `https://preview/${trackId}.mp3`) => {
        await act(async () => {
            urlRequests.get(trackId)!.resolve(url)
            await flush()
        })
    }
    const fire = (playback: FakePlayback, type: string) => {
        act(() => {
            playback.audio.dispatchEvent(new Event(type))
        })
    }
    return { hook, click, resolveURL, fire }
}

beforeEach(() => {
    playbacks = []
    urlRequests = new Map()
    mocks.getPreviewURL.mockReset().mockImplementation((trackId: string) => {
        const d = deferred<string>()
        urlRequests.set(trackId, d)
        return d.promise
    })
    mocks.createPreviewPlayback.mockReset().mockImplementation(async (url: string) => makePlayback(url))
    mocks.toastError.mockReset()
    vi.spyOn(console, 'error').mockImplementation(() => {})
})

afterEach(() => {
    vi.restoreAllMocks()
})

describe('usePreview request ownership (AUD-016)', () => {
    it('plays a single preview and reports its state', async () => {
        const { hook, click, resolveURL, fire } = setup()
        await click('A')
        expect(hook.result.current.loadingPreview).toBe('A')

        await resolveURL('A')
        const a = playbackFor('https://preview/A.mp3')
        expect(a.audio.play).toHaveBeenCalledTimes(1)
        fire(a, 'loadeddata')
        expect(hook.result.current.loadingPreview).toBeNull()
        expect(hook.result.current.playingTrack).toBe('A')
    })

    it('reversed resolution: a late response for A never replaces B', async () => {
        const { hook, click, resolveURL, fire } = setup()
        await click('A')
        await click('B')

        await resolveURL('B')
        const b = playbackFor('https://preview/B.mp3')
        fire(b, 'loadeddata')
        expect(hook.result.current.playingTrack).toBe('B')

        await resolveURL('A')
        expect(mocks.createPreviewPlayback).toHaveBeenCalledTimes(1)
        expect(playbacks.some((p) => p.audio.url.endsWith('/A.mp3'))).toBe(false)
        expect(b.destroy).not.toHaveBeenCalled()
        expect(livePlaying()).toEqual([b])
        expect(hook.result.current.playingTrack).toBe('B')
        expect(hook.result.current.loadingPreview).toBeNull()
    })

    it('a playback created after being superseded is destroyed, never played', async () => {
        const creations = new Map<string, Deferred<FakePlayback>>()
        mocks.createPreviewPlayback.mockImplementation((url: string) => {
            const d = deferred<FakePlayback>()
            creations.set(url, d)
            return d.promise
        })
        const { hook, click, resolveURL, fire } = setup()
        await click('A')
        await resolveURL('A') // A is now creating its playback
        await click('B')
        await resolveURL('B')

        const b = makePlayback('https://preview/B.mp3')
        await act(async () => {
            creations.get('https://preview/B.mp3')!.resolve(b)
            await flush()
        })
        fire(b, 'loadeddata')

        const lateA = makePlayback('https://preview/A.mp3')
        await act(async () => {
            creations.get('https://preview/A.mp3')!.resolve(lateA)
            await flush()
        })
        expect(lateA.audio.play).not.toHaveBeenCalled()
        expect(lateA.destroy).toHaveBeenCalled()
        expect(livePlaying()).toEqual([b])
        expect(hook.result.current.playingTrack).toBe('B')
    })

    it('rapid clicks resolving out of order start only the last preview', async () => {
        const { hook, click, resolveURL, fire } = setup()
        for (const id of ['A', 'B', 'C', 'D']) await click(id)
        expect(hook.result.current.loadingPreview).toBe('D')

        for (const id of ['C', 'A', 'D', 'B']) await resolveURL(id)

        expect(mocks.createPreviewPlayback).toHaveBeenCalledTimes(1)
        const d = playbackFor('https://preview/D.mp3')
        fire(d, 'loadeddata')
        expect(livePlaying()).toEqual([d])
        expect(hook.result.current.playingTrack).toBe('D')
        expect(mocks.toastError).not.toHaveBeenCalled()
    })

    it('switching previews destroys the one that was playing', async () => {
        const { hook, click, resolveURL, fire } = setup()
        await click('A')
        await resolveURL('A')
        const a = playbackFor('https://preview/A.mp3')
        fire(a, 'loadeddata')

        await click('B')
        expect(a.destroy).toHaveBeenCalledTimes(1)
        expect(hook.result.current.playingTrack).toBeNull()
        expect(hook.result.current.loadingPreview).toBe('B')
        await resolveURL('B')
        expect(livePlaying()).toEqual([playbackFor('https://preview/B.mp3')])
    })

    it('events from a superseded audio element do not touch state', async () => {
        const { hook, click, resolveURL, fire } = setup()
        await click('A')
        await resolveURL('A')
        const a = playbackFor('https://preview/A.mp3')
        await click('B')

        fire(a, 'loadeddata')
        fire(a, 'error')
        fire(a, 'ended')
        expect(hook.result.current.loadingPreview).toBe('B')
        expect(hook.result.current.playingTrack).toBeNull()
        expect(mocks.toastError).not.toHaveBeenCalled()
    })

    it('a superseded play() rejection does not stop the newer preview', async () => {
        const { hook, click, resolveURL, fire } = setup()
        const playA = deferred<void>()
        mocks.createPreviewPlayback.mockImplementationOnce(async (url: string) => {
            const p = makePlayback(url)
            p.audio.playResult = playA.promise
            return p
        })
        await click('A')
        await resolveURL('A')
        await click('B')
        await resolveURL('B')
        const b = playbackFor('https://preview/B.mp3')
        fire(b, 'loadeddata')

        await act(async () => {
            playA.reject(new DOMException('The play() request was interrupted', 'AbortError'))
            await flush()
        })
        expect(b.destroy).not.toHaveBeenCalled()
        expect(hook.result.current.playingTrack).toBe('B')
        expect(mocks.toastError).not.toHaveBeenCalled()
    })

    it('a stale fetch failure is silent and leaves the newer preview playing', async () => {
        const { hook, click, resolveURL, fire } = setup()
        await click('A')
        await click('B')
        await resolveURL('B')
        const b = playbackFor('https://preview/B.mp3')
        fire(b, 'loadeddata')

        await act(async () => {
            urlRequests.get('A')!.reject(new Error('network down'))
            await flush()
        })
        expect(b.destroy).not.toHaveBeenCalled()
        expect(hook.result.current.playingTrack).toBe('B')
        expect(mocks.toastError).not.toHaveBeenCalled()
    })

    it('a failed fetch for the current request resets state and reports once', async () => {
        const { hook, click } = setup()
        await click('A')
        await act(async () => {
            urlRequests.get('A')!.reject(new Error('network down'))
            await flush()
        })
        expect(hook.result.current.loadingPreview).toBeNull()
        expect(hook.result.current.playingTrack).toBeNull()
        expect(mocks.toastError).toHaveBeenCalledTimes(1)
        expect(mocks.toastError.mock.calls[0][1]).toEqual({ description: 'network down' })
        expect(mocks.createPreviewPlayback).not.toHaveBeenCalled()

        // The slot is free again: the same track can be retried.
        await click('A')
        expect(mocks.getPreviewURL).toHaveBeenCalledTimes(2)
        expect(hook.result.current.loadingPreview).toBe('A')
    })

    it('an empty preview URL reports "not available" without creating playback', async () => {
        const { hook, click, resolveURL } = setup()
        await click('A')
        await resolveURL('A', '')
        expect(mocks.createPreviewPlayback).not.toHaveBeenCalled()
        expect(mocks.toastError).toHaveBeenCalledTimes(1)
        expect(hook.result.current.loadingPreview).toBeNull()
    })

    it('unmount while loading discards the late response', async () => {
        const { hook, click, resolveURL } = setup()
        await click('A')
        hook.unmount()
        await resolveURL('A')
        expect(mocks.createPreviewPlayback).not.toHaveBeenCalled()
        expect(mocks.toastError).not.toHaveBeenCalled()
    })

    it('unmount while playing destroys the playback', async () => {
        const { hook, click, resolveURL, fire } = setup()
        await click('A')
        await resolveURL('A')
        const a = playbackFor('https://preview/A.mp3')
        fire(a, 'loadeddata')
        hook.unmount()
        expect(a.destroy).toHaveBeenCalledTimes(1)
    })

    it('clicking the playing track stops it; clicking the loading track cancels it', async () => {
        const { hook, click, resolveURL, fire } = setup()
        await click('A')
        await resolveURL('A')
        const a = playbackFor('https://preview/A.mp3')
        fire(a, 'loadeddata')

        await click('A')
        expect(a.destroy).toHaveBeenCalledTimes(1)
        expect(hook.result.current.playingTrack).toBeNull()

        await click('B')
        await click('B') // cancel while loading
        expect(hook.result.current.loadingPreview).toBeNull()
        await resolveURL('B')
        expect(playbacks.some((p) => p.audio.url.endsWith('/B.mp3'))).toBe(false)
    })

    it('a preview that ends frees the slot so it can be replayed', async () => {
        const { hook, click, resolveURL, fire } = setup()
        await click('A')
        await resolveURL('A')
        const a = playbackFor('https://preview/A.mp3')
        fire(a, 'loadeddata')
        fire(a, 'ended')
        expect(hook.result.current.playingTrack).toBeNull()
        expect(a.destroy).toHaveBeenCalledTimes(1)

        await click('A')
        expect(mocks.getPreviewURL).toHaveBeenCalledTimes(2)
        expect(hook.result.current.loadingPreview).toBe('A')
    })
})
