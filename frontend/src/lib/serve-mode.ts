// Serve-mode capability detection. In serve mode, the shim sets
// window.runtime.Environment to return { platform: 'server' }. The app
// queries GetServeCapabilities on startup to learn which features are
// available, and the UI hides controls for anything disabled.

import { createContext, useContext } from "react";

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

// All enabled by default (desktop mode). Serve mode overrides these from
// the GetServeCapabilities response.
export const defaultCapabilities: ServeCapabilities = {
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

export const ServeCapabilitiesContext = createContext<ServeCapabilities>(defaultCapabilities);

export function useServeCapabilities(): ServeCapabilities {
    return useContext(ServeCapabilitiesContext);
}

export function isServeMode(): boolean {
    try {
        // The shim sets this synchronously before the app loads.
        const env = (window as any).runtime?.Environment;
        if (typeof env === "function") {
            // In Wails desktop mode, Environment returns a promise. In the
            // shim it returns a resolved promise. We check synchronously by
            // looking at the synchronous return value's platform.
            const result = env();
            if (result && typeof result.then === "function") {
                // Wails desktop — can't check synchronously. Default to
                // desktop mode (all features enabled).
                return false;
            }
        }
        // Check the platform marker the shim sets.
        return (window as any).__kazoo_serve_mode === true;
    } catch {
        return false;
    }
}
