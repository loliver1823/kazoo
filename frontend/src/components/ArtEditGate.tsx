import type { ReactNode } from "react";
import { useServeCapabilities } from "@/lib/serve-mode";

/**
 * Renders children only when the serve-mode imageSelection capability is
 * enabled. Desktop mode always enables it; serve mode starts locked down.
 * Used by ArtSection in LibraryPage to gate artwork editing controls.
 */
export function ArtEditGate({ children }: { children: ReactNode }) {
    const { imageSelection } = useServeCapabilities();
    if (!imageSelection) return null;
    return <>{children}</>;
}
