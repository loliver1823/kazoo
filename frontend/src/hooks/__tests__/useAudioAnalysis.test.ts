import { act, renderHook } from '@testing-library/react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

import { arrayBufferToBase64, flacHeader } from '@/testing/flac-fixtures'

// AUD-017, hook level: analysing a path goes ReadFileAsBase64 -> browser
// decode -> (decode failure only) FFmpeg fallback. Limits must be final, and
// the fallback must work although the browser decoder consumed the buffer.

vi.mock('@/lib/toast-with-sound', () => ({
    toastWithSound: { error: vi.fn(), info: vi.fn(), success: vi.fn(), warning: vi.fn() },
}))
vi.mock('@/lib/logger', () => ({
    logger: { info: vi.fn(), success: vi.fn(), error: vi.fn(), warning: vi.fn() },
}))

import { useAudioAnalysis } from '../useAudioAnalysis'

const decodeAudioData = vi.fn()
let audioContextsCreated = 0

class FakeAudioContext {
    constructor() {
        audioContextsCreated++
    }
    decodeAudioData(buffer: ArrayBuffer) {
        return decodeAudioData(buffer)
    }
    close() {
        return Promise.resolve()
    }
}

const app = {
    ReadFileAsBase64: vi.fn<(path: string) => Promise<string>>(),
    DecodeAudioForAnalysis: vi.fn(),
}

function pcm16Base64(samples: number): string {
    const view = new DataView(new ArrayBuffer(samples * 2))
    for (let i = 0; i < samples; i++) view.setInt16(i * 2, Math.round(8000 * Math.sin(i / 7)), true)
    return arrayBufferToBase64(view.buffer)
}

async function analyzePath(path: string) {
    const { result } = renderHook(() => useAudioAnalysis())
    let outcome: Awaited<ReturnType<typeof result.current.analyzeFilePath>> | undefined
    await act(async () => {
        outcome = await result.current.analyzeFilePath(path, { suppressToast: true })
    })
    return outcome!
}

beforeEach(() => {
    audioContextsCreated = 0
    decodeAudioData.mockReset()
    app.ReadFileAsBase64.mockReset()
    app.DecodeAudioForAnalysis.mockReset()
    vi.stubGlobal('AudioContext', FakeAudioContext)
    ;(window as unknown as { go: unknown }).go = { main: { App: app } }
    localStorage.clear()
})

afterEach(() => {
    delete (window as unknown as { go?: unknown }).go
    vi.unstubAllGlobals()
})

describe('useAudioAnalysis analyzeFilePath (AUD-017)', () => {
    it('falls back to FFmpeg after a browser decode failure that consumed the buffer', async () => {
        app.ReadFileAsBase64.mockResolvedValue(arrayBufferToBase64(
            flacHeader({ sampleRate: 44100, channels: 2, bitsPerSample: 16, totalSamples: 8192 })))
        decodeAudioData.mockImplementation((buffer: ArrayBuffer) => {
            structuredClone(buffer, { transfer: [buffer] }) // detach, as decodeAudioData does
            return Promise.reject(new DOMException('Unable to decode audio data', 'EncodingError'))
        })
        app.DecodeAudioForAnalysis.mockResolvedValue({
            pcm_base64: pcm16Base64(8192),
            sample_rate: 44100,
            channels: 2,
            bits_per_sample: 16,
            duration: 8192 / 44100,
        })

        const outcome = await analyzePath('C:/music/track.flac')
        expect(outcome.error).toBeNull()
        expect(app.DecodeAudioForAnalysis).toHaveBeenCalledWith('C:/music/track.flac')
        expect(outcome.result?.sample_rate).toBe(44100)
        expect(outcome.result?.file_type).toBe('FLAC')
        expect(outcome.result?.spectrum?.time_slices.length).toBeGreaterThan(0)
    })

    it('a too-long file is refused without decoding or the FFmpeg fallback', async () => {
        app.ReadFileAsBase64.mockResolvedValue(arrayBufferToBase64(
            flacHeader({ sampleRate: 192000, channels: 2, bitsPerSample: 24, totalSamples: 200_000_000 })))

        const outcome = await analyzePath('C:/music/long.flac')
        expect(outcome.result).toBeNull()
        expect(outcome.error).toMatch(/too long to analyze/)
        expect(audioContextsCreated).toBe(0)
        expect(app.DecodeAudioForAnalysis).not.toHaveBeenCalled()
    })

    it('reports the backend size refusal without further work', async () => {
        app.ReadFileAsBase64.mockRejectedValue(new Error('audio is too large to analyze: file is 900 MiB (limit 256 MiB)'))

        const outcome = await analyzePath('C:/music/huge.flac')
        expect(outcome.error).toMatch(/too large to analyze/)
        expect(audioContextsCreated).toBe(0)
        expect(app.DecodeAudioForAnalysis).not.toHaveBeenCalled()
    })

    it('reports the backend PCM cap from the FFmpeg fallback', async () => {
        app.ReadFileAsBase64.mockResolvedValue(arrayBufferToBase64(
            flacHeader({ sampleRate: 44100, channels: 2, bitsPerSample: 16, totalSamples: 0 })))
        decodeAudioData.mockRejectedValue(new DOMException('Unable to decode audio data', 'EncodingError'))
        app.DecodeAudioForAnalysis.mockRejectedValue(new Error('audio is too large to analyze: decoded audio exceeds 256 MiB'))

        const outcome = await analyzePath('C:/music/endless.m4a')
        expect(outcome.result).toBeNull()
        expect(outcome.error).toMatch(/decoded audio exceeds 256 MiB/)
    })
})
