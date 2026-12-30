import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

import { AnalysisSampleCache } from '../analysis-sample-cache'
import {
    AnalysisLimitError,
    AudioDecodeError,
    MAX_ANALYSIS_DECODED_SAMPLES,
    MAX_ANALYSIS_FILE_BYTES,
    analyzeAudioArrayBuffer,
    analyzeAudioFile,
    base64ToArrayBuffer,
    estimateDecodedSamples,
} from '../flac-analysis'
import { flacHeader } from '@/testing/flac-fixtures'

// AUD-017: analysis inputs are refused before they are read or decoded when
// they would exceed the memory bounds, and the per-session sample cache is
// bounded.

function fakeAudioBuffer(length: number, numberOfChannels: number, sampleRate: number) {
    const channel = new Float32Array(Math.min(length, 1 << 16))
    for (let i = 0; i < channel.length; i++) channel[i] = 0.5 * Math.sin(i / 10)
    return {
        length,
        numberOfChannels,
        sampleRate,
        duration: length / sampleRate,
        getChannelData: vi.fn(() => channel),
    }
}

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

beforeEach(() => {
    audioContextsCreated = 0
    decodeAudioData.mockReset()
    vi.stubGlobal('AudioContext', FakeAudioContext)
})

afterEach(() => {
    vi.unstubAllGlobals()
    vi.restoreAllMocks()
})

const SMALL_PARAMS = { fftSize: 256, windowFunction: 'hann' } as const

describe('analysis input bounds (AUD-017)', () => {
    it('refuses an oversized File before reading it', async () => {
        const arrayBuffer = vi.fn()
        const file = { name: 'huge.flac', size: MAX_ANALYSIS_FILE_BYTES + 1, arrayBuffer } as unknown as File
        await expect(analyzeAudioFile(file)).rejects.toBeInstanceOf(AnalysisLimitError)
        expect(arrayBuffer).not.toHaveBeenCalled()
    })

    it('refuses audio whose headers declare too many samples, before decoding', async () => {
        // 200M frames of 192 kHz stereo (about 17 min) = 400M decoded samples.
        const arrayBuffer = flacHeader({ sampleRate: 192000, channels: 2, bitsPerSample: 24, totalSamples: 200_000_000 })
        const input = { fileName: 'long.flac', fileSize: arrayBuffer.byteLength, arrayBuffer }
        await expect(analyzeAudioArrayBuffer(input, SMALL_PARAMS)).rejects.toThrow(/too long to analyze/)
        expect(audioContextsCreated).toBe(0)
        expect(decodeAudioData).not.toHaveBeenCalled()
    })

    it('decodes in-budget audio without copying the input buffer', async () => {
        const arrayBuffer = flacHeader({ sampleRate: 44100, channels: 2, bitsPerSample: 16, totalSamples: 8192 })
        const decoded = fakeAudioBuffer(8192, 2, 44100)
        decodeAudioData.mockResolvedValue(decoded)
        const input = { fileName: 'ok.flac', fileSize: arrayBuffer.byteLength, arrayBuffer }

        const payload = await analyzeAudioArrayBuffer(input, SMALL_PARAMS)
        expect(decodeAudioData).toHaveBeenCalledTimes(1)
        expect(decodeAudioData.mock.calls[0][0]).toBe(arrayBuffer)
        expect(payload.result.sample_rate).toBe(44100)
        expect(payload.result.channels).toBe(2)
        expect(payload.result.total_samples).toBe(8192)
        expect(payload.result.spectrum?.time_slices.length).toBeGreaterThan(0)
    })

    it('refuses oversized decoded output when the headers did not declare a length', async () => {
        const arrayBuffer = flacHeader({ sampleRate: 44100, channels: 2, bitsPerSample: 16, totalSamples: 0 })
        const decoded = fakeAudioBuffer(MAX_ANALYSIS_DECODED_SAMPLES / 2 + 1, 2, 44100)
        decodeAudioData.mockResolvedValue(decoded)
        const input = { fileName: 'nolength.flac', fileSize: arrayBuffer.byteLength, arrayBuffer }

        await expect(analyzeAudioArrayBuffer(input, SMALL_PARAMS)).rejects.toBeInstanceOf(AnalysisLimitError)
        expect(decoded.getChannelData).not.toHaveBeenCalled()
    })

    it('wraps browser decode failures with the metadata parsed beforehand', async () => {
        const arrayBuffer = flacHeader({ sampleRate: 96000, channels: 2, bitsPerSample: 24, totalSamples: 96000 })
        decodeAudioData.mockRejectedValue(new DOMException('Unable to decode audio data', 'EncodingError'))
        const input = { fileName: 'alac.m4a.flac', fileSize: arrayBuffer.byteLength, arrayBuffer }

        const error = await analyzeAudioArrayBuffer(input, SMALL_PARAMS).catch((e: unknown) => e)
        expect(error).toBeInstanceOf(AudioDecodeError)
        const decodeError = error as AudioDecodeError
        expect(decodeError.metadata.sampleRate).toBe(96000)
        expect(decodeError.metadata.channels).toBe(2)
        expect(decodeError.message).toMatch(/Unable to decode audio data/)
    })

    it('limit errors are not decode failures (no FFmpeg fallback)', () => {
        const limit = new AnalysisLimitError('Audio is too long to analyze')
        expect(limit).not.toBeInstanceOf(AudioDecodeError)
    })

    it('estimateDecodedSamples uses total samples, then duration, else unknown', () => {
        const base = { fileType: 'FLAC' as const, bitsPerSample: 16 }
        expect(estimateDecodedSamples({ ...base, sampleRate: 44100, channels: 2, totalSamples: 1000, duration: 0 })).toBe(2000)
        expect(estimateDecodedSamples({ ...base, sampleRate: 48000, channels: 1, totalSamples: 0, duration: 2 })).toBe(96000)
        expect(estimateDecodedSamples({ ...base, sampleRate: 48000, channels: 2, totalSamples: 0, duration: 0 })).toBe(0)
    })
})

describe('base64ToArrayBuffer', () => {
    it('round-trips data and accepts a data-URL prefix', async () => {
        const bytes = Uint8Array.from({ length: 300 }, (_, i) => (i * 13) & 0xff)
        const b64 = btoa(String.fromCharCode(...bytes))
        expect(new Uint8Array(await base64ToArrayBuffer(b64))).toEqual(bytes)
        expect(new Uint8Array(await base64ToArrayBuffer(`data:audio/flac;base64,${b64}`))).toEqual(bytes)
    })

    it('refuses a payload over the limit before allocating or decoding', async () => {
        const atobSpy = vi.spyOn(globalThis, 'atob')
        const b64 = btoa('x'.repeat(1025))
        await expect(base64ToArrayBuffer(b64, undefined, 1024)).rejects.toBeInstanceOf(AnalysisLimitError)
        expect(atobSpy).not.toHaveBeenCalled()
    })

    it('stops when cancelled', async () => {
        await expect(base64ToArrayBuffer(btoa('abc'), () => true)).rejects.toThrow('Analysis cancelled')
    })
})

describe('AnalysisSampleCache', () => {
    const samples = (n: number) => new Float32Array(n) // 4n bytes

    it('evicts least recently used entries past the byte budget', () => {
        const cache = new AnalysisSampleCache(4 * 300)
        cache.set('a', samples(100))
        cache.set('b', samples(100))
        cache.set('c', samples(100))
        expect(cache.totalBytes).toBe(1200)

        cache.get('a') // a is now most recent; b is the oldest
        cache.set('d', samples(100))
        expect(cache.has('b')).toBe(false)
        expect(cache.has('a')).toBe(true)
        expect(cache.has('c')).toBe(true)
        expect(cache.has('d')).toBe(true)
        expect(cache.totalBytes).toBe(1200)
    })

    it('keeps the newest entry even when it alone exceeds the budget', () => {
        const cache = new AnalysisSampleCache(4 * 100)
        cache.set('a', samples(50))
        cache.set('big', samples(500))
        expect(cache.has('a')).toBe(false)
        expect(cache.get('big')?.length).toBe(500)
        expect(cache.totalBytes).toBe(2000)
    })

    it('replacing, deleting and clearing keep the byte count exact', () => {
        const cache = new AnalysisSampleCache(1 << 20)
        cache.set('a', samples(10))
        cache.set('a', samples(20))
        expect(cache.totalBytes).toBe(80)
        cache.set('b', samples(5))
        cache.delete('a')
        expect(cache.totalBytes).toBe(20)
        cache.delete('missing')
        cache.clear()
        expect(cache.totalBytes).toBe(0)
        expect(cache.get('b')).toBeNull()
    })
})
