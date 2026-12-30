// The player's playlist button: an existing playlist or a new one takes the
// song that is playing, and an open library page hears about it.
import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { render, screen, cleanup, fireEvent, waitFor } from '@testing-library/react'

const api = vi.hoisted(() => ({ GetPlaylists: vi.fn(async () => [{ id: 4, name: 'Road trip' }]), AddTracksToPlaylist: vi.fn(async () => 1), CreatePlaylist: vi.fn(async () => 9) }))
vi.mock('../../../wailsjs/go/main/App', () => api)
vi.mock('@/lib/toast-with-sound', () => ({ toastWithSound: { success: vi.fn(), error: vi.fn() } }))

import { AddToPlaylistMenu } from '@/components/AddToPlaylistMenu'
import { PLAYLISTS_CHANGED } from '@/lib/page-links'

const open = () => {
    render(<AddToPlaylistMenu track={{ id: 7, title: 'Song' }} />)
    fireEvent.keyDown(screen.getByRole('button', { name: 'Add Song to a playlist' }), { key: 'Enter' })
}
beforeEach(() => vi.clearAllMocks())
afterEach(cleanup)

describe('AddToPlaylistMenu', () => {
    it('adds the song to a playlist', async () => {
        const changed = vi.fn()
        window.addEventListener(PLAYLISTS_CHANGED, changed)
        open()
        fireEvent.click(await screen.findByRole('menuitem', { name: 'Road trip' }))
        await waitFor(() => expect(changed).toHaveBeenCalled())
        expect(api.AddTracksToPlaylist).toHaveBeenCalledWith(4, [7])
        window.removeEventListener(PLAYLISTS_CHANGED, changed)
    })
    it('adds it to a new playlist', async () => {
        open()
        fireEvent.click(await screen.findByRole('menuitem', { name: 'New playlist…' }))
        fireEvent.change(await screen.findByLabelText('Playlist name'), { target: { value: 'Fresh' } })
        fireEvent.click(screen.getByRole('button', { name: 'Save' }))
        await waitFor(() => expect(api.AddTracksToPlaylist).toHaveBeenCalledWith(9, [7]))
        expect(api.CreatePlaylist).toHaveBeenCalledWith('Fresh')
    })
})
