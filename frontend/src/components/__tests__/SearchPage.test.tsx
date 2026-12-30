// One search box: the library answers first, online results follow without
// repeating what's owned, and a pasted Spotify link opens by itself.
import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { render, screen, cleanup, fireEvent, waitFor, within } from '@testing-library/react'

const search = vi.hoisted(() => ({ searchLibrary: vi.fn(), searchOnline: vi.fn(), matchLibrary: vi.fn(), addOwnedMatches: vi.fn(), searchProfiles: vi.fn(), searchQobuz: vi.fn() }))
const getRelease = vi.hoisted(() => vi.fn())
vi.mock('@/lib/search', async (original) => ({ ...(await original<typeof import('@/lib/search')>()), ...search }))
vi.mock('@/hooks/useGetMusic', () => ({ useGetMusic: () => ({ stateOf: () => 'idle', getRelease, getTrack: vi.fn(), getReleases: vi.fn() }) }))
vi.mock('@/components/QualityBadge', () => ({ QualityBadge: () => null }))
vi.mock('../../../wailsjs/go/main/App', () => ({ GetUserPlaylists: vi.fn(), SearchSpotifyByType: vi.fn(), GetArtistImage: vi.fn(async () => ''), LinkOnlineArtist: vi.fn() }))
vi.mock('../../../wailsjs/runtime/runtime', () => ({ EventsOn: () => () => { } }))

import { SearchPage } from '@/components/SearchPage'
import { openPlaylistSearch } from '@/lib/page-links'
import { EMPTY_LIBRARY, EMPTY_MATCHES, EMPTY_ONLINE } from '@/lib/search'

const ownAlbum = { id: 'own', title: 'Owned Album', albumArtist: 'A', year: 2020, trackCount: 9, coverPath: '' }
const onlineAlbum = (id: string, name: string) => ({ id, name, artists: 'A', external_urls: `https://open.spotify.com/album/${id}`, total_tracks: 9, release_date: '2021' })

beforeEach(() => {
    vi.clearAllMocks(); localStorage.clear()
    search.searchLibrary.mockResolvedValue({ ...EMPTY_LIBRARY, albums: [ownAlbum] })
    search.searchOnline.mockResolvedValue({ ...EMPTY_ONLINE, albums: [onlineAlbum('1', 'Owned Album'), onlineAlbum('2', 'Missing Album'), onlineAlbum('3', 'Half Album')] })
    search.matchLibrary.mockResolvedValue({ ...EMPTY_MATCHES, albums: { 1: { album: ownAlbum, have: 9 }, 3: { album: ownAlbum, have: 4 } } })
    search.addOwnedMatches.mockImplementation(async (library: unknown) => library)
    search.searchProfiles.mockResolvedValue([])
})
afterEach(() => { fireEvent.change(screen.getByRole('textbox'), { target: { value: '' } }); cleanup() })

const type = (value: string) => fireEvent.change(screen.getByRole('textbox'), { target: { value } })

describe('SearchPage', () => {
    it('splits results into owned and not owned', async () => {
        render(<SearchPage onOpenLink={vi.fn()} onBrowseQobuzArtist={vi.fn()} />)
        type('album')
        const missing = within(await screen.findByRole('region', { name: 'Not in your library' }))
        expect(within(screen.getByRole('region', { name: 'In your library' })).getByText('Owned Album')).toBeInTheDocument()
        expect(missing.queryByText('Owned Album')).toBeNull()
        expect(missing.getByRole('button', { name: 'Get 5 more Half Album' })).toBeInTheDocument()
        fireEvent.click(missing.getByRole('button', { name: 'Get Missing Album' }))
        expect(getRelease).toHaveBeenCalledWith(expect.objectContaining({ id: '2' }))
    })
    it('keeps the library results when online search fails', async () => {
        search.searchOnline.mockRejectedValue(new Error('no connection'))
        render(<SearchPage onOpenLink={vi.fn()} onBrowseQobuzArtist={vi.fn()} />)
        type('album')
        expect(await screen.findByRole('alert')).toHaveTextContent('no connection')
        expect(screen.getByText('Owned Album')).toBeInTheDocument()
    })
    it('opens a pasted Spotify link and never searches for it', async () => {
        const open = vi.fn()
        render(<SearchPage onOpenLink={open} onBrowseQobuzArtist={vi.fn()} />)
        type('https://open.spotify.com/album/abc')
        await waitFor(() => expect(open).toHaveBeenCalledWith('https://open.spotify.com/album/abc'))
        await new Promise((r) => setTimeout(r, 450))
        expect(search.searchLibrary).not.toHaveBeenCalled()
    })
    it('opens ready to look for playlists when asked to', () => {
        openPlaylistSearch()
        render(<SearchPage onOpenLink={vi.fn()} onBrowseQobuzArtist={vi.fn()} />)
        expect(screen.getByRole('button', { name: 'Playlists' })).toHaveAttribute('aria-pressed', 'true')
        expect(screen.getByPlaceholderText(/Search Spotify playlists/)).toBeInTheDocument()
        fireEvent.click(screen.getByRole('button', { name: 'Everything' }))
    })
    it('offers a search again once one of its results was used', async () => {
        render(<SearchPage onOpenLink={vi.fn()} onBrowseQobuzArtist={vi.fn()} />)
        type('album')
        fireEvent.click(await screen.findByRole('button', { name: 'Get Missing Album' }))
        type('')
        expect(await screen.findByRole('button', { name: 'album' })).toBeInTheDocument()
    })
})
