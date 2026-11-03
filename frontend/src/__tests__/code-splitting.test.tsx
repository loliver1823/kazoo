import { render, screen } from '@testing-library/react'
import { afterEach, describe, expect, it, vi } from 'vitest'

import { PageErrorBoundary } from '@/components/PageErrorBoundary'
import {
    openLibraryAlbum,
    openLibraryArtist,
    openSpotifyPlaylistView,
    takePendingLibraryRoute,
    takePendingPlaylistUrl,
} from '@/lib/page-links'
import type { backend } from '../../wailsjs/go/models'

// AUD-034: sidebar pages are lazy-loaded chunks. A single static import of a
// page from the eagerly loaded graph would silently pull it back into the
// main bundle, so guard that at the source level.

const LAZY_PAGES = [
    'LibraryPage',
    'PlaylistSyncPage',
    'SettingsPage',
    'DebugLoggerPage',
    'AudioAnalysisPage',
    'AudioConverterPage',
    'AudioResamplerPage',
    'FileManagerPage',
    'LyricsManagerPage',
]

const sources = import.meta.glob('/src/**/*.{ts,tsx}', { query: '?raw', import: 'default', eager: true }) as Record<string, string>

function staticImportersOf(page: string): string[] {
    // A value import (type-only imports are erased and do not bundle the page).
    const pattern = new RegExp(String.raw`^\s*import\s+(?!type\s)[^;]*?from\s+["'](?:@/components/|\./|\.\./components/)${page}["']`, 'm')
    return Object.entries(sources)
        .filter(([path]) => !path.includes('/__tests__/') && path !== `/src/components/${page}.tsx`)
        .filter(([, source]) => pattern.test(source))
        .map(([path]) => path)
}

describe('code splitting (AUD-034)', () => {
    it('sees the application sources', () => {
        expect(Object.keys(sources)).toContain('/src/App.tsx')
        expect(Object.keys(sources).length).toBeGreaterThan(50)
    })

    it.each(LAZY_PAGES)('%s is only loaded through a dynamic import', (page) => {
        expect(staticImportersOf(page)).toEqual([])
        expect(sources['/src/App.tsx']).toContain(`import("@/components/${page}")`)
    })
})

describe('page links', () => {
    it('stashes a playlist URL for the Playlist Sync page and hands it out once', () => {
        const onOpen = vi.fn()
        window.addEventListener('kazoo:open-playlist-sync', onOpen)
        openSpotifyPlaylistView('https://open.spotify.com/playlist/abc')
        window.removeEventListener('kazoo:open-playlist-sync', onOpen)

        expect(onOpen).toHaveBeenCalledTimes(1)
        expect(takePendingPlaylistUrl()).toBe('https://open.spotify.com/playlist/abc')
        expect(takePendingPlaylistUrl()).toBeNull()
    })

    it('stashes a library route for the Library page and hands it out once', () => {
        const onOpen = vi.fn()
        window.addEventListener('kazoo:open-library', onOpen)
        openLibraryArtist('blink‐182')
        expect(takePendingLibraryRoute()).toEqual({ kind: 'artist', name: 'blink‐182' })
        expect(takePendingLibraryRoute()).toBeNull()

        const album = { id: 7, title: 'Enema of the State' } as unknown as backend.LibraryAlbum
        openLibraryAlbum(album)
        window.removeEventListener('kazoo:open-library', onOpen)
        expect(onOpen).toHaveBeenCalledTimes(2)
        expect(takePendingLibraryRoute()).toEqual({ kind: 'album', album })
    })
})

describe('PageErrorBoundary', () => {
    afterEach(() => {
        vi.restoreAllMocks()
    })

    function Boom(): never {
        throw new Error('chunk failed to load')
    }

    it('shows the failure in place of the page and recovers on navigation', () => {
        vi.spyOn(console, 'error').mockImplementation(() => {})
        const { rerender } = render(
            <PageErrorBoundary resetKey="settings">
                <Boom />
            </PageErrorBoundary>,
        )
        expect(screen.getByText(/This page failed to load: chunk failed to load/)).toBeInTheDocument()
        expect(screen.getByRole('button', { name: 'Reload' })).toBeInTheDocument()

        rerender(
            <PageErrorBoundary resetKey="library">
                <p>library page</p>
            </PageErrorBoundary>,
        )
        expect(screen.getByText('library page')).toBeInTheDocument()
    })
})
