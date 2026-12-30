import type { TrackAvailability } from "@/types/api";
import { openExternal } from "@/lib/utils";
import { getAvailabilityLinkEntries } from "./availability-entries";
export function AvailabilityLinks({ availability }: {
    availability?: TrackAvailability;
}) {
    if (!availability) {
        return <p>Check Availability</p>;
    }
    const entries = getAvailabilityLinkEntries(availability);
    return (<div className="flex flex-col gap-1.5 w-[260px] max-w-[260px] pointer-events-auto">
            {entries.map((entry) => entry.found ? (<button key={entry.id} type="button" onClick={() => entry.url && openExternal(entry.url)} className="flex items-center gap-2 text-left text-xs hover:underline min-w-0 cursor-pointer" title={entry.url}>
                    {entry.icon}
                    <span className="truncate whitespace-nowrap leading-5 min-w-0">
                        {entry.url}
                    </span>
                </button>) : (<div key={entry.id} className="flex items-center gap-2 text-left text-xs min-w-0">
                    {entry.icon}
                    <span className="truncate whitespace-nowrap leading-5 min-w-0 text-red-500">
                        Not Found
                    </span>
                </div>))}
        </div>);
}
