import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

// AUD-010: Previous must walk back through playback history. The player is a
// module-level singleton built on two <audio> elements, so each test loads a
// fresh copy of the module against a fake Audio implementation.

class FakeAudio extends EventTarget {
    static instances: FakeAudio[] = []
    src = ''
    preload = ''
    volume = 1
    currentTime = 0
    duration = Number.NaN
    paused = true

    constructor() {
        super()
        FakeAudio.instances.push(this)
    }

    play(): Promise<void> {
        this.paused = false
        this.dispatchEvent(new Event('play'))
        return Promise.resolve()
    }

    pause(): void {
        if (this.paused) return
        this.paused = true
        this.dispatchEvent(new Event('pause'))
    }

    load(): void {}

    removeAttribute(name: string): void {
        if (name === 'src') this.src = ''
    }
}

type PlayerModule = typeof import('../player')
let player: PlayerModule

function track(id: number) {
    return { id, path: `/music/${id}.flac`, title: `T${id}`, artist: 'A', album: 'B', duration: 200, codec: 'flac' }
}

function tracks(...ids: number[]) {
    return ids.map(track)
}

function currentId(): number | undefined {
    const s = player.getPlayerState()
    return s.queue[s.index]?.id
}

// Exactly one element may be playing, and it must be streaming the track the
// state says is current.
function activeEl(): FakeAudio {
    const playing = FakeAudio.instances.filter((a) => !a.paused)
    expect(playing).toHaveLength(1)
    return playing[0]
}

function expectNowPlaying(id: number) {
    expect(currentId()).toBe(id)
    expect(activeEl().src).toBe(`/media/${id}`)
}

// Deterministic Math.random (LCG) so shuffle picks are reproducible.
function seedRandom(seed: number) {
    let x = seed >>> 0
    vi.spyOn(Math, 'random').mockImplementation(() => {
        x = (Math.imul(x, 1664525) + 1013904223) >>> 0
        return x / 2 ** 32
    })
}

beforeEach(async () => {
    vi.resetModules()
    FakeAudio.instances = []
    vi.stubGlobal('Audio', FakeAudio)
    player = await import('../player')
})

afterEach(() => {
    vi.restoreAllMocks()
    vi.unstubAllGlobals()
})

describe('player Previous history (AUD-010)', () => {
    it('repeated Previous walks back through every track instead of toggling', () => {
        player.playQueue(tracks(1, 2, 3, 4))
        player.next()
        player.next()
        player.next()
        expectNowPlaying(4)

        player.prev()
        expectNowPlaying(3)
        player.prev()
        expectNowPlaying(2)
        player.prev()
        expectNowPlaying(1)
        // Start of the queue: Previous restarts the first track.
        player.prev()
        expectNowPlaying(1)
        expect(activeEl().currentTime).toBe(0)
    })

    it('Previous then Next then Previous returns to the same entry', () => {
        player.playQueue(tracks(1, 2, 3))
        player.next()
        player.next()
        player.prev()
        expectNowPlaying(2)
        player.next()
        expectNowPlaying(3)
        player.prev()
        expectNowPlaying(2)
        player.prev()
        expectNowPlaying(1)
    })

    it('Previous past three seconds restarts the track without consuming history', () => {
        player.playQueue(tracks(1, 2, 3))
        player.next()
        expectNowPlaying(2)
        activeEl().currentTime = 42

        player.prev()
        expectNowPlaying(2)
        expect(activeEl().currentTime).toBe(0)

        player.prev()
        expectNowPlaying(1)
    })

    it('shuffle: Previous retraces the exact shuffled order', () => {
        seedRandom(12345)
        player.toggleShuffle()
        player.playQueue(tracks(1, 2, 3, 4, 5, 6, 7, 8))
        const order = [currentId()]
        for (let i = 0; i < 6; i++) {
            player.next()
            order.push(currentId())
        }
        // The shuffled order must not simply be sequential, or the test proves nothing.
        expect(order).not.toEqual([1, 2, 3, 4, 5, 6, 7])

        for (let i = order.length - 2; i >= 0; i--) {
            player.prev()
            expectNowPlaying(order[i] as number)
        }
    })

    it('repeat all: Previous after wrapping returns to the last track', () => {
        player.cycleRepeat()
        expect(player.getPlayerState().repeat).toBe('all')
        player.playQueue(tracks(1, 2, 3))
        player.next()
        player.next()
        player.next()
        expectNowPlaying(1)
        expect(player.getPlayerState().index).toBe(0)

        player.prev()
        expectNowPlaying(3)
        player.prev()
        expectNowPlaying(2)
        player.prev()
        expectNowPlaying(1)
    })

    it('repeat one: restarting on track end adds no history', () => {
        player.cycleRepeat()
        player.cycleRepeat()
        expect(player.getPlayerState().repeat).toBe('one')
        player.playQueue(tracks(1, 2, 3))
        player.next()
        expectNowPlaying(2)

        activeEl().currentTime = 199
        activeEl().dispatchEvent(new Event('ended'))
        expectNowPlaying(2)
        expect(activeEl().currentTime).toBe(0)
        activeEl().dispatchEvent(new Event('ended'))
        expectNowPlaying(2)

        player.prev()
        expectNowPlaying(1)
    })

    it('auto-advance at track end is recorded like Next', () => {
        player.playQueue(tracks(1, 2, 3))
        activeEl().dispatchEvent(new Event('ended'))
        expectNowPlaying(2)
        activeEl().dispatchEvent(new Event('ended'))
        expectNowPlaying(3)
        player.prev()
        expectNowPlaying(2)
        player.prev()
        expectNowPlaying(1)
    })

    it('reordering the queue keeps history pointing at the same entries', () => {
        player.playQueue(tracks(1, 2, 3, 4))
        player.next()
        player.next()
        expectNowPlaying(3)

        // Drag track 1 to the end: [2, 3, 4, 1].
        player.moveInQueue(0, 3)
        expect(player.getPlayerState().queue.map((t) => t.id)).toEqual([2, 3, 4, 1])
        expectNowPlaying(3)

        player.prev()
        expectNowPlaying(2)
        player.prev()
        expectNowPlaying(1)
        expect(player.getPlayerState().index).toBe(3)
    })

    it('removing a queued entry scrubs it from history', () => {
        player.playQueue(tracks(1, 2, 3, 4))
        player.next()
        player.next()
        expectNowPlaying(3)

        player.removeFromQueue(1) // track 2
        expectNowPlaying(3)
        player.prev()
        expectNowPlaying(1)
    })

    it('removing the playing entry does not record it in history', () => {
        player.playQueue(tracks(1, 2, 3, 4))
        player.next()
        player.next()
        player.removeFromQueue(2) // track 3, currently playing
        expectNowPlaying(4)

        player.prev()
        expectNowPlaying(2)
        player.prev()
        expectNowPlaying(1)
    })

    it('a track queued twice is tracked per queue entry', () => {
        player.playQueue(tracks(1, 2, 1, 3))
        player.next()
        player.next()
        player.next()
        expectNowPlaying(3)

        player.prev()
        expect(player.getPlayerState().index).toBe(2)
        player.prev()
        expect(player.getPlayerState().index).toBe(1)
        player.prev()
        expect(player.getPlayerState().index).toBe(0)
    })

    it('jumpTo records the entry it left, and Previous does not bounce back', () => {
        player.playQueue(tracks(1, 2, 3, 4, 5))
        player.jumpTo(3)
        expectNowPlaying(4)

        player.prev()
        expectNowPlaying(1)
        player.prev()
        expectNowPlaying(1)
    })

    it('playQueue starts a fresh history', () => {
        player.playQueue(tracks(1, 2, 3))
        player.next()
        player.next()
        player.playQueue(tracks(7, 8, 9), 1)
        expectNowPlaying(8)

        // No history yet: fall back to the entry before, then restart.
        player.prev()
        expectNowPlaying(7)
        player.prev()
        expectNowPlaying(7)
    })

    it('clearQueue stops both elements and drops history', () => {
        player.playQueue(tracks(1, 2))
        player.next()
        player.clearQueue()
        expect(FakeAudio.instances.every((a) => a.paused)).toBe(true)
        expect(player.getPlayerState().index).toBe(-1)

        player.addToQueue(tracks(5, 6))
        expectNowPlaying(5)
        player.prev()
        expectNowPlaying(5)
    })
})
