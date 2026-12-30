import { WifiOff } from "lucide-react";
import { getHome, useHomeConnection } from "@/lib/home";

/** Says why nothing loads when the home server is off or has let go of us. */
export function HomeBanner() {
    const connection = useHomeConnection();
    if (connection === null || connection === "online") return null;
    return (<div role="status" className="fixed top-12 left-1/2 z-50 -translate-x-1/2 animate-in fade-in slide-in-from-top-2">
      <div className="flex items-center gap-2.5 rounded-lg border border-amber-300 bg-amber-50 px-3.5 py-2 text-amber-700 shadow-lg dark:border-amber-800 dark:bg-amber-950 dark:text-amber-300">
        <WifiOff className="h-4 w-4 shrink-0"/>
        <p className="text-xs font-medium leading-tight">
          {connection === "offline"
            ? `Can't reach ${getHome()?.name || "the home library"}. Kazoo keeps trying.`
            : "This PC was removed from the home library. Disconnect it in Settings, Home library."}
        </p>
      </div>
    </div>);
}
