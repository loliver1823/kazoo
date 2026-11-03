/// <reference types="vite/client" />
declare const __APP_VERSION__: string;
interface Window {
    // Set by the serve-mode shim (server.go) before the bundle loads.
    __kazoo_serve_mode?: boolean;
    // Prefixed AudioContext constructor on older WebKit webviews.
    webkitAudioContext?: typeof AudioContext;
}
