import { describe, it, expect } from 'vitest'
import casesRaw from './playlist-folder-cases.json?raw'
import { buildPlaylistFolderName, playlistGetsOwnFolder } from '../playlist'

// The same table drives playlist_context_test.go: covers, lyrics and M3U
// (frontend) and the queued audio (backend) must file a playlist alike.
const cases = JSON.parse(casesRaw) as {
    folderName: { name: string; owner: string; includeOwner: boolean; want: string }[]
    ownFolder: { createPlaylistFolder: boolean; folderTemplate: string; playlist: string; want: boolean }[]
}

describe('playlist folder rule (shared with queue_runner.go)', () => {
    it('has cases', () => {
        expect(cases.folderName.length).toBeGreaterThan(0)
        expect(cases.ownFolder.length).toBeGreaterThan(0)
    })

    it.each(cases.folderName)('buildPlaylistFolderName($name, $owner, $includeOwner) = $want', (c) => {
        expect(buildPlaylistFolderName(c.name, c.owner, c.includeOwner)).toBe(c.want)
    })

    it.each(cases.ownFolder)('playlistGetsOwnFolder(create=$createPlaylistFolder, "$folderTemplate", "$playlist") = $want', (c) => {
        expect(playlistGetsOwnFolder({ createPlaylistFolder: c.createPlaylistFolder, folderTemplate: c.folderTemplate }, c.playlist)).toBe(c.want)
    })

    it('never gives an album page a playlist folder', () => {
        expect(playlistGetsOwnFolder({ createPlaylistFolder: true, folderTemplate: '' }, 'Some Album', true)).toBe(false)
    })
})
