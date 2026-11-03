// AUD-030: the title bar's window controls exist only where they work. In
// the desktop app Close quits through the Wails runtime; in browser (serve)
// mode the tab is the window and a browser must never stop the server, so
// Minimize/Maximize/Close are not rendered at all.
import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { render, screen, fireEvent, cleanup } from '@testing-library/react'
import { createElement } from 'react'

const runtime = vi.hoisted(() => ({
    WindowMinimise: vi.fn(),
    WindowToggleMaximise: vi.fn(),
    Quit: vi.fn(),
}))

vi.mock('../../../wailsjs/runtime/runtime', () => runtime)
vi.mock('@/lib/api', () => ({
    fetchCurrentIPInfo: vi.fn().mockRejectedValue(new Error('offline in tests')),
}))
vi.mock('@/lib/settings', () => ({
    getSettings: () => ({ previewVolume: 100 }),
    updateSettings: vi.fn().mockResolvedValue({}),
}))
vi.mock('@/components/TitleBarDownloadStatus', () => ({
    TitleBarDownloadStatus: () => null,
}))

import { TitleBar } from '@/components/TitleBar'

/** The flag the serve-mode shim sets before the app loads. */
const serveFlag = window as unknown as { __kazoo_serve_mode?: boolean }

beforeEach(() => {
    delete serveFlag.__kazoo_serve_mode
    vi.clearAllMocks()
})

afterEach(() => {
    cleanup()
    delete serveFlag.__kazoo_serve_mode
})

describe('TitleBar window controls', () => {
    it('desktop: shows Minimize/Maximize/Close and Close quits via the runtime', () => {
        render(createElement(TitleBar))
        expect(screen.getByLabelText('Minimize')).toBeInTheDocument()
        expect(screen.getByLabelText('Maximize')).toBeInTheDocument()
        fireEvent.click(screen.getByLabelText('Close'))
        expect(runtime.Quit).toHaveBeenCalledTimes(1)
    })

    it('serve mode: renders no window controls and never calls Quit', () => {
        serveFlag.__kazoo_serve_mode = true
        const { container } = render(createElement(TitleBar))
        expect(screen.queryByLabelText('Minimize')).toBeNull()
        expect(screen.queryByLabelText('Maximize')).toBeNull()
        expect(screen.queryByLabelText('Close')).toBeNull()
        // Double-clicking the drag strip must not try to maximise either.
        const strip = container.querySelector('.fixed.top-0')
        expect(strip).not.toBeNull()
        fireEvent.doubleClick(strip as Element)
        expect(runtime.WindowToggleMaximise).not.toHaveBeenCalled()
        expect(runtime.Quit).not.toHaveBeenCalled()
    })
})
