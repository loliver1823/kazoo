import type { ReactNode } from "react";
import type { TrackAvailability } from "@/types/api";
import { AmazonAvailabilityIcon, QobuzAvailabilityIcon, TidalAvailabilityIcon } from "./PlatformIcons";
export interface AvailabilityLinkEntry {
    id: string;
    found: boolean;
    url?: string;
    icon: ReactNode;
}
export function getAvailabilityLinkEntries(availability: TrackAvailability): AvailabilityLinkEntry[] {
    const tidalUrl = availability.tidal_url?.trim() || "";
    const qobuzUrl = availability.qobuz_url?.trim() || "";
    const amazonUrl = availability.amazon_url?.trim() || "";
    return [
        {
            id: "tidal",
            found: tidalUrl !== "",
            url: tidalUrl,
            icon: <TidalAvailabilityIcon className={`w-4 h-4 shrink-0 ${tidalUrl ? "text-green-500" : "text-red-500"}`}/>,
        },
        {
            id: "qobuz",
            found: qobuzUrl !== "",
            url: qobuzUrl,
            icon: <QobuzAvailabilityIcon className={`w-4 h-4 shrink-0 ${qobuzUrl ? "text-green-500" : "text-red-500"}`}/>,
        },
        {
            id: "amazon",
            found: amazonUrl !== "",
            url: amazonUrl,
            icon: <AmazonAvailabilityIcon className={`w-4 h-4 shrink-0 ${amazonUrl ? "text-green-500" : "text-red-500"}`}/>,
        },
    ];
}
export function hasAvailabilityLinks(availability?: TrackAvailability): boolean {
    if (!availability) {
        return false;
    }
    return getAvailabilityLinkEntries(availability).some((entry) => entry.found);
}
