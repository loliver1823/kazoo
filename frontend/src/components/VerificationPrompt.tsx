import { useEffect, useRef, useState } from "react";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { GetPendingVerification, HomeStatus, SubmitVerificationGrant } from "../../wailsjs/go/main/App";
import { BrowserOpenURL, EventsOff, EventsOn } from "../../wailsjs/runtime/runtime";
import { toastWithSound as toast } from "@/lib/toast-with-sound";
import { takeCheckRequest } from "@/lib/verification";
import { noteCheck } from "@/lib/auto-check";

// Community download verification. The backend opens the check in the
// browser and collects the result itself (from the callback, or for zarz
// from the solved challenge page). The paste field is the fallback for a
// page that stops at "copy this link" without Kazoo picking it up.
export function VerificationPrompt() {
    const [target, setTarget] = useState<string | null>(null);
    const [pasted, setPasted] = useState("");
    const [busy, setBusy] = useState(false);
    const [error, setError] = useState("");
    // Set when Kazoo stopped waiting: a link pasted soon after still works.
    const [notice, setNotice] = useState("");
    const open = useRef(false);
    useEffect(() => { open.current = target !== null; }, [target]);

    useEffect(() => {
        EventsOn("community:verify", (url: string) => {
            setTarget(url);
            setPasted("");
            setError("");
            setNotice("");
            setBusy(false);
            // Kazoo opens the page itself on the PC it runs on. A home library
            // runs elsewhere, so there the person who asked gets it here.
            if (takeCheckRequest()) {
                HomeStatus().then((home) => { if (home?.connected) BrowserOpenURL(url); }).catch(() => {});
            }
        });
        EventsOn("community:verified", () => {
            setTarget(null);
            noteCheck(true);
            toast.success("Verification complete - downloads unlocked");
        });
        EventsOn("community:verify-failed", (message: string) => {
            if (open.current) {
                setNotice(`${message} If you finish the check now, paste its link here.`);
                return;
            }
            toast.warning("Download verification not completed", { description: message, duration: 15000 });
        });
        // A verification that opened before this page connected (serve mode
        // starts the queue on launch) sent its event to no one.
        GetPendingVerification()
            .then((url) => { if (url) setTarget((current) => current ?? url); })
            .catch(() => {});
        return () => {
            EventsOff("community:verify");
            EventsOff("community:verified");
            EventsOff("community:verify-failed");
        };
    }, []);

    const submit = async () => {
        if (!pasted.trim() || busy) return;
        setBusy(true);
        setError("");
        try {
            await SubmitVerificationGrant(pasted);
            setTarget(null);
        } catch (err) {
            setError(String(err).replace(/^Error:\s*/, ""));
        } finally {
            setBusy(false);
        }
    };

    return (
        <Dialog open={target !== null} onOpenChange={(open) => { if (!open) setTarget(null); }}>
            {/* A stray click outside must not lose the prompt: the check keeps
                waiting and nothing else reopens it. X and Escape still close. */}
            <DialogContent className="sm:max-w-md" onInteractOutside={(e) => e.preventDefault()}>
                <DialogHeader>
                    <DialogTitle>One-time download verification</DialogTitle>
                    <DialogDescription>
                        A download service wants to check that a person is asking. Kazoo tries it by itself; if this stays open, choose Open the check. Downloads continue once it passes. If the page gives you a link to copy, paste it here.
                    </DialogDescription>
                </DialogHeader>
                <form
                    className="space-y-2"
                    onSubmit={(e) => {
                        e.preventDefault();
                        void submit();
                    }}
                >
                    <Input
                        aria-label="Verification link"
                        placeholder="grant=…"
                        value={pasted}
                        autoComplete="off"
                        spellCheck={false}
                        onChange={(e) => setPasted(e.target.value)}
                    />
                    {notice && <p className="text-sm text-muted-foreground">{notice}</p>}
                    {error && <p className="text-sm text-destructive">{error}</p>}
                </form>
                <DialogFooter>
                    <Button variant="outline" onClick={() => target && BrowserOpenURL(target)}>
                        Open the check
                    </Button>
                    <Button onClick={() => void submit()} disabled={!pasted.trim() || busy}>
                        {busy ? "Verifying…" : "Finish verification"}
                    </Button>
                </DialogFooter>
            </DialogContent>
        </Dialog>
    );
}
