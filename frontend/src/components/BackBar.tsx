import { ArrowLeft } from "lucide-react";
import { Button } from "@/components/ui/button";

// The way back, pinned to the top of the page however far it is scrolled.
// Place it first in the element that holds the whole page: it stays pinned
// for as long as that element is on screen.
export function BackBar({ onBack, label = "Back" }: { onBack: () => void; label?: string }) {
    return (
        <div className="pointer-events-none sticky top-3 z-20">
            <Button variant="secondary" size="sm" className="pointer-events-auto -ml-2 rounded-full shadow-md" onClick={onBack}>
                <ArrowLeft className="h-4 w-4" /> {label}
            </Button>
        </div>
    );
}
