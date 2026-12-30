/** "1h 42m" / "8m" / "under a minute" — compact enough for a banner or a chip. */
export function formatWait(seconds: number): string {
    if (seconds < 60) return "under a minute";
    const minutes = Math.ceil(seconds / 60);
    if (minutes < 60) return `${minutes}m`;
    const h = Math.floor(minutes / 60);
    const m = minutes % 60;
    return m === 0 ? `${h}h` : `${h}h ${m}m`;
}

/** "6h" / "3 days": rough, for waits that can take days. */
export function formatRetry(seconds: number): string {
    const hours = Math.ceil(seconds / 3600);
    if (hours <= 1) return formatWait(seconds);
    return hours < 48 ? `${hours}h` : `${Math.round(hours / 24)} days`;
}
