// Serve-mode capability detection. The shim sets window.__kazoo_serve_mode
// synchronously before the app loads. The app queries GetServeCapabilities
// on startup to learn which features the server allows.
//
// SECURITY: Serve mode starts DENY-BY-DEFAULT — every capability is false
// until the server explicitly enables it. If the fetch fails or returns
// malformed data, the frontend stays locked down.

import { createContext, createElement, useContext, useState, useEffect, type ReactNode } from "react";
import { getHome } from "@/lib/home";

export interface ServeCapabilities {
    selfUpdate: boolean;
    ffmpegInstall: boolean;
    nativeDialogs: boolean;
    folderOpen: boolean;
    audioConvert: boolean;
    audioResample: boolean;
    audioAnalysis: boolean;
    fileRename: boolean;
    m3uExport: boolean;
    logExport: boolean;
    spectrumSave: boolean;
    lyricsFolder: boolean;
    imageSelection: boolean;
}

// Desktop mode: everything enabled. Used only when __kazoo_serve_mode is
// NOT set (i.e., the Wails desktop app).
export const desktopCapabilities: ServeCapabilities = {
    selfUpdate: true,
    ffmpegInstall: true,
    nativeDialogs: true,
    folderOpen: true,
    audioConvert: true,
    audioResample: true,
    audioAnalysis: true,
    fileRename: true,
    m3uExport: true,
    logExport: true,
    spectrumSave: true,
    lyricsFolder: true,
    imageSelection: true,
};

// Desktop app on a home library: this PC's tools all work, but the library's
// folders are on the server, so nothing here can open or write them.
export const homeCapabilities: ServeCapabilities = {
    ...desktopCapabilities,
    nativeDialogs: false,
    folderOpen: false,
    m3uExport: false,
    logExport: false,
};

// Serve mode: DENY-BY-DEFAULT. The initial state before GetServeCapabilities
// returns. If the fetch fails, this stays — fail-closed.
export const serveDefaultCapabilities: ServeCapabilities = {
    selfUpdate: false,
    ffmpegInstall: false,
    nativeDialogs: false,
    folderOpen: false,
    audioConvert: false,
    audioResample: false,
    audioAnalysis: false,
    fileRename: false,
    m3uExport: false,
    logExport: false,
    spectrumSave: false,
    lyricsFolder: false,
    imageSelection: false,
};

/**
 * Strict capability parser: starts from all-false defaults and enables only
 * keys that exist in `serveDefaultCapabilities` whose value is literal
 * `true` (not truthy — not 1, not "true", not {}).
 */
export function parseCapabilities(caps: unknown): ServeCapabilities {
    const parsed: ServeCapabilities = { ...serveDefaultCapabilities };
    if (!caps || typeof caps !== "object") return parsed;
    for (const key of Object.keys(serveDefaultCapabilities) as (keyof ServeCapabilities)[]) {
        if ((caps as Record<string, unknown>)[key] === true) parsed[key] = true;
    }
    return parsed;
}

// Context default is unconditionally fail-closed (all-false). If the
// provider is ever missing from the component tree, consumers see
// serveDefaultCapabilities — deny-by-default. The provider selects
// desktopCapabilities (all-true) when not in serve mode.
export const ServeCapabilitiesContext = createContext<ServeCapabilities>(serveDefaultCapabilities);

export function useServeCapabilities(): ServeCapabilities {
    return useContext(ServeCapabilitiesContext);
}

export function isServeMode(): boolean {
    try {
        return window.__kazoo_serve_mode === true;
    } catch {
        return false;
    }
}

// The serve-mode shim adds GetServeCapabilities to window.go.main.App. It is
// not a bound App method, so there is no generated wailsjs binding for it.
type ServeShimWindow = { go: { main: { App: { GetServeCapabilities: () => Promise<unknown> } } } };

/**
 * Provider component that owns the capability fetch lifecycle.
 * Wraps children in ServeCapabilitiesContext.Provider so any descendant
 * calling useServeCapabilities() sees the fetched (or fail-closed) value
 * instead of the module-level default.
 */
export function ServeCapabilitiesProvider({ children }: { children: ReactNode }) {
    // Lazy initializer: evaluate isServeMode() at render time so the
    // provider picks up serve-mode even if the module loaded earlier.
    const [serveCaps, setServeCaps] = useState<ServeCapabilities>(() =>
        isServeMode() ? serveDefaultCapabilities : getHome() ? homeCapabilities : desktopCapabilities
    );

    useEffect(() => {
        if (!isServeMode()) return;
        (async () => {
            try {
                const caps = await (window as unknown as ServeShimWindow).go.main.App.GetServeCapabilities();
                setServeCaps(parseCapabilities(caps));
            } catch {
                // Fetch failed — stay locked down (fail-closed).
            }
        })();
    }, []);

    return createElement(ServeCapabilitiesContext.Provider, { value: serveCaps }, children);
}
