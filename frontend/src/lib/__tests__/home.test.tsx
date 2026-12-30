import { afterEach, beforeEach, describe, expect, it, vi, type Mock } from 'vitest'
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'

type Fn = Mock<(...args: unknown[]) => Promise<unknown>>
type W = { go: { main: { App: Record<string, Fn> } }; runtime: unknown; __kazoo_serve_mode?: boolean }
const w = window as unknown as W

const LOCAL = ['HomeStatus', 'HomeCall', 'HomeConnect', 'HomeDiscover', 'HomeDisconnect', 'GetAppVersion', 'LoadSettings']
let server: Record<string, (...a: unknown[]) => unknown>

function connectedStatus(owner: boolean) {
    return { connected: true, online: true, signedOut: false, name: 'home-nas', os: 'linux', person: { id: 2, name: 'Ann', owner }, localMethods: LOCAL }
}

beforeEach(() => {
    vi.resetModules()
    server = {}
    w.runtime = { EventsOnMultiple: () => () => {}, ClipboardSetText: vi.fn() }
    w.go = { main: { App: {
        HomeStatus: vi.fn().mockResolvedValue({ connected: false, online: false, signedOut: false, localMethods: [] }),
        HomeCall: vi.fn(async (...call: unknown[]) => {
            const [method, args] = call as [string, string]
            if (!server[method]) throw `unknown method "${method}"`
            return JSON.stringify(server[method](...JSON.parse(args)) ?? null)
        }),
        HomeDiscover: vi.fn().mockResolvedValue([{ name: 'home-nas', address: '192.168.0.2:8897', version: '1' }]),
        HomeConnect: vi.fn().mockResolvedValue({}),
        GetAppVersion: vi.fn().mockResolvedValue('1.5.0'),
        GetPlaylists: vi.fn().mockResolvedValue(['local']),
    } } }
})
afterEach(() => { cleanup(); delete w.__kazoo_serve_mode })

describe('routing calls', () => {
    it('leaves the backend alone without a home library', async () => {
        const { initHome, getHome } = await import('@/lib/home')
        await initHome()
        expect(getHome()).toBeNull()
        expect(await w.go.main.App.GetPlaylists()).toEqual(['local'])
    })

    it('sends library calls to the server and keeps local ones here', async () => {
        w.go.main.App.HomeStatus.mockResolvedValue(connectedStatus(true))
        server.GetPlaylists = () => ['shared']
        server.AddTracksToPlaylist = (id, tracks) => [id, tracks]
        const { initHome } = await import('@/lib/home')
        await initHome()
        const app = w.go.main.App
        expect(await app.GetPlaylists()).toEqual(['shared'])
        expect(await app.AddTracksToPlaylist(3, [1, 2])).toEqual([3, [1, 2]])
        expect(await app.GetAppVersion()).toBe('1.5.0')
        // The server's refusal reaches the caller as the plain message.
        await expect(app.Nope()).rejects.toBe('unknown method "Nope"')
    })

    it('builds folder paths the way the server does', async () => {
        w.go.main.App.HomeStatus.mockResolvedValue(connectedStatus(true))
        const { initHome } = await import('@/lib/home')
        await initHome()
        const { getSettings, toNormalizedSettings } = await import('@/lib/settings')
        expect(toNormalizedSettings({ ...getSettings(), operatingSystem: 'Windows' }).operatingSystem).toBe('linux/MacOS')
    })
})

describe('the Home library tab', () => {
    it('connects with the found server and the code', async () => {
        w.go.main.App.HomeConnect.mockRejectedValue('that code is wrong or has expired')
        const { HomeLibraryTab } = await import('@/components/HomeLibraryTab')
        render(<HomeLibraryTab />)
        expect(await screen.findByRole('button', { name: /home-nas/, pressed: true })).toBeTruthy()
        const connect = screen.getByRole('button', { name: 'Connect' }) as HTMLButtonElement
        expect(connect.disabled).toBe(true)
        fireEvent.change(screen.getByLabelText('Code'), { target: { value: 'k7qm 3xpd' } })
        fireEvent.click(connect)
        expect((await screen.findByRole('alert')).textContent).toBe('that code is wrong or has expired')
        expect(w.go.main.App.HomeConnect).toHaveBeenCalledWith('192.168.0.2:8897', 'K7QM-3XPD')
    })

    it('lets the owner invite someone, and nobody else', async () => {
        for (const owner of [true, false]) {
            vi.resetModules()
            const local = w.go.main.App
            local.HomeStatus.mockResolvedValue(connectedStatus(owner))
            const me = { id: 2, name: 'Ann', owner }
            server.HomeOverview = () => ({ server: { name: 'home-nas', version: '1' }, me, device: 7, people: [me], devices: [{ id: 7, personId: 2, name: 'PC', lastSeen: 0 }] })
            server.HomeInvitePerson = (name) => name === 'Ben' ? 'ABCD-EFGH' : null
            const { initHome } = await import('@/lib/home')
            await initHome()
            const { HomeLibraryTab } = await import('@/components/HomeLibraryTab')
            render(<HomeLibraryTab />)
            await screen.findByText('This PC')
            if (owner) {
                fireEvent.change(screen.getByLabelText('Add someone'), { target: { value: ' Ben ' } })
                fireEvent.click(screen.getByRole('button', { name: 'Get a code' }))
                expect(await screen.findByText('ABCD-EFGH')).toBeTruthy()
            } else {
                await waitFor(() => expect(screen.queryByLabelText('Add someone')).toBeNull())
            }
            cleanup()
            w.go.main.App = local
        }
    })
})
