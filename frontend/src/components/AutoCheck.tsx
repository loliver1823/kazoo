import { useEffect, useRef } from "react";
import { HomeStatus, StartVerification } from "../../wailsjs/go/main/App";
import { useDownloadProgress } from "@/hooks/useDownloadProgress";
import { readLastCheck, shouldOpenCheck } from "@/lib/auto-check";
import { requestCheck } from "@/lib/verification";
import { toastWithSound as toast } from "@/lib/toast-with-sound";

// Opens the check for a home library when a song needs it and someone is using
// Kazoo on this PC (lib/auto-check.ts says when).
export function AutoCheck() {
    const needed = useDownloadProgress().needs_person === true;
    const lastInputAt = useRef(0);

    useEffect(() => {
        const present = () => { lastInputAt.current = Date.now(); };
        const events = ["pointermove", "pointerdown", "keydown", "wheel"] as const;
        for (const name of events) window.addEventListener(name, present, { passive: true, capture: true });
        return () => { for (const name of events) window.removeEventListener(name, present, { capture: true }); };
    }, []);

    useEffect(() => {
        if (!needed) return;
        let busy = false;
        const due = () => shouldOpenCheck({ needed: true, focused: document.hasFocus(), lastInputAt: lastInputAt.current, last: readLastCheck(), now: Date.now() });
        const timer = window.setInterval(async () => {
            if (busy || !due()) return;
            busy = true;
            try {
                // Only the app can open the browser; a page in a browser needs
                // a click for that and keeps its button.
                if ((await HomeStatus())?.connected && due()) {
                    requestCheck();
                    toast.info("Your downloads need a quick check. Opening it…");
                    await StartVerification();
                }
            } catch {
                // The button is still there.
            } finally {
                busy = false;
            }
        }, 1000);
        return () => window.clearInterval(timer);
    }, [needed]);

    return null;
}
