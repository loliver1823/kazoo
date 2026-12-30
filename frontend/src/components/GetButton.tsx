import { Check, Download } from "lucide-react";
import { Button } from "@/components/ui/button";
import { Spinner } from "@/components/ui/spinner";

export type GetState = "idle" | "getting" | "queued";

// The one way to fetch something that isn't in the library.
export function GetButton({ state, label = "Get", name, disabled, compact, onGet }: {
    state: GetState; label?: string; name: string; disabled?: boolean; compact?: boolean; onGet: () => void;
}) {
    return (
        <Button size="sm" variant={state === "queued" ? "secondary" : "default"} className={compact ? "shrink-0" : "w-full"}
            aria-label={state === "queued" ? `${name} is in the queue` : `${label} ${name}`}
            disabled={disabled || state !== "idle"} onClick={(e) => { e.stopPropagation(); onGet(); }}>
            {state === "getting" ? <Spinner className="h-4 w-4" /> : state === "queued" ? <Check className="h-4 w-4" /> : <Download className="h-4 w-4" />}
            {state === "getting" ? "Adding" : state === "queued" ? "In queue" : label}
        </Button>
    );
}
