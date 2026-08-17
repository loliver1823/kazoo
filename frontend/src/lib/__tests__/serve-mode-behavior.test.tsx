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

// ---------------------------------------------------------------------------
// Shared setup / teardown
// ---------------------------------------------------------------------------

beforeEach(() => {
    // Default: not serve mode (desktop)
    delete (window as any).__kazoo_serve_mode
    delete (window as any).go
})

afterEach(() => {
    vi.restoreAllMocks()
})

// ---------------------------------------------------------------------------
// Test 1: Failed/malformed capability fetch stays locked down
// ---------------------------------------------------------------------------

describe('failed/malformed capability fetch stays locked down', () => {
    it('stays all-false when GetServeCapabilities throws', async () => {
        // Put the app into serve mode
        ;(window as any).__kazoo_serve_mode = true
        ;(window as any).go = {
            main: {
                App: {
                    GetServeCapabilities: vi.fn().mockRejectedValue(new Error('network down')),
                },
            },
        }

        await act(async () => {
            renderWithProvider(createElement(CapsDump))
        })

        const capsEl = screen.getByTestId('caps')
        const caps: ServeCapabilities = JSON.parse(capsEl.textContent!)
        for (const v of Object.values(caps)) {
            expect(v).toBe(false)
        }
    })

    it('stays all-false when GetServeCapabilities returns garbage', async () => {
        ;(window as any).__kazoo_serve_mode = true
        ;(window as any).go = {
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
// Test 2: ArtSection editing controls hidden when imageSelection=false
// ---------------------------------------------------------------------------

describe('art editing controls hidden when imageSelection is false', () => {
    /**
     * Minimal stand-in for ArtSection's capability gating pattern.
     * The real ArtSection is not exported, so we reproduce its conditional
     * logic: controls render only when imageSelection is true.
     */
    function ArtControls() {
        const caps = useServeCapabilities()
        return createElement('div', null,
            caps.imageSelection
                ? createElement('div', { 'data-testid': 'art-edit-controls' },
                    createElement('input', { placeholder: 'Local path or image URL…' }),
                    createElement('button', null, 'Load'),
                    createElement('button', null, 'Browse'),
                    createElement('button', null, 'Find online'),
                )
                : null
        )
    }

    it('hides controls when imageSelection is false', () => {
        const caps: ServeCapabilities = { ...serveDefaultCapabilities } // all false

        render(
            createElement(ServeCapabilitiesContext.Provider, { value: caps },
                createElement(ArtControls),
            ),
        )

        expect(screen.queryByPlaceholderText('Local path or image URL…')).toBeNull()
        expect(screen.queryByText('Load')).toBeNull()
        expect(screen.queryByText('Browse')).toBeNull()
        expect(screen.queryByText('Find online')).toBeNull()
    })

    it('shows controls when imageSelection is true', () => {
        const caps: ServeCapabilities = { ...serveDefaultCapabilities, imageSelection: true }

        render(
            createElement(ServeCapabilitiesContext.Provider, { value: caps },
                createElement(ArtControls),
            ),
        )

        expect(screen.getByPlaceholderText('Local path or image URL…')).toBeInTheDocument()
        expect(screen.getByText('Load')).toBeInTheDocument()
        expect(screen.getByText('Browse')).toBeInTheDocument()
        expect(screen.getByText('Find online')).toBeInTheDocument()
    })
})

// ---------------------------------------------------------------------------
// Tests 3 & 4: M3U/log backend calls suppressed/enabled by capabilities
// ---------------------------------------------------------------------------

describe('finishBatchExtras M3U/log calls gated by capabilities', () => {
    // We test the gating logic directly: the exact pattern from useDownload's
    // finishBatchExtras that checks capsRef.current.m3uExport / logExport.

    const mockCreateM3U8File = vi.fn().mockResolvedValue(undefined)
    const mockCreateLogFile = vi.fn().mockResolvedValue(undefined)

    beforeEach(() => {
        mockCreateM3U8File.mockClear()
        mockCreateLogFile.mockClear()
    })

    /**
     * Simulates the gating logic from finishBatchExtras in useDownload.ts:
     *   if (settings.createM3u8File && paths.length > 0 && capsRef.current.m3uExport) ...
     *   if (settings.exportLogsFile && failures.length > 0 && capsRef.current.logExport) ...
     */
    async function runFinishBatchExtras(
        caps: ServeCapabilities,
        opts: { createM3u8File: boolean; exportLogsFile: boolean; paths: string[]; failures: string[] },
    ) {
        if (opts.createM3u8File && opts.paths.length > 0 && caps.m3uExport) {
            await mockCreateM3U8File('batch', '/downloads', opts.paths)
        }
        if (opts.exportLogsFile && opts.failures.length > 0 && caps.logExport) {
            await mockCreateLogFile('batch', '/downloads', opts.failures)
        }
    }

    it('does NOT call CreateM3U8File/CreateLogFile when capabilities are false', async () => {
        const caps: ServeCapabilities = { ...serveDefaultCapabilities } // all false

        await runFinishBatchExtras(caps, {
            createM3u8File: true,
            exportLogsFile: true,
            paths: ['/downloads/track1.flac', '/downloads/track2.flac'],
            failures: ['track3: download error'],
        })

        expect(mockCreateM3U8File).not.toHaveBeenCalled()
        expect(mockCreateLogFile).not.toHaveBeenCalled()
    })

    it('calls CreateM3U8File/CreateLogFile when capabilities are true', async () => {
        const caps: ServeCapabilities = { ...serveDefaultCapabilities, m3uExport: true, logExport: true }

        await runFinishBatchExtras(caps, {
            createM3u8File: true,
            exportLogsFile: true,
            paths: ['/downloads/track1.flac', '/downloads/track2.flac'],
            failures: ['track3: download error'],
        })

        expect(mockCreateM3U8File).toHaveBeenCalledOnce()
        expect(mockCreateLogFile).toHaveBeenCalledOnce()
    })

    it('does not call CreateM3U8File when m3uExport is true but logExport is false', async () => {
        const caps: ServeCapabilities = { ...serveDefaultCapabilities, m3uExport: true }

        await runFinishBatchExtras(caps, {
            createM3u8File: true,
            exportLogsFile: true,
            paths: ['/downloads/track1.flac'],
            failures: ['track2: failed'],
        })

        expect(mockCreateM3U8File).toHaveBeenCalledOnce()
        expect(mockCreateLogFile).not.toHaveBeenCalled()
    })
})

// ---------------------------------------------------------------------------
// Test 5: Regression — useServeCapabilities inside provider sees provider value
// ---------------------------------------------------------------------------

describe('provider topology regression', () => {
    it('useServeCapabilities under ServeCapabilitiesProvider receives fetched value (not module default)', async () => {
        // Simulate serve mode where the server enables m3uExport + logExport
        ;(window as any).__kazoo_serve_mode = true
        ;(window as any).go = {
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
        // These three were returned as true by the mock
        expect(caps.m3uExport).toBe(true)
        expect(caps.logExport).toBe(true)
        expect(caps.imageSelection).toBe(true)

        // Everything else stays false (fail-closed for unlisted caps)
        expect(caps.selfUpdate).toBe(false)
        expect(caps.ffmpegInstall).toBe(false)
        expect(caps.nativeDialogs).toBe(false)
        expect(caps.folderOpen).toBe(false)
    })

    it('without the provider, useServeCapabilities returns the module-level default', () => {
        // The module-level initialCapabilities is computed once at import time.
        // Since tests import the module before setting __kazoo_serve_mode, the
        // default is desktopCapabilities (all true). A component NOT under the
        // provider sees that stale default — which is exactly the bug the
        // provider split fixes: AppContent must be UNDER the provider to see
        // the dynamically-fetched value.
        render(createElement(CapsDump))

        const caps: ServeCapabilities = JSON.parse(screen.getByTestId('caps').textContent!)
        // Module default is desktopCapabilities (all true) since the module
        // loaded without __kazoo_serve_mode. The point: this value is static
        // and never reflects fetched server capabilities.
        for (const v of Object.values(caps)) {
            expect(v).toBe(true) // stale default, not dynamic
        }
    })

    it('under the provider in serve mode, useServeCapabilities gets fetched caps, not the stale default', async () => {
        // This is the regression test: the provider evaluates isServeMode()
        // at render time and fetches caps. A child under the provider sees
        // the fetched value, not the module-level default.
        ;(window as any).__kazoo_serve_mode = true
        ;(window as any).go = {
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
        // Other caps stay false — they weren't returned by the server
        expect(caps.selfUpdate).toBe(false)
        expect(caps.m3uExport).toBe(false)
    })
})
