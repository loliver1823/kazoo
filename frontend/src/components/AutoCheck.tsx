import { useEffect, useRef } from "react";
import { HomeStatus, SomeoneAtPC, StartVerification } from "../../wailsjs/go/main/App";
import { useDownloadProgress } from "@/hooks/useDownloadProgress";
import { checkIsDue, PRESENT_FOR, readLastCheck } from "@/lib/auto-check";
import { requestCheck } from "@/lib/verification";
import { toastWithSound as toast } from "@/lib/toast-with-sound";

// Opens the check for a home library when a song needs it and someone is using
// this PC, in Kazoo or any other program (lib/auto-check.ts says when).
export function AutoCheck() {
    const progress = useDownloadProgress();
    const needed = progress.needs_person === true;
    const passWorked = progress.pass_worked === true;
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
        const due = () => checkIsDue({ last: readLastCheck(), passWorked, now: Date.now() });
        const inKazoo = () => document.hasFocus() && lastInputAt.current > 0 && Date.now() - lastInputAt.current <= PRESENT_FOR;
        const timer = window.setInterval(async () => {
            if (busy || !due()) return;
            busy = true;
            try {
                // Only the app can open the browser; a page in a browser needs
                // a click for that and keeps its button.
                if ((await HomeStatus())?.connected && (inKazoo() || await SomeoneAtPC()) && due()) {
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
    }, [needed, passWorked]);

    return null;
}
