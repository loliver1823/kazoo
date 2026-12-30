// An artist page's single list: owned albums and missing releases, newest
// first, with nothing counted twice.
import { describe, it, expect } from 'vitest'
import { mergeReleases, releaseSection, releaseSections } from '@/lib/releases'

const album = (id: string, year: number) => ({ id, title: id, year }) as never
const online = (id: string, releaseDate: string, more = {}) => ({ id, name: id, type: 'album', releaseDate, inLibrary: false, albumId: '', extra: false, totalTracks: 10, haveTracks: 0, ...more }) as never

describe('mergeReleases', () => {
    it('sorts owned and missing together, newest first', () => {
        const { main, missing } = mergeReleases([album('old', 2010), album('new', 2024)], [online('mid', '2017-06-02'), online('n', '2024-03-08', { inLibrary: true, albumId: 'new' })])
        expect(main.map((r) => r.key)).toEqual(['new', 'mid', 'old'])
        expect(missing.map((r) => r.id)).toEqual(['mid'])
    })
    it('shows a partly owned album once, and counts it as missing songs', () => {
        const { main, missing } = mergeReleases([album('a', 2020)], [online('x', '2020-01-01', { albumId: 'a', haveTracks: 7 })])
        expect(main).toHaveLength(1)
        expect(main[0]).toMatchObject({ kind: 'own', online: { id: 'x' } })
        expect(missing).toHaveLength(1)
    })
    it('describes an album by its plain edition, not a deluxe one', () => {
        const { main } = mergeReleases([album('a', 2020)], [online('deluxe', '2021-01-01', { albumId: 'a', extra: true }), online('plain', '2020-01-01', { albumId: 'a', inLibrary: true })])
        expect(main[0].online?.id).toBe('plain')
    })
    it('never counts other versions or guest appearances as missing', () => {
        const r = mergeReleases([], [online('live', '2020', { extra: true }), online('guest', '2020', { type: 'appears_on' })])
        expect(r.main).toEqual([]); expect(r.missing).toEqual([])
        expect(r.other.map((x) => x.id)).toEqual(['live']); expect(r.appearsOn.map((x) => x.id)).toEqual(['guest'])
    })
    it('keeps an owned edition of an unknown year at the end', () => {
        const { main } = mergeReleases([album('undated', 0), album('a', 1999)], [])
        expect(main.map((r) => r.key)).toEqual(['a', 'undated'])
    })
})

describe('releaseSections', () => {
    const own = (releaseType: string, more = {}, online?: object) => releaseSection({ kind: 'own', key: 'a', date: '', album: { id: 'a', title: 'a', releaseType, trackCount: 12, ...more }, online } as never)

    it('uses the kind the library gives, folding the rare ones', () => {
        expect(['EPs', 'Demos', 'Live', 'Broadcasts', 'DJ-Mixes', 'Soundtracks', 'Mixtapes'].map((t) => own(t))).toEqual(['EPs', 'Demos', 'Live', 'Live', 'Remixes', 'Albums', 'Albums'])
    })
    it('asks Spotify about untagged files only, and not when a single shares the album name', () => {
        expect(own('Albums', {}, { section: 'EPs' })).toBe('EPs')
        expect(own('Albums', { typeTagged: true }, { section: 'EPs' })).toBe('Albums')
        expect(own('Albums', {}, { section: 'Singles' })).toBe('Albums')
        expect(own('Albums', { trackCount: 1 }, { section: 'Singles' })).toBe('Singles')
    })
    it('orders the sections, and shows unowned live records only under Everything', () => {
        const lists = mergeReleases([{ id: 'Kill It Live', year: 2012, releaseType: 'Live' }, { id: 'Dookie', year: 1994, releaseType: 'Albums' }] as never, [
            online('Wembley (Live)', '2020', { extra: true, section: 'Live' }), online('Dookie (Deluxe)', '2023', { extra: true, section: 'Albums' }), online('Basket Case', '1994', { type: 'single', section: 'Singles' }),
        ])
        const names = (view: 'own' | 'missing' | 'all') => releaseSections(lists, view).map((s) => `${s.name}: ${s.items.map((i) => i.key).join(', ')}`)
        expect(names('own')).toEqual(['Albums: Dookie', 'Live: Kill It Live'])
        expect(names('missing')).toEqual(['Singles: Basket Case'])
        expect(names('all')).toEqual(['Albums: Dookie', 'Singles: Basket Case', 'Live: Wembley (Live), Kill It Live'])
    })
})
