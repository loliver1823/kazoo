import { describe, it, expect, vi, beforeEach } from 'vitest'

// AUD-013: legacy filename settings must migrate to the template that names
// files exactly as before. The cases are shared with the Go side
// (backend/config_legacy_filename_test.go), which migrates config.json for
// the queue and the organizer, so both sides provably agree.
const backend = vi.hoisted(() => ({
    SaveSettings: vi.fn(),
    LoadSettings: vi.fn(),
    SaveFonts: vi.fn(),
    LoadFonts: vi.fn(),
    GetDefaults: vi.fn(),
}))
vi.mock('../../../wailsjs/go/main/App', () => backend)

import { toNormalizedSettings, saveSettings, DEFAULT_SETTINGS, FILENAME_PRESETS, type Settings } from '../settings'

interface MigrationCase {
    name: string
    input: Record<string, unknown>
    filenamePreset: string
    filenameTemplate: string
}
const fixtures = import.meta.glob<MigrationCase[]>('../../../../backend/testdata/legacy_filename_migrations.json', { eager: true, import: 'default' })
const cases = Object.values(fixtures)[0]

beforeEach(() => {
    localStorage.clear()
    for (const fn of Object.values(backend)) fn.mockReset()
})

describe('legacy filename migration', () => {
    it('loads the shared cases', () => {
        expect(cases?.length).toBeGreaterThan(5)
    })

    for (const tc of cases ?? []) {
        it(tc.name, () => {
            const out = toNormalizedSettings(tc.input)
            expect(out.filenamePreset).toBe(tc.filenamePreset)
            expect(out.filenameTemplate).toBe(tc.filenameTemplate)
            // A named preset must be the template it names.
            if (out.filenamePreset !== 'custom') {
                expect(FILENAME_PRESETS[out.filenamePreset].template).toBe(out.filenameTemplate)
            }
        })

        it(`${tc.name} (idempotent)`, () => {
            const once = toNormalizedSettings(tc.input)
            const twice = toNormalizedSettings({ ...once })
            expect(twice).toEqual(once)
        })
    }

    it('legacy title-artist is never turned into artist-title', () => {
        const out = toNormalizedSettings({ filenameFormat: 'title-artist' })
        expect(out.filenameTemplate).toBe('{title} - {artist}')
        expect(out.filenameTemplate).not.toBe('{artist} - {title}')
    })

    it('records that the disc-prefix migration ran, so it runs once', () => {
        const out = toNormalizedSettings({ filenameTemplate: '{artist} - {title}' })
        expect(out.filenameTemplate).toBe('{disc}-{track}. {title}')
        expect(out.filenameDiscPrefixMigrated).toBe(true)
    })

    it('saving a deliberately chosen Artist - Title keeps it and persists the flag', async () => {
        backend.SaveSettings.mockResolvedValue(undefined)
        // Settings as the app holds them after the first launch migrated.
        const current: Settings = toNormalizedSettings({ ...DEFAULT_SETTINGS })
        await saveSettings({ ...current, filenamePreset: 'artist-title', filenameTemplate: '{artist} - {title}' })
        const sent = backend.SaveSettings.mock.calls[0][0] as Record<string, unknown>
        expect(sent.filenameTemplate).toBe('{artist} - {title}')
        expect(sent.filenamePreset).toBe('artist-title')
        // Without the flag the backend would migrate it away on next load.
        expect(sent.filenameDiscPrefixMigrated).toBe(true)
    })
})
