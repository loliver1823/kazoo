import { describe, it, expect } from 'vitest'

import { getFirstArtist, splitArtistField, joinArtistField } from '../utils'
import { splitArtistNames, buildClickableArtists } from '../artist-links'
import { parseTemplate } from '../settings'

// AUD-011: only ";" separates artists in a serialized field. Each of these
// is ONE artist and must survive every split helper whole.
const ONE_ARTIST = [
    'Chunk! No, Captain Chunk!',
    'Tyler, The Creator',
    'Earth, Wind & Fire',
    'Simon & Garfunkel',
    'AC/DC',
]

describe('artist field splitting (semicolon only)', () => {
    it('keeps comma, ampersand and slash names whole', () => {
        for (const name of ONE_ARTIST) {
            expect(splitArtistField(name)).toEqual([name])
            expect(splitArtistNames(name)).toEqual([name])
            expect(getFirstArtist(name)).toBe(name)
        }
    })

    it('splits on ";" (and the fullwidth form) only', () => {
        expect(splitArtistField('Chunk! No, Captain Chunk!; We The Kings')).toEqual(['Chunk! No, Captain Chunk!', 'We The Kings'])
        expect(splitArtistField('A ；B')).toEqual(['A', 'B'])
        expect(splitArtistField(' ; Lone ; ')).toEqual(['Lone'])
        expect(splitArtistField('')).toEqual([])
    })

    it('first artist is the first ";" entry, never a comma or feat prefix', () => {
        expect(getFirstArtist('Chunk! No, Captain Chunk!; We The Kings')).toBe('Chunk! No, Captain Chunk!')
        expect(getFirstArtist('AC/DC; Someone')).toBe('AC/DC')
        // Matches backend GetFirstArtist: "feat." is not an artist separator.
        expect(getFirstArtist('Drake feat. Rihanna')).toBe('Drake feat. Rihanna')
        expect(getFirstArtist('  Padded  ')).toBe('Padded')
        expect(getFirstArtist('')).toBe('')
    })

    it('joinArtistField round-trips through splitArtistField', () => {
        const names = ['Chunk! No, Captain Chunk!', 'Simon & Garfunkel', 'AC/DC']
        const joined = joinArtistField(['', ...names, '  '])
        expect(joined).toBe('Chunk! No, Captain Chunk!; Simon & Garfunkel; AC/DC')
        expect(splitArtistField(joined)).toEqual(names)
    })

    it('template preview renders the whole comma-named band', () => {
        const out = parseTemplate('{album_artist}/{artist} - {title}', {
            title: 'Hide Out',
            artist: 'Chunk! No, Captain Chunk!; We The Kings',
            album_artist: 'Chunk! No, Captain Chunk!',
        })
        expect(out).toBe('Chunk! No, Captain Chunk!/Chunk! No, Captain Chunk! - Hide Out')
    })
})

describe('clickable artist links', () => {
    const chunk = { id: 'id-chunk', name: 'Chunk! No, Captain Chunk!', external_urls: 'https://open.spotify.com/artist/id-chunk' }
    const wtk = { id: 'id-wtk', name: 'We The Kings', external_urls: 'https://open.spotify.com/artist/id-wtk' }

    it('uses structured artist names and IDs when every entry is named', () => {
        // The credit text is comma-joined (the "comma" separator setting):
        // splitting it could only guess. Structured names make it exact.
        const links = buildClickableArtists('Chunk! No, Captain Chunk!, We The Kings', [chunk, wtk])
        expect(links).toEqual([chunk, wtk])
    })

    it('pairs IDs with ";"-split names by position', () => {
        const unnamed = [{ ...chunk, name: '' }, { ...wtk, name: '' }]
        const links = buildClickableArtists('Chunk! No, Captain Chunk!; We The Kings', unnamed)
        expect(links.map((l) => [l.name, l.id])).toEqual([
            ['Chunk! No, Captain Chunk!', 'id-chunk'],
            ['We The Kings', 'id-wtk'],
        ])
    })

    it('never links a whole comma credit to the first artist page', () => {
        const unnamed = [{ ...chunk, name: '' }, { ...wtk, name: '' }]
        const links = buildClickableArtists('Chunk! No, Captain Chunk!, We The Kings', unnamed, 'id-chunk', chunk.external_urls)
        expect(links).toEqual([{ id: '', name: 'Chunk! No, Captain Chunk!, We The Kings', external_urls: '' }])
    })

    it('links a single comma-named artist to its own ID', () => {
        const links = buildClickableArtists('Chunk! No, Captain Chunk!', [{ ...chunk, name: '' }])
        expect(links).toEqual([chunk])
        // ...and to the fallback when no structured data came with it.
        expect(buildClickableArtists('Chunk! No, Captain Chunk!', undefined, 'id-chunk', chunk.external_urls)).toEqual([chunk])
    })
})
