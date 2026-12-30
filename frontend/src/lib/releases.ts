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

const onlineItem = (r: backend.ArtistReleaseCheck): ReleaseItem => ({ kind: "online", key: r.id, date: r.releaseDate, online: r });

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
        ...missing.filter((r) => !albumIds.has(r.albumId)).map(onlineItem),
    ];
    main.sort((a, b) => b.date.localeCompare(a.date));
    return {
        main,
        missing,
        other: listed.filter((r) => !r.inLibrary && r.extra),
        appearsOn: online.filter((r) => r.type === "appears_on" && !r.inLibrary),
    };
}

// The sections of an artist page, in order.
export const RELEASE_SECTIONS = ["Albums", "EPs", "Singles", "Demos", "Compilations", "Live", "Remixes"] as const;
export type ReleaseSectionName = (typeof RELEASE_SECTIONS)[number];

// Kinds of release a file can be tagged with that have no heading of their own.
const FOLDED: Record<string, ReleaseSectionName> = { Broadcasts: "Live", "DJ-Mixes": "Remixes" };
const heading = (type: string): ReleaseSectionName => FOLDED[type] ?? RELEASE_SECTIONS.find((s) => s === type) ?? "Albums";

export function releaseSection(r: ReleaseItem): ReleaseSectionName {
    if (r.kind === "online") return heading(r.online.section);
    const own = heading(r.album.releaseType);
    // Untagged files are sorted by title and size; Spotify's list knows better.
    // A single shares its name with its album: only a short release can be one.
    if (r.album.typeTagged || own !== "Albums" || !r.online) return own;
    const listed = heading(r.online.section);
    return listed === "Singles" && r.album.trackCount > 3 ? own : listed;
}

export type ReleaseView = "own" | "missing" | "all";

/** The releases to show under each heading, newest first; empty ones left out. */
export function releaseSections(lists: ArtistReleaseLists, view: ReleaseView): { name: ReleaseSectionName; items: ReleaseItem[] }[] {
    const items = lists.main.filter((r) => view === "all" || (view === "own" ? r.kind === "own" : !!r.online && !r.online.inLibrary && !r.online.extra));
    if (view === "all") {
        items.push(...lists.other.filter((r) => !isSpareEdition(r)).map(onlineItem));
        items.sort((a, b) => b.date.localeCompare(a.date));
    }
    return RELEASE_SECTIONS.map((name) => ({ name, items: items.filter((r) => releaseSection(r) === name) })).filter((s) => s.items.length > 0);
}

/** Another edition of a release that is listed already: it has no section. */
export function isSpareEdition(r: backend.ArtistReleaseCheck): boolean {
    return ["Albums", "EPs", "Singles"].includes(releaseSection(onlineItem(r)));
}

export function onlineTypeLabel(type: string): string {
    return type === "ep" ? "EP" : type === "appears_on" ? "" : type.charAt(0).toUpperCase() + type.slice(1);
}
