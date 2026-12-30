/**
 * Playlist context carried by a queued download: the playlist's name and
 * owner. The backend persists it on the queue item, so a restarted queue
 * still files the audio where this playlist's covers, lyrics and M3U go.
 */
export interface PlaylistContext {
    name: string;
    owner?: string;
}

/**
 * The folder (and {playlist} token) a playlist's downloads use: the name,
 * plus ", <owner>" when the owner setting is on and the owner differs.
 * Mirrors playlistFolderName in queue_runner.go; both are checked against
 * __tests__/playlist-folder-cases.json.
 */
export function buildPlaylistFolderName(playlistName?: string, ownerName?: string, includeOwner = false): string {
    const normalizedPlaylistName = playlistName?.trim() || "";
    if (!normalizedPlaylistName) {
        return "";
    }
    if (!includeOwner) {
        return normalizedPlaylistName;
    }
    const normalizedOwnerName = ownerName?.trim() || "";
    if (!normalizedOwnerName || normalizedOwnerName.toLowerCase() === normalizedPlaylistName.toLowerCase()) {
        return normalizedPlaylistName;
    }
    return `${normalizedPlaylistName}, ${normalizedOwnerName}`;
}

/** Folder-template tokens that already file downloads into folders. */
const ORGANIZING_TOKENS = ["{album}", "{album_artist}", "{artist}", "{playlist}"];

/**
 * Folder precedence for playlist downloads: whether the playlist gets its
 * own folder at the download root ("Create playlist folder" on, and the
 * folder template does not organize the files itself). Covers and lyrics
 * use this; queued audio uses playlistGetsOwnFolder in queue_runner.go.
 * The shared case table in __tests__/playlist-folder-cases.json pins both.
 */
export function playlistGetsOwnFolder(
    settings: { createPlaylistFolder?: boolean; folderTemplate?: string },
    playlistFolderName?: string,
    isAlbum?: boolean,
): boolean {
    const template = settings.folderTemplate || "";
    const organizes = ORGANIZING_TOKENS.some((token) => template.includes(token));
    return !!settings.createPlaylistFolder && !!playlistFolderName && !organizes && !isAlbum;
}
