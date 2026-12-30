// The home library: one Kazoo library on a home server, used by several
// people's apps. While connected, calls into the backend go to that server,
// except the ones that belong to this PC (dialogs, updates, tools, looks).

import { useEffect, useState } from "react";
import type { main } from "../../wailsjs/go/models";
import { EventsOn } from "../../wailsjs/runtime/runtime";
import { isServeMode } from "@/lib/serve-mode";

export type HomeInfo = main.HomeStatus;

type Backend = Record<string, (...args: unknown[]) => Promise<unknown>>;
type BackendWindow = { go: { main: { App: Backend } } };

let home: HomeInfo | null = null;

/** The connected home library, or null when Kazoo uses this PC's own. */
export function getHome(): HomeInfo | null {
    return home;
}

/** Wraps the local backend so everything not in localMethods runs on the server. */
export function homeBackend(local: Backend, localMethods: string[]): Backend {
    const stays = new Set(localMethods);
    return new Proxy(local, {
        get(target, name, receiver) {
            if (typeof name !== "string" || stays.has(name)) return Reflect.get(target, name, receiver);
            return async (...args: unknown[]) => JSON.parse((await target.HomeCall(name, JSON.stringify(args))) as string);
        },
    });
}

/** Runs once, before the first render. */
export async function initHome(): Promise<void> {
    if (isServeMode()) return;
    const root = (window as unknown as BackendWindow).go.main;
    const local = root.App;
    let status: HomeInfo;
    try {
        status = (await local.HomeStatus()) as HomeInfo;
    } catch (err) {
        console.error("Home library status:", err);
        return;
    }
    if (!status.connected) return;
    home = status;
    root.App = homeBackend(local, status.localMethods);
}

export type HomeConnection = "online" | "offline" | "signed-out";

function connectionOf(s: { online: boolean; signedOut: boolean }): HomeConnection {
    return s.signedOut ? "signed-out" : s.online ? "online" : "offline";
}

/** Whether the home server can be reached; null without a home library. */
export function useHomeConnection(): HomeConnection | null {
    const [state, setState] = useState<HomeConnection | null>(home ? "online" : null);
    useEffect(() => {
        if (!home) return;
        const off = EventsOn("home:status", (s: { online: boolean; signedOut: boolean }) => setState(connectionOf(s)));
        // The link may have come up, or failed, before this listener existed.
        const check = window.setTimeout(() => {
            (window as unknown as BackendWindow).go.main.App.HomeStatus()
                .then((s) => setState(connectionOf(s as HomeInfo)))
                .catch(() => {});
        }, 4000);
        return () => { off(); window.clearTimeout(check); };
    }, []);
    return state;
}

/** "abcd efgh" → "ABCD-EFGH", as it is shown on the other screen. */
export function formatPairCode(input: string): string {
    const clean = input.toUpperCase().replace(/[^0-9A-Z]/g, "").slice(0, 8);
    return clean.length > 4 ? `${clean.slice(0, 4)}-${clean.slice(4)}` : clean;
}
