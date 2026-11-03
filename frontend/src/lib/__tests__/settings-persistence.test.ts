import { describe, it, expect, vi, beforeEach } from 'vitest'

// AUD-012: a settings save must never look successful when the backend
// failed to write config.json. The Wails bindings are replaced by fakes so
// the test can make the write fail on demand.
const backend = vi.hoisted(() => ({
    SaveSettings: vi.fn(),
    LoadSettings: vi.fn(),
    SaveFonts: vi.fn(),
    LoadFonts: vi.fn(),
    GetDefaults: vi.fn(),
}))
vi.mock('../../../wailsjs/go/main/App', () => backend)

const SETTINGS_KEY = 'kazoo-settings'

async function freshSettingsModule() {
    vi.resetModules()
    return await import('../settings')
}

beforeEach(() => {
    localStorage.clear()
    for (const fn of Object.values(backend)) fn.mockReset()
    backend.LoadFonts.mockResolvedValue([])
    backend.SaveFonts.mockResolvedValue(undefined)
    backend.GetDefaults.mockResolvedValue({ downloadPath: 'C:\\Users\\test\\Music' })
})

describe('saveSettings', () => {
    it('updates cache, boot copy and listeners only after the backend wrote', async () => {
        const settings = await freshSettingsModule()
        backend.SaveSettings.mockResolvedValue(undefined)
        const events: unknown[] = []
        const onUpdate = (e: Event) => events.push((e as CustomEvent).detail)
        window.addEventListener('settingsUpdated', onUpdate)
        try {
            await settings.saveSettings({ ...settings.DEFAULT_SETTINGS, downloadPath: 'D:\\Music', previewVolume: 40 })
        } finally {
            window.removeEventListener('settingsUpdated', onUpdate)
        }
        expect(backend.SaveSettings).toHaveBeenCalledTimes(1)
        const sent = backend.SaveSettings.mock.calls[0][0] as Record<string, unknown>
        expect(sent.downloadPath).toBe('D:\\Music')
        expect('customFonts' in sent).toBe(false)
        expect(settings.getSettings().downloadPath).toBe('D:\\Music')
        expect(JSON.parse(localStorage.getItem(SETTINGS_KEY) || '{}').previewVolume).toBe(40)
        expect(events).toHaveLength(1)
    })

    it('rejects on a failed write and leaves every copy as it was', async () => {
        const settings = await freshSettingsModule()
        backend.SaveSettings.mockResolvedValueOnce(undefined)
        await settings.saveSettings({ ...settings.DEFAULT_SETTINGS, downloadPath: 'D:\\Before' })
        const bootCopy = localStorage.getItem(SETTINGS_KEY)

        backend.SaveSettings.mockRejectedValueOnce('save settings: replace config.json: Access is denied.')
        const events: unknown[] = []
        const onUpdate = (e: Event) => events.push(e)
        window.addEventListener('settingsUpdated', onUpdate)
        let caught: unknown
        try {
            await settings.saveSettings({ ...settings.getSettings(), downloadPath: 'D:\\After' })
        } catch (error) {
            caught = error
        } finally {
            window.removeEventListener('settingsUpdated', onUpdate)
        }
        expect(caught).toBeInstanceOf(Error)
        expect(settings.settingsErrorMessage(caught)).toContain('Access is denied')
        expect(settings.getSettings().downloadPath).toBe('D:\\Before')
        expect(localStorage.getItem(SETTINGS_KEY)).toBe(bootCopy)
        expect(events).toHaveLength(0)
    })

    it('updateSettings and resetToDefaultSettings reject instead of reporting success', async () => {
        const settings = await freshSettingsModule()
        backend.SaveSettings.mockRejectedValue('disk full')
        await expect(settings.updateSettings({ previewVolume: 10 })).rejects.toThrow('disk full')
        await expect(settings.resetToDefaultSettings()).rejects.toThrow('disk full')
        expect(settings.getSettings().previewVolume).toBe(settings.DEFAULT_SETTINGS.previewVolume)
    })

    it('getSettingsWithDefaults does not touch the cache when saving the default path fails', async () => {
        const settings = await freshSettingsModule()
        backend.LoadSettings.mockResolvedValue({ filenameTemplate: '{title}' })
        backend.SaveSettings.mockRejectedValue('read-only file system')
        await expect(settings.getSettingsWithDefaults()).rejects.toThrow('read-only file system')
        expect(settings.getSettings().downloadPath).toBe('')
    })

    it('a restart loads exactly what the backend holds', async () => {
        // "Restart": a new module instance with an empty cache, loading what
        // the previous save handed to the backend.
        let first = await freshSettingsModule()
        backend.SaveSettings.mockResolvedValue(undefined)
        await first.saveSettings({ ...first.DEFAULT_SETTINGS, downloadPath: 'D:\\Music', filenameTemplate: '{title} - {artist}', filenamePreset: 'title-artist' })
        const written = backend.SaveSettings.mock.calls.at(-1)![0]

        localStorage.clear()
        first = await freshSettingsModule()
        backend.LoadSettings.mockResolvedValue(written)
        const loaded = await first.loadSettings()
        expect(loaded.downloadPath).toBe('D:\\Music')
        expect(loaded.filenameTemplate).toBe('{title} - {artist}')
        expect(loaded.filenamePreset).toBe('title-artist')
    })
})
