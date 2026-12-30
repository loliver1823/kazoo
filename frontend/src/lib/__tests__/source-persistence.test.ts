import { describe, it, expect, vi, beforeEach } from 'vitest'

// AUD-012: the inline source picker saves settings in the background. A
// failed save must be reported and the picker must fall back to the source
// the queue will actually use.
const backend = vi.hoisted(() => ({
    SaveSettings: vi.fn(),
    LoadSettings: vi.fn(),
    SaveFonts: vi.fn(),
    LoadFonts: vi.fn(),
    GetDefaults: vi.fn(),
}))
vi.mock('../../../wailsjs/go/main/App', () => backend)
const toast = vi.hoisted(() => ({ success: vi.fn(), error: vi.fn(), warning: vi.fn(), info: vi.fn() }))
vi.mock('../toast-with-sound', () => ({ toastWithSound: toast }))

beforeEach(() => {
    vi.resetModules()
    localStorage.clear()
    for (const fn of [...Object.values(backend), ...Object.values(toast)]) fn.mockReset()
})

async function flush() {
    for (let i = 0; i < 5; i++) await Promise.resolve()
}

describe('setSource', () => {
    it('rolls back and reports when the save fails', async () => {
        backend.SaveSettings.mockRejectedValue('Access is denied.')
        const source = await import('../source')
        const settings = await import('../settings')
        source.setSource('qobuz')
        await flush()
        await vi.waitFor(() => expect(toast.error).toHaveBeenCalled())
        expect(String(toast.error.mock.calls[0][0])).toMatch(/failed to save download source: access is denied/i)
        expect(settings.getSettings().downloader).toBe('auto')
        // The picker reads `current` through useSource; setting the old
        // value again is a no-op only if it was rolled back.
        backend.SaveSettings.mockClear()
        source.setSource('auto')
        expect(backend.SaveSettings).not.toHaveBeenCalled()
    })

    it('keeps the new source once saved', async () => {
        backend.SaveSettings.mockResolvedValue(undefined)
        const source = await import('../source')
        const settings = await import('../settings')
        source.setSource('tidal')
        await vi.waitFor(() => expect(settings.getSettings().downloader).toBe('tidal'))
        expect(toast.error).not.toHaveBeenCalled()
    })
})
