import type { backend } from "../../wailsjs/go/models";

export type ReleaseItem =
    | { kind: "own"; key: string; date: string; album: backend.LibraryAlbum; online?: backend.ArtistReleaseCheck }
    | { kind: "online"; key: string; date: string; online: backend.ArtistReleaseCheck };

export interface ArtistReleaseLists {
    /** Everything worth showing up front, newest first. */
    main: ReleaseItem[];
    /** Releases with songs the library doesn't have (partly owned ones too). */
    missing: backend.ArtistReleaseCheck[];
    /** Remixes, live versions and spare editions that aren't owned. */
    other: backend.ArtistReleaseCheck[];
    /** Soundtracks, compilations and other artists' records. */
    appearsOn: backend.ArtistReleaseCheck[];
}

// Puts the library's albums and the online release list into one.
export function mergeReleases(own: backend.LibraryAlbum[], online: backend.ArtistReleaseCheck[]): ArtistReleaseLists {
    const albumIds = new Set(own.map((a) => a.id));
    const listed = online.filter((r) => r.type !== "appears_on");
    // Several editions can point at one library album; the first that isn't an
    // extra describes it best.
    const byAlbum = new Map<string, backend.ArtistReleaseCheck>();
    for (const r of listed) {
        const known = byAlbum.get(r.albumId);
        if (albumIds.has(r.albumId) && (!known || (known.extra && !r.extra))) byAlbum.set(r.albumId, r);
    }
    const missing = listed.filter((r) => !r.inLibrary && !r.extra);
    const main: ReleaseItem[] = [
        ...own.map((album): ReleaseItem => {
            const r = byAlbum.get(album.id);
            // The year on disk places an album; the online date only orders
            // releases within it.
            const y = album.year ? String(album.year) : "";
            const date = r && (!y || r.releaseDate.startsWith(y)) ? r.releaseDate : y;
            return { kind: "own", key: album.id, date, album, online: r };
        }),
        ...missing.filter((r) => !albumIds.has(r.albumId)).map((r): ReleaseItem => ({ kind: "online", key: r.id, date: r.releaseDate, online: r })),
    ];
    main.sort((a, b) => b.date.localeCompare(a.date));
    return {
        main,
        missing,
        other: listed.filter((r) => !r.inLibrary && r.extra),
        appearsOn: online.filter((r) => r.type === "appears_on" && !r.inLibrary),
    };
}

const SINGULAR: Record<string, string> = { Albums: "Album", EPs: "EP", Singles: "Single", Compilations: "Compilation", Soundtracks: "Soundtrack", Demos: "Demo", Remixes: "Remix", Mixtapes: "Mixtape", "DJ-Mixes": "DJ mix", Broadcasts: "Broadcast" };
export function ownTypeLabel(releaseType: string): string {
    return SINGULAR[releaseType] || releaseType || "Album";
}
export function onlineTypeLabel(type: string): string {
    return type === "ep" ? "EP" : type === "appears_on" ? "" : type.charAt(0).toUpperCase() + type.slice(1);
}
