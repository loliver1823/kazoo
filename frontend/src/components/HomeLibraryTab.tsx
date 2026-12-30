import { useCallback, useEffect, useState } from "react";
import { Copy, HardDrive, Laptop, Plus, RefreshCw, Trash2, Unplug } from "lucide-react";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Spinner } from "@/components/ui/spinner";
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { HomeConnect, HomeDiscover, HomeDisconnect } from "../../wailsjs/go/main/App";
import { ClipboardSetText } from "../../wailsjs/runtime/runtime";
import type { main } from "../../wailsjs/go/models";
import { formatPairCode, getHome } from "@/lib/home";
import { toastWithSound as toast } from "@/lib/toast-with-sound";

type Person = { id: number; name: string; owner: boolean };
type Device = { id: number; personId: number; name: string; lastSeen: number };
type Overview = { server: { name: string; version: string }; me: Person; device: number; people: Person[]; devices: Device[] };

// These four run on the home server only, so they have no generated binding.
type HomeMethods = {
    HomeOverview(): Promise<Overview>;
    HomeInvitePerson(name: string): Promise<string>;
    HomeInviteDevice(): Promise<string>;
    HomeRemovePerson(id: number): Promise<void>;
    HomeRemoveDevice(id: number): Promise<void>;
};
const server = () => (window as unknown as { go: { main: { App: HomeMethods } } }).go.main.App;

const message = (err: unknown) => String(err).replace(/^Error:\s*/, "");

export function HomeLibraryTab() {
    return getHome() ? <Connected /> : <Connect />;
}

function Connect() {
    const [found, setFound] = useState<main.HomeFound[] | null>(null);
    const [address, setAddress] = useState("");
    const [manual, setManual] = useState(false);
    const [code, setCode] = useState("");
    const [busy, setBusy] = useState(false);
    const [error, setError] = useState("");

    const look = useCallback(() => {
        HomeDiscover().catch(() => []).then((result) => {
            const list = result ?? [];
            setFound(list);
            setAddress((a) => a || list[0]?.address || "");
            if (list.length === 0) setManual(true);
        });
    }, []);
    useEffect(() => { look(); }, [look]);

    const connect = async () => {
        setBusy(true);
        setError("");
        try {
            await HomeConnect(address, code);
            // Every page holds data from this PC's library: start over.
            window.location.reload();
        } catch (err) {
            setError(message(err));
            setBusy(false);
        }
    };

    return (<form className="max-w-lg space-y-5" onSubmit={(e) => { e.preventDefault(); void connect(); }}>
        <div className="space-y-1.5">
            <h2 className="text-lg font-semibold">Use one library at home</h2>
            <p className="text-sm text-muted-foreground">
                Connect to a Kazoo home library to share its music with everyone at home. Your playlists stay yours.
                This PC&apos;s own library is left as it is, and comes back if you disconnect.
            </p>
        </div>

        <div className="space-y-2">
            <div className="flex items-center justify-between">
                <Label htmlFor="home-address">Home library</Label>
                <Button type="button" variant="ghost" size="sm" className="gap-1.5" onClick={() => { setFound(null); look(); }} disabled={found === null}>
                    <RefreshCw className="h-3.5 w-3.5"/>Look again
                </Button>
            </div>
            {found === null && <p className="flex items-center gap-2 text-sm text-muted-foreground"><Spinner className="h-4 w-4"/>Looking on your network…</p>}
            {found?.map((f) => (
                <button key={f.address} type="button" aria-pressed={address === f.address} onClick={() => setAddress(f.address)}
                    className={`flex w-full items-center gap-3 rounded-md border px-3 py-2.5 text-left transition-colors ${address === f.address ? "border-primary bg-primary/10" : "hover:bg-muted/60"}`}>
                    <HardDrive className="h-5 w-5 shrink-0 text-muted-foreground"/>
                    <span className="min-w-0">
                        <span className="block truncate text-sm font-medium">{f.name}</span>
                        <span className="block truncate text-xs text-muted-foreground">{f.address}</span>
                    </span>
                </button>
            ))}
            {found?.length === 0 && <p className="text-sm text-muted-foreground">None found on this network. You can enter its address.</p>}
            {manual || found === null
                ? <Input id="home-address" placeholder="192.168.0.10" value={address} onChange={(e) => setAddress(e.target.value)} autoComplete="off" spellCheck={false} className={manual ? "" : "hidden"}/>
                : <Button type="button" variant="link" size="sm" className="h-auto p-0" onClick={() => setManual(true)}>Enter an address instead</Button>}
        </div>

        <div className="space-y-2">
            <Label htmlFor="home-code">Code</Label>
            <Input id="home-code" placeholder="ABCD-EFGH" value={code} onChange={(e) => setCode(formatPairCode(e.target.value))}
                autoComplete="off" spellCheck={false} className="w-44 font-mono text-lg tracking-widest"/>
            <p className="text-xs text-muted-foreground">The owner gets one in Settings, Home library, on their own Kazoo.</p>
        </div>
        {error && <p role="alert" className="text-sm text-destructive">{error}</p>}
        <Button type="submit" disabled={busy || !address.trim() || code.length !== 9}>{busy ? "Connecting…" : "Connect"}</Button>
    </form>);
}

type Removal = { title: string; text: string; run: () => Promise<unknown> };

function Connected() {
    const home = getHome()!;
    const [overview, setOverview] = useState<Overview | null>(null);
    const [error, setError] = useState("");
    const [name, setName] = useState("");
    const [lastInvite, setInvite] = useState<{ who: string; code: string; devices: number } | null>(null);
    const [removal, setRemoval] = useState<Removal | null>(null);
    const [busy, setBusy] = useState(false);

    const load = useCallback(() => server().HomeOverview().then(
        (o) => { setOverview(o); setError(""); },
        (err) => setError(message(err)),
    ), []);
    useEffect(() => { void load(); }, [load]);
    // A new device in the list means the code on screen has been used.
    const devices = overview?.devices.length ?? 0;
    const invite = lastInvite && devices <= lastInvite.devices ? lastInvite : null;
    const waiting = invite !== null;
    useEffect(() => {
        if (!waiting) return;
        const timer = window.setInterval(() => void load(), 4000);
        return () => window.clearInterval(timer);
    }, [waiting, load]);

    const run = async (action: () => Promise<unknown>) => {
        setBusy(true);
        try {
            await action();
            await load();
            return true;
        } catch (err) {
            toast.error(message(err));
            return false;
        } finally {
            setBusy(false);
        }
    };
    const disconnect: Removal = {
        title: `Disconnect from ${home.name}?`,
        text: "Kazoo goes back to this PC's own library. Your playlists stay on the home library.",
        run: async () => { await HomeDisconnect(); window.location.reload(); },
    };

    return (<div className="max-w-2xl space-y-6">
        <div className="flex flex-wrap items-center justify-between gap-3">
            <div>
                <h2 className="text-lg font-semibold">{home.name}</h2>
                <p className="text-sm text-muted-foreground">Connected as {home.person.name}{home.person.owner ? " (owner)" : ""}</p>
            </div>
            <Button variant="outline" className="gap-1.5" onClick={() => setRemoval(disconnect)}><Unplug className="h-4 w-4"/>Disconnect</Button>
        </div>
        {error && <p role="alert" className="text-sm text-destructive">{error}</p>}

        {invite && (<div role="status" className="rounded-lg border border-primary/40 bg-primary/10 p-4">
            <p className="text-sm">In {invite.who} Kazoo, open Settings, choose Connect to a home library, and enter this code within 10 minutes:</p>
            <div className="mt-2 flex items-center gap-3">
                <span className="select-text font-mono text-3xl font-semibold tracking-widest">{invite.code}</span>
                <Button variant="ghost" size="sm" className="gap-1.5" onClick={() => { void ClipboardSetText(invite.code); toast.success("Code copied"); }}><Copy className="h-4 w-4"/>Copy</Button>
            </div>
        </div>)}

        {overview?.people.map((p) => (
            <section key={p.id} className="space-y-2">
                <div className="flex min-h-9 items-center justify-between">
                    <h3 className="font-medium">{p.name}{p.id === overview.me.id && <span className="text-muted-foreground"> (you)</span>}</h3>
                    {p.id === overview.me.id
                        ? <Button variant="ghost" size="sm" className="gap-1.5" disabled={busy}
                            onClick={() => void run(async () => setInvite({ who: "your other device's", code: await server().HomeInviteDevice(), devices }))}><Plus className="h-4 w-4"/>Add a device</Button>
                        : <Button variant="ghost" size="sm" className="gap-1.5" disabled={busy}
                            onClick={() => setRemoval({ title: `Remove ${p.name}?`, text: `Their devices are signed out and their playlists are deleted. The shared music stays.`, run: () => server().HomeRemovePerson(p.id) })}><Trash2 className="h-4 w-4"/>Remove</Button>}
                </div>
                <ul className="divide-y rounded-md border">
                    {overview.devices.filter((d) => d.personId === p.id).map((d) => (
                        <li key={d.id} className="flex items-center gap-3 px-3 py-2 text-sm">
                            <Laptop className="h-4 w-4 shrink-0 text-muted-foreground"/>
                            <span className="min-w-0 flex-1 truncate">{d.name}</span>
                            {d.id === overview.device
                                ? <span className="text-xs text-muted-foreground">This PC</span>
                                : <Button variant="ghost" size="icon" className="h-7 w-7" aria-label={`Remove ${d.name}`} disabled={busy}
                                    onClick={() => setRemoval({ title: `Remove ${d.name}?`, text: "It needs a new code to connect again.", run: () => server().HomeRemoveDevice(d.id) })}><Trash2 className="h-4 w-4"/></Button>}
                        </li>
                    ))}
                </ul>
            </section>
        ))}

        {overview?.me.owner && (<form className="flex items-end gap-2" onSubmit={(e) => {
            e.preventDefault();
            const who = name.trim();
            void run(async () => { setInvite({ who: `${who}'s`, code: await server().HomeInvitePerson(who), devices }); setName(""); });
        }}>
            <div className="space-y-2">
                <Label htmlFor="home-person">Add someone</Label>
                <Input id="home-person" placeholder="Their name" value={name} maxLength={40} onChange={(e) => setName(e.target.value)} autoComplete="off" className="w-56"/>
            </div>
            <Button type="submit" disabled={busy || !name.trim()}>Get a code</Button>
        </form>)}

        <Dialog open={removal !== null} onOpenChange={(open) => { if (!open) setRemoval(null); }}>
            <DialogContent className="sm:max-w-md">
                <DialogHeader>
                    <DialogTitle>{removal?.title}</DialogTitle>
                    <DialogDescription>{removal?.text}</DialogDescription>
                </DialogHeader>
                <DialogFooter>
                    <Button variant="outline" onClick={() => setRemoval(null)}>Cancel</Button>
                    <Button variant="destructive" disabled={busy} onClick={() => { if (removal) void run(removal.run).then((ok) => { if (ok) setRemoval(null); }); }}>
                        {removal === disconnect || removal?.title.startsWith("Disconnect") ? "Disconnect" : "Remove"}
                    </Button>
                </DialogFooter>
            </DialogContent>
        </Dialog>
    </div>);
}
