import { Gauge, ShieldCheck } from "lucide-react";
import { backend } from "../../wailsjs/go/models";
import { arcodText, zarzText } from "@/lib/service-limits";

/** What the two main download services still allow, and when that changes. */
export function ServiceLimitsLine({ limits, nowSecs }: { limits: backend.ServiceLimits; nowSecs: number }) {
    const share = Math.min(1, limits.hour_limit > 0 ? limits.hour_used / limits.hour_limit : 0);
    const day = limits.day_limit > 0 ? `${limits.day_used} of ${limits.day_limit} in 24 hours` : `${limits.day_used} in 24 hours`;
    return (
        <div className="mt-3 space-y-1.5 text-xs text-muted-foreground">
            <div className="flex items-center gap-2" title={`Asked for by this Kazoo: ${day}. Another Kazoo in your home shares the same limit but isn't counted here.`}>
                <Gauge className="h-3.5 w-3.5 shrink-0"/>
                <span><span className="font-medium text-foreground">Arcod</span> (fast): {arcodText(limits, nowSecs)}</span>
                <span className="h-1.5 w-20 shrink-0 overflow-hidden rounded-full bg-muted" aria-hidden="true">
                    <span className={`block h-full rounded-full ${share >= 1 || limits.blocked_to > nowSecs ? "bg-amber-500" : "bg-primary"}`} style={{ width: `${(limits.blocked_to > nowSecs ? 1 : share) * 100}%` }}/>
                </span>
                {limits.day_used > 0 && <span className="ml-auto shrink-0">{day}</span>}
            </div>
            <div className="flex items-center gap-2" title="Zarz is asked for songs Arcod doesn't have. It wants a check that a person is asking.">
                <ShieldCheck className="h-3.5 w-3.5 shrink-0"/>
                <span><span className="font-medium text-foreground">Zarz</span> (backup): {zarzText(limits, nowSecs)}</span>
            </div>
        </div>
    );
}
