// Search page rules: which text is a link, how names rank, and which owned
// artists an online search may add.
import { describe, it, expect, vi, beforeEach } from 'vitest'

const api = vi.hoisted(() => ({
    FindLibraryArtistName: vi.fn(async (n: string) => n),
    GetLibraryArtistsList: vi.fn(async (q: string) => [{ name: q, trackCount: 3, coverPath: '' }]),
    GetLibraryTracksByIDs: vi.fn(async () => []),
    SearchSpotify: vi.fn(), SearchQobuzTracks: vi.fn(), SearchQobuzArtists: vi.fn(),
}))
vi.mock('../../../wailsjs/go/main/App', () => api)

import { addOwnedMatches, EMPTY_LIBRARY, EMPTY_MATCHES, EMPTY_ONLINE, isSpotifyLink, namesMatch, rankByName, recentSearches, rememberSearch, searchOnline, type OnlineHits } from '@/lib/search'

const online = (names: string[]) => ({ ...EMPTY_ONLINE, artists: names.map((name) => ({ id: name, name })) }) as unknown as OnlineHits

beforeEach(() => { vi.clearAllMocks(); localStorage.clear() })

describe('links', () => {
    it('knows a Spotify link from a search', () => {
        expect(isSpotifyLink('https://open.spotify.com/album/1')).toBe(true)
        expect(isSpotifyLink('spotify:album:1')).toBe(true)
        expect(isSpotifyLink('https://example.com/a')).toBe(false)
        expect(isSpotifyLink('songs about spotify.com')).toBe(false)
    })
})

describe('names', () => {
    it('ranks exact, then prefix, then whole words, ignoring case and accents', () => {
        expect(rankByName(['Big Beyonce Band', 'Zed', 'Beyoncé Live', 'BEYONCÉ'], 'beyonce', (n) => n)).toEqual(['BEYONCÉ', 'Beyoncé Live', 'Big Beyonce Band', 'Zed'])
    })
    it('matches an artist inside "artist song" but not a similar artist', () => {
        expect(namesMatch('Linkin Park', 'linkin park numb')).toBe(true)
        expect(namesMatch('The Bleachers', 'bleachers')).toBe(true)
        expect(namesMatch('Gang of Youths', 'khruangbin')).toBe(false)
        expect(namesMatch('!!!', 'anything')).toBe(false)
    })
})

describe('owned matches', () => {
    it('adds the best online artist, so a misspelt name finds it', async () => {
        const hits = await addOwnedMatches(EMPTY_LIBRARY, online(['Linkin Park']), { ...EMPTY_MATCHES, artists: { 'Linkin Park': 'Linkin Park' } } as never)
        expect(hits.artists.map((a) => a.name)).toEqual(['Linkin Park'])
    })
    it('leaves out owned artists that are only similar', async () => {
        const hits = await addOwnedMatches(EMPTY_LIBRARY, online(['Khruangbin', 'Gang of Youths']), { ...EMPTY_MATCHES, artists: { 'Gang of Youths': 'Gang of Youths' } } as never)
        expect(hits.artists).toEqual([])
    })
})

describe('online search', () => {
    it('falls back to Qobuz when Spotify fails, and reports Spotify\'s error when both do', async () => {
        api.SearchSpotify.mockRejectedValue(new Error('spotify down'))
        api.SearchQobuzArtists.mockResolvedValue([])
        api.SearchQobuzTracks.mockResolvedValueOnce([{ id: 1 }])
        expect((await searchOnline('x')).qobuzSongs).toHaveLength(1)
        api.SearchQobuzTracks.mockRejectedValueOnce(new Error('qobuz down'))
        await expect(searchOnline('x')).rejects.toThrow('spotify down')
    })
})

describe('recent searches', () => {
    it('keeps the newest first without repeats', () => {
        rememberSearch('one'); rememberSearch('two'); rememberSearch('One')
        expect(recentSearches()).toEqual(['One', 'two'])
    })
})
