import type { ReactNode } from "react";

// One release in a grid: the cover and title open it, the footer says what the
// library has of it (a quality stamp) or offers to get it.
export function ReleaseCard({ cover, title, sub, footer, dim, onOpen }: {
    cover: ReactNode; title: string; sub: string; footer?: ReactNode; dim?: boolean; onOpen: () => void;
}) {
    return (
        <div className="flex h-full flex-col rounded-lg bg-card p-3 transition hover:bg-accent">
            <button type="button" onClick={onOpen} title={title} className="flex min-w-0 flex-1 flex-col items-stretch justify-start text-left cursor-pointer">
                <div className={`aspect-square min-h-0 overflow-hidden mb-3 ${dim ? "opacity-60" : ""}`}>{cover}</div>
                <div className="text-sm font-semibold line-clamp-2">{title}</div>
                <div className="mt-0.5 text-xs text-muted-foreground line-clamp-2">{sub}</div>
            </button>
            {footer && <div className="mt-2">{footer}</div>}
        </div>
    );
}
