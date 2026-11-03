import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

vi.mock('@/lib/preview', () => ({
    getPreviewVolume: () => 0.5,
    PREVIEW_VOLUME_CHANGED_EVENT: 'previewVolumeChanged',
}))

import { createPreviewPlayback } from '../preview-player'

class FakeAudio {
    static instances: FakeAudio[] = []
    volume = 1
    pause = vi.fn()
    load = vi.fn()
    removeAttribute = vi.fn()
    constructor(readonly src: string) {
        FakeAudio.instances.push(this)
    }
}

beforeEach(() => {
    FakeAudio.instances = []
    vi.stubGlobal('Audio', FakeAudio)
})

afterEach(() => {
    vi.unstubAllGlobals()
})

describe('createPreviewPlayback', () => {
    it('destroy is idempotent and detaches volume listeners', async () => {
        const playback = await createPreviewPlayback('https://preview/a.mp3', 0.25)
        const audio = FakeAudio.instances[0]
        expect(audio.volume).toBe(0.25)

        window.dispatchEvent(new CustomEvent('previewVolumeChanged', { detail: 80 }))
        expect(audio.volume).toBe(0.8)

        playback.destroy()
        playback.destroy()
        expect(audio.pause).toHaveBeenCalledTimes(1)
        expect(audio.removeAttribute).toHaveBeenCalledTimes(1)
        expect(audio.load).toHaveBeenCalledTimes(1)

        window.dispatchEvent(new CustomEvent('previewVolumeChanged', { detail: 10 }))
        window.dispatchEvent(new Event('settingsUpdated'))
        expect(audio.volume).toBe(0.8)
    })
})
