// What NameDialog asks for: a playlist name, or with link a Spotify playlist link.
export type NamePrompt = { title: string; value: string; link?: boolean; submit: (v: string) => void };
export const PLAYLIST_LINK = /spotify\.com\/(\S+\/)?playlist\/|^\s*spotify:playlist:/i;
