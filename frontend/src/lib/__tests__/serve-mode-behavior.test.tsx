import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { render, screen, act } from '@testing-library/react'
import { createElement, type ReactNode } from 'react'

import {
    ServeCapabilitiesContext,
    ServeCapabilitiesProvider,
    useServeCapabilities,
    serveDefaultCapabilities,
    type ServeCapabilities,
} from '../serve-mode'

// Production components under test — imported from their actual modules.
// If the capability checks are removed or inverted in these production files,
// the corresponding tests below fail.
import { ArtEditGate } from '@/components/ArtEditGate'
import { shouldExportM3u, shouldExportLog } from '@/hooks/useDownload'

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

/** Tiny component that dumps capabilities into DOM for assertions. */
function CapsDump() {
    const caps = useServeCapabilities()
    return createElement('pre', { 'data-testid': 'caps' }, JSON.stringify(caps))
}

/** Render children wrapped in the provider. */
function renderWithProvider(children: ReactNode) {
    return render(createElement(ServeCapabilitiesProvider, null, children))
}

// The serve-mode shim's globals, as the tests install them.
const testWindow = window as unknown as {
    __kazoo_serve_mode?: boolean
    go?: { main: { App: Record<string, unknown> } }
}

// ---------------------------------------------------------------------------
// Shared setup / teardown
// ---------------------------------------------------------------------------

beforeEach(() => {
    // Default: not serve mode (desktop)
    delete testWindow.__kazoo_serve_mode
    delete testWindow.go
})

afterEach(() => {
    vi.restoreAllMocks()
})

// ---------------------------------------------------------------------------
// 1. Failed/malformed capability fetch stays locked down
// ---------------------------------------------------------------------------

describe('failed/malformed capability fetch stays locked down', () => {
    it('stays all-false when GetServeCapabilities throws', async () => {
        ;testWindow.__kazoo_serve_mode = true
        ;testWindow.go = {
            main: {
                App: {
                    GetServeCapabilities: vi.fn().mockRejectedValue(new Error('network down')),
                },
            },
        }

        await act(async () => {
            renderWithProvider(createElement(CapsDump))
        })

        const caps: ServeCapabilities = JSON.parse(screen.getByTestId('caps').textContent!)
        for (const v of Object.values(caps)) {
            expect(v).toBe(false)
        }
    })

    it('stays all-false when GetServeCapabilities returns garbage', async () => {
        ;testWindow.__kazoo_serve_mode = true
        ;testWindow.go = {
            main: {
                App: {
                    GetServeCapabilities: vi.fn().mockResolvedValue('not-an-object'),
                },
            },
        }

        await act(async () => {
            renderWithProvider(createElement(CapsDump))
        })

        const caps: ServeCapabilities = JSON.parse(screen.getByTestId('caps').textContent!)
        for (const v of Object.values(caps)) {
            expect(v).toBe(false)
        }
    })
})

// ---------------------------------------------------------------------------
// 2. ArtEditGate — production component used by ArtSection
//    Tests render the REAL ArtEditGate from @/components/ArtEditGate.
//    If the imageSelection check is removed or inverted in the production
//    component, these tests fail.
// ---------------------------------------------------------------------------

describe('ArtEditGate production component', () => {
    it('hides children when imageSelection is false', () => {
        const caps: ServeCapabilities = { ...serveDefaultCapabilities } // all false

        render(
            createElement(ServeCapabilitiesContext.Provider, { value: caps },
                createElement(ArtEditGate, null,
                    createElement('input', { placeholder: 'Local path or image URL…' }),
                    createElement('button', null, 'Load'),
                    createElement('button', null, 'Browse'),
                    createElement('button', null, 'Find online'),
                ),
            ),
        )

        expect(screen.queryByPlaceholderText('Local path or image URL…')).toBeNull()
        expect(screen.queryByText('Load')).toBeNull()
        expect(screen.queryByText('Browse')).toBeNull()
        expect(screen.queryByText('Find online')).toBeNull()
    })

    it('shows children when imageSelection is true', () => {
        const caps: ServeCapabilities = { ...serveDefaultCapabilities, imageSelection: true }

        render(
            createElement(ServeCapabilitiesContext.Provider, { value: caps },
                createElement(ArtEditGate, null,
                    createElement('input', { placeholder: 'Local path or image URL…' }),
                    createElement('button', null, 'Load'),
                    createElement('button', null, 'Browse'),
                    createElement('button', null, 'Find online'),
                ),
            ),
        )

        expect(screen.getByPlaceholderText('Local path or image URL…')).toBeInTheDocument()
        expect(screen.getByText('Load')).toBeInTheDocument()
        expect(screen.getByText('Browse')).toBeInTheDocument()
        expect(screen.getByText('Find online')).toBeInTheDocument()
    })
})

// ---------------------------------------------------------------------------
// 3. shouldExportM3u / shouldExportLog — production functions from useDownload
//    These are the actual gating predicates used by finishBatchExtras.
//    Removing or inverting them in useDownload.ts fails these tests.
// ---------------------------------------------------------------------------

describe('shouldExportM3u / shouldExportLog production functions', () => {
    it('blocks M3U export when capability is false', () => {
        const caps: ServeCapabilities = { ...serveDefaultCapabilities }
        expect(shouldExportM3u(caps, true, 5)).toBe(false)
    })

    it('allows M3U export when capability, setting, and paths are all present', () => {
        const caps: ServeCapabilities = { ...serveDefaultCapabilities, m3uExport: true }
        expect(shouldExportM3u(caps, true, 5)).toBe(true)
    })

    it('blocks M3U export when setting is off even if capability is true', () => {
        const caps: ServeCapabilities = { ...serveDefaultCapabilities, m3uExport: true }
        expect(shouldExportM3u(caps, false, 5)).toBe(false)
    })

    it('blocks M3U export when path count is zero', () => {
        const caps: ServeCapabilities = { ...serveDefaultCapabilities, m3uExport: true }
        expect(shouldExportM3u(caps, true, 0)).toBe(false)
    })

    it('blocks log export when capability is false', () => {
        const caps: ServeCapabilities = { ...serveDefaultCapabilities }
        expect(shouldExportLog(caps, true, 3)).toBe(false)
    })

    it('allows log export when capability, setting, and failures are all present', () => {
        const caps: ServeCapabilities = { ...serveDefaultCapabilities, logExport: true }
        expect(shouldExportLog(caps, true, 3)).toBe(true)
    })

    it('m3uExport true + logExport false: M3U exported, log blocked', () => {
        const caps: ServeCapabilities = { ...serveDefaultCapabilities, m3uExport: true }
        expect(shouldExportM3u(caps, true, 5)).toBe(true)
        expect(shouldExportLog(caps, true, 3)).toBe(false)
    })
})

// ---------------------------------------------------------------------------
// 4. Context default is unconditionally fail-closed
// ---------------------------------------------------------------------------

describe('context default and provider topology', () => {
    it('bare context default is serveDefaultCapabilities (all-false)', () => {
        // Without any provider, useServeCapabilities returns the context
        // default — which must be all-false (deny-by-default). This is the
        // regression guard: if the provider is ever accidentally removed from
        // the component tree, capabilities stay locked down.
        render(createElement(CapsDump))

        const caps: ServeCapabilities = JSON.parse(screen.getByTestId('caps').textContent!)
        for (const v of Object.values(caps)) {
            expect(v).toBe(false)
        }
    })

    it('provider selects desktop capabilities when not in serve mode', () => {
        // Not serve mode → provider initializes with desktopCapabilities (all-true).
        render(createElement(ServeCapabilitiesProvider, null, createElement(CapsDump)))

        const caps: ServeCapabilities = JSON.parse(screen.getByTestId('caps').textContent!)
        for (const v of Object.values(caps)) {
            expect(v).toBe(true)
        }
    })

    it('provider fetches and applies serve-mode capabilities', async () => {
        ;testWindow.__kazoo_serve_mode = true
        ;testWindow.go = {
            main: {
                App: {
                    GetServeCapabilities: vi.fn().mockResolvedValue({
                        m3uExport: true,
                        logExport: true,
                        imageSelection: true,
                    }),
                },
            },
        }

        await act(async () => {
            renderWithProvider(createElement(CapsDump))
        })

        const caps: ServeCapabilities = JSON.parse(screen.getByTestId('caps').textContent!)
        expect(caps.m3uExport).toBe(true)
        expect(caps.logExport).toBe(true)
        expect(caps.imageSelection).toBe(true)
        // Unlisted capabilities stay false (fail-closed).
        expect(caps.selfUpdate).toBe(false)
        expect(caps.ffmpegInstall).toBe(false)
        expect(caps.nativeDialogs).toBe(false)
        expect(caps.folderOpen).toBe(false)
    })

    it('child under provider in serve mode sees fetched caps, not stale default', async () => {
        ;testWindow.__kazoo_serve_mode = true
        ;testWindow.go = {
            main: {
                App: {
                    GetServeCapabilities: vi.fn().mockResolvedValue({
                        folderOpen: true,
                    }),
                },
            },
        }

        await act(async () => {
            renderWithProvider(createElement(CapsDump))
        })

        const caps: ServeCapabilities = JSON.parse(screen.getByTestId('caps').textContent!)
        expect(caps.folderOpen).toBe(true)
        expect(caps.selfUpdate).toBe(false)
        expect(caps.m3uExport).toBe(false)
    })
})
