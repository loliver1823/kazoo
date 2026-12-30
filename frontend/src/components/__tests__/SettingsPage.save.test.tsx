import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { render, screen, fireEvent, waitFor, act } from '@testing-library/react'
import { createElement } from 'react'

// AUD-012: when the backend cannot write config.json, Settings must show
// an error and keep the edits unsaved — never "Settings saved".
const toast = vi.hoisted(() => ({
    success: vi.fn(),
    error: vi.fn(),
    warning: vi.fn(),
    info: vi.fn(),
}))
vi.mock('@/lib/toast-with-sound', () => ({ toastWithSound: toast }))

// A fresh module graph per test, so the settings cache never leaks between
// the failure and success cases.
async function loadPage() {
    vi.resetModules()
    const { SettingsPage } = await import('@/components/SettingsPage')
    const settings = await import('@/lib/settings')
    return { SettingsPage, ...settings }
}

// The Wails bridge lives on window.go; jsdom has no matchMedia.
type TestWindow = { go?: unknown; matchMedia: typeof window.matchMedia }
const testWindow = window as unknown as TestWindow

// Every bound Go method resolves to null unless a test overrides it.
let goApp: Record<string, ReturnType<typeof vi.fn>>
function installBackend() {
    goApp = {}
    const app = new Proxy(goApp, {
        get(target, prop: string) {
            if (!(prop in target)) target[prop] = vi.fn().mockResolvedValue(null)
            return target[prop]
        },
    })
    testWindow.go = { main: { App: app } }
}

beforeEach(() => {
    installBackend()
    localStorage.clear()
    // A saved download path keeps the page from saving defaults on mount.
    localStorage.setItem('kazoo-settings', JSON.stringify({ downloadPath: 'D:\\Music' }))
    testWindow.matchMedia = vi.fn().mockReturnValue({
        matches: false,
        addEventListener: vi.fn(),
        removeEventListener: vi.fn(),
    }) as unknown as typeof window.matchMedia
    for (const fn of Object.values(toast)) fn.mockReset()
})

afterEach(() => {
    delete testWindow.go
    vi.restoreAllMocks()
})

async function renderAndEdit(onUnsavedChangesChange: (dirty: boolean) => void) {
    const page = await loadPage()
    render(createElement(page.SettingsPage, { onUnsavedChangesChange }))
    // Edit a setting: Files & Naming tab -> filename template input.
    fireEvent.click(screen.getByRole('button', { name: /files & naming/i }))
    const inputs = await screen.findAllByDisplayValue(page.DEFAULT_SETTINGS.filenameTemplate)
    fireEvent.change(inputs[0], { target: { value: '{title} - {artist}' } })
    await waitFor(() => expect(onUnsavedChangesChange).toHaveBeenLastCalledWith(true))
    return page
}

describe('SettingsPage save', () => {
    it('reports a failed write and keeps the changes unsaved', async () => {
        const onDirty = vi.fn()
        const { DEFAULT_SETTINGS, getSettings } = await renderAndEdit(onDirty)
        goApp.SaveSettings = vi.fn().mockRejectedValue('save settings: replace config.json: Access is denied.')
        const callsBeforeSave = onDirty.mock.calls.length

        await act(async () => {
            fireEvent.click(screen.getByRole('button', { name: /save changes/i }))
        })

        await waitFor(() => expect(toast.error).toHaveBeenCalled())
        expect(String(toast.error.mock.calls[0][0])).toMatch(/failed to save settings: .*access is denied/i)
        expect(toast.success).not.toHaveBeenCalled()
        // Still dirty: the last report is "unsaved", never cleared.
        expect(onDirty).toHaveBeenLastCalledWith(true)
        expect(onDirty.mock.calls.slice(callsBeforeSave)).not.toContainEqual([false])
        // The edit is still in the form, and nothing pretends it was saved.
        expect(screen.getAllByDisplayValue('{title} - {artist}').length).toBeGreaterThan(0)
        expect(getSettings().filenameTemplate).toBe(DEFAULT_SETTINGS.filenameTemplate)
    })

    it('reports success and clears the unsaved state once the write succeeded', async () => {
        const onDirty = vi.fn()
        const { getSettings } = await renderAndEdit(onDirty)
        goApp.SaveSettings = vi.fn().mockResolvedValue(null)

        await act(async () => {
            fireEvent.click(screen.getByRole('button', { name: /save changes/i }))
        })

        await waitFor(() => expect(toast.success).toHaveBeenCalledWith('Settings saved'))
        expect(toast.error).not.toHaveBeenCalled()
        expect(onDirty).toHaveBeenLastCalledWith(false)
        expect(getSettings().filenameTemplate).toBe('{title} - {artist}')
    })
})

describe('SettingsPage without a home library', () => {
    it('shows no Home library tab until someone asks for it', async () => {
        const { SettingsPage } = await loadPage()
        render(createElement(SettingsPage, { onUnsavedChangesChange: vi.fn() }))
        expect(screen.queryByRole('button', { name: 'Home library' })).toBeNull()
        expect(goApp.HomeDiscover).toBeUndefined()

        fireEvent.click(screen.getByRole('button', { name: 'Connect to a home library' }))
        expect(screen.getByRole('button', { name: 'Home library' })).toBeTruthy()

        fireEvent.click(screen.getByRole('button', { name: 'General' }))
        expect(screen.queryByRole('button', { name: 'Home library' })).toBeNull()
    })
})
