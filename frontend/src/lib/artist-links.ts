import type { ArtistSimple } from "@/types/api";
import { splitArtistField } from "@/lib/utils";
export interface ClickableArtist {
    id: string;
    name: string;
    external_urls: string;
}
// Splits a joined artist credit for display. Only ";" separates artists —
// a comma is part of a name ("Chunk! No, Captain Chunk!").
export function splitArtistNames(value: string): string[] {
    const trimmed = (value || "").trim();
    if (!trimmed) {
        return [];
    }
    const parts = splitArtistField(trimmed);
    return parts.length > 0 ? parts : [trimmed];
}
export function buildClickableArtists(artists: string, artistsData?: ArtistSimple[], fallbackArtistId?: string, fallbackArtistUrl?: string): ClickableArtist[] {
    // Structured artists win: when every entry carries its own name there is
    // nothing to split, so no separator choice can misname or mislink one.
    const structured = artistsData || [];
    if (structured.length > 0 && structured.every((a) => a && (a.name || "").trim() && (a.id || a.external_urls))) {
        return structured.map((a) => ({
            id: a.id || "",
            name: a.name.trim(),
            external_urls: a.external_urls || "",
        }));
    }
    const names = splitArtistNames(artists);
    if (names.length === 0) {
        return [];
    }
    // IDs pair with split names by position only when the counts agree. A
    // credit joined with commas splits into fewer names than it has IDs;
    // pairing then would link the whole credit to the first artist's page.
    const pairable = !artistsData || artistsData.length === names.length;
    return names.map((name, index) => {
        const artistData = pairable ? artistsData?.[index] : undefined;
        if (artistData && (artistData.id || artistData.external_urls)) {
            return {
                id: artistData.id || "",
                name,
                external_urls: artistData.external_urls || "",
            };
        }
        if (names.length === 1 && (!artistsData || artistsData.length <= 1)) {
            return {
                id: fallbackArtistId || "",
                name,
                external_urls: fallbackArtistUrl || "",
            };
        }
        return {
            id: "",
            name,
            external_urls: "",
        };
    });
}
export function getClickableArtistKey(artist: ClickableArtist) {
    return artist.id || artist.external_urls || artist.name;
}
