// Test fixtures for the audio analyzer.

export interface StreamInfo {
    sampleRate: number
    channels: number
    bitsPerSample: number
    totalSamples: number
}

// Minimal FLAC file: "fLaC" + a STREAMINFO block (no audio frames).
export function flacHeader({ sampleRate, channels, bitsPerSample, totalSamples }: StreamInfo): ArrayBuffer {
    const buf = new Uint8Array(4 + 4 + 34)
    buf.set([0x66, 0x4c, 0x61, 0x43], 0)
    buf.set([0x80, 0, 0, 34], 4) // last-metadata-block flag, type 0, length 34
    const si = buf.subarray(8)
    si[10] = (sampleRate >> 12) & 0xff
    si[11] = (sampleRate >> 4) & 0xff
    si[12] = ((sampleRate & 0x0f) << 4) | (((channels - 1) & 0x07) << 1) | (((bitsPerSample - 1) >> 4) & 0x01)
    si[13] = (((bitsPerSample - 1) & 0x0f) << 4) | (Math.floor(totalSamples / 2 ** 32) & 0x0f)
    new DataView(buf.buffer).setUint32(8 + 14, totalSamples >>> 0, false)
    return buf.buffer
}

export function arrayBufferToBase64(buffer: ArrayBuffer): string {
    const bytes = new Uint8Array(buffer)
    let binary = ''
    for (let i = 0; i < bytes.length; i++) binary += String.fromCharCode(bytes[i])
    return btoa(binary)
}
