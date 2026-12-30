// Get missing: every missing song is ticked, unticked ones aren't fetched, and
// a song shared by a single and its album is one choice.
import { describe, it, expect, vi, afterEach } from 'vitest'
import { render, screen, cleanup, fireEvent } from '@testing-library/react'

vi.mock('../../../wailsjs/go/main/App', () => ({ GetLibraryTracks: vi.fn(async () => []), SetTrackMatch: vi.fn(), GetArtistImage: vi.fn(async () => '') }))
vi.mock('../../../wailsjs/runtime/runtime', () => ({ EventsOn: () => () => { } }))

import { MissingSongsDialog } from '@/components/MissingSongsDialog'

const song = (id: string, name: string) => ({ id, name, artists: 'A', seconds: 185 })
const release = (id: string, more: object) => ({ id, name: `Release ${id}`, type: 'album', releaseDate: '2020-01-01', cover: '', url: `u/${id}`, totalTracks: 3, haveTracks: 0, inLibrary: false, albumId: '', extra: false, ...more })
const releases = [
    release('album', { haveTracks: 1, missing: [song('1', 'Hit'), song('2', 'Deep Cut')] }),
    release('single', { type: 'single', missing: [song('3', 'Hit')] }),
] as never[]

const open = () => {
    const onGet = vi.fn()
    render(<MissingSongsDialog artist="A" releases={releases} onClose={vi.fn()} onGet={onGet} onFixed={vi.fn()} />)
    return onGet
}
afterEach(cleanup)

describe('MissingSongsDialog', () => {
    it('gets everything unless told otherwise', () => {
        const onGet = open()
        fireEvent.click(screen.getByRole('button', { name: 'Get 2 songs' }))
        expect(onGet).toHaveBeenCalledWith([expect.objectContaining({ id: 'album', skip: [] }), expect.objectContaining({ id: 'single', skip: [] })])
    })
    it('leaves out an unticked song everywhere it appears', () => {
        const onGet = open()
        fireEvent.click(screen.getAllByRole('checkbox', { name: 'Hit' })[0])
        fireEvent.click(screen.getByRole('button', { name: 'Get 1 song' }))
        expect(onGet).toHaveBeenCalledWith([expect.objectContaining({ id: 'album', url: 'u/album', skip: ['1'] })])
    })
    it('ticks a whole release, or everything, at once', () => {
        open()
        fireEvent.click(screen.getByRole('button', { name: 'Untick all' }))
        expect(screen.getByRole('button', { name: 'Get 0 songs' })).toBeDisabled()
        fireEvent.click(screen.getByRole('checkbox', { name: 'All of Release album' }))
        expect(screen.getByRole('button', { name: 'Get 2 songs' })).toBeEnabled()
    })
    it('offers to fix the match of each song', async () => {
        open()
        fireEvent.click(screen.getByRole('button', { name: 'Fix match for Deep Cut' }))
        expect(await screen.findByDisplayValue('Deep Cut')).toBeInTheDocument()
    })
})
