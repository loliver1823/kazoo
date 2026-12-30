import { describe, it, expect } from 'vitest'

import { serveDefaultCapabilities, parseCapabilities } from '../serve-mode'

describe('serve-mode capability parsing', () => {
    it('defaults to all-false for null input', () => {
        const caps = parseCapabilities(null)
        for (const v of Object.values(caps)) {
            expect(v).toBe(false)
        }
    })

    it('enables only literal boolean true (not 1, "true", or {})', () => {
        const caps = parseCapabilities({
            folderOpen: true,
            selfUpdate: 1,
            m3uExport: 'true',
            logExport: {},
            imageSelection: true,
        })
        expect(caps.folderOpen).toBe(true)
        expect(caps.selfUpdate).toBe(false)
        expect(caps.m3uExport).toBe(false)
        expect(caps.logExport).toBe(false)
        expect(caps.imageSelection).toBe(true)
    })

    it('ignores unknown keys', () => {
        const caps = parseCapabilities({ folderOpen: true, unknownCap: true })
        expect(caps.folderOpen).toBe(true)
        expect((caps as unknown as Record<string, unknown>).unknownCap).toBeUndefined()
    })

    it('returns all-false for non-object inputs', () => {
        expect(parseCapabilities(undefined)).toEqual(serveDefaultCapabilities)
        expect(parseCapabilities('string')).toEqual(serveDefaultCapabilities)
        expect(parseCapabilities(42)).toEqual(serveDefaultCapabilities)
    })

    it('enables all keys when all are true', () => {
        const all: Record<string, boolean> = {}
        for (const key of Object.keys(serveDefaultCapabilities)) {
            all[key] = true
        }
        const caps = parseCapabilities(all)
        for (const v of Object.values(caps)) {
            expect(v).toBe(true)
        }
    })
})
