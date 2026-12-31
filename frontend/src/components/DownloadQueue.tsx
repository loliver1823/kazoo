import { formatWait } from "@/lib/wait";
import { memo, useCallback, useEffect, useRef, useState } from "react";
import { X, Download, Loader2, CheckCircle2, XCircle, Clock, FileCheck, Trash2, HardDrive, Zap, Timer, FileDown, Pause, Play, RotateCcw, AlertTriangle } from "lucide-react";
import { Button } from "@/components/ui/button";
import { Dialog, DialogContent, DialogHeader, DialogTitle, } from "@/components/ui/dialog";
import { Badge } from "@/components/ui/badge";
import { requestCheck } from "@/lib/verification";
import { ServiceLimitsLine } from "@/components/ServiceLimitsLine";
import { useDownloadProgress } from "@/hooks/useDownloadProgress";
import { refreshDownloadQueue as refreshQueue, useDownloadQueueData } from "@/hooks/useDownloadQueueData";
import { ClearCompletedDownloads, ClearAllDownloads, ExportFailedDownloads, SetQueuePaused, StartVerification, RemoveDownloadItems, RequeueDownloadItems, ForceStopDownloads } from "../../wailsjs/go/main/App";
import { toastWithSound as toast } from "@/lib/toast-with-sound";
import { backend } from "../../wailsjs/go/models";

const SOURCE_LABELS: Record<string, string> = { tidal: "Tidal", qobuz: "Qobuz", amazon: "Amazon" };

// Display name for a download source ("tidal" → "Tidal").
function sourceLabel(source: string): string {
    const key = source.trim().toLowerCase();
    return SOURCE_LABELS[key] || (key ? key[0].toUpperCase() + key.slice(1) : "another source");
}

const getStatusIcon = (status: string) => {
    switch (status) {
        case "downloading":
            return <Loader2 className="h-4 w-4 text-primary animate-spin"/>;
        case "completed":
            return <CheckCircle2 className="h-4 w-4 text-green-500"/>;
        case "failed":
            return <XCircle className="h-4 w-4 text-red-500"/>;
        case "skipped":
            return <FileCheck className="h-4 w-4 text-yellow-500"/>;
        case "queued":
            return <Clock className="h-4 w-4 text-muted-foreground"/>;
        default:
            return null;
    }
};
// Only what needs attention gets a badge: the icon says the rest.
const getStatusBadge = (status: string) => status === "failed"
    ? <Badge variant="destructive" className="text-xs">Failed</Badge>
    : null;

interface QueueRowProps {
    item: backend.DownloadItem;
    selected: boolean;
    onRowClick: (id: string, e: React.MouseEvent) => void;
    onRetry: (ids: string[]) => void;
    onRemove: (ids: string[]) => void;
}
// One song. Memoised: a long queue redraws only the songs that changed.
const QueueRow = memo(function QueueRow({ item, selected, onRowClick, onRetry, onRemove }: QueueRowProps) {
    return (<div onClick={(e) => onRowClick(item.id, e)}
            className={`border rounded-lg p-3 transition-colors cursor-pointer select-none ${selected ? "bg-accent ring-1 ring-primary" : "hover:bg-muted/30"}`}>
            <div className="flex items-start gap-3">
              <div className="mt-1">{getStatusIcon(item.status)}</div>

              <div className="flex-1 min-w-0">
                <div className="flex items-start justify-between gap-2 mb-1">
                  <div className="flex-1 min-w-0">
                    <p className="font-medium truncate">{item.track_name}</p>
                    <p className="text-sm text-muted-foreground truncate">
                      {item.artist_name}
                      {item.album_name && ` • ${item.album_name}`}
                    </p>
                  </div>
                  <div className="flex items-center gap-1.5 shrink-0">
                    {item.status === "downloading" && (
                      <button type="button" title="Cancel this download (no partial file is left behind)"
                        className="text-muted-foreground hover:text-destructive transition-colors cursor-pointer"
                        onClick={(e) => { e.stopPropagation(); ForceStopDownloads(); toast.info("Cancelling download…"); }}>
                        <XCircle className="h-4 w-4"/>
                      </button>
                    )}
                    {getStatusBadge(item.status)}
                    {item.status === "failed" && (
                      <Button size="sm" variant="secondary" className="h-8 text-xs gap-1.5" aria-label={`Retry ${item.track_name}`}
                        onClick={(e) => { e.stopPropagation(); onRetry([item.id]); }}>
                        <RotateCcw className="h-3.5 w-3.5"/> Retry
                      </Button>
                    )}
                    {(item.status === "failed" || item.status === "queued" || item.status === "skipped") && (
                      <Button size="sm" variant="ghost" className="h-8 text-xs gap-1.5" aria-label={`Remove ${item.track_name} from the queue`} title="Remove from the queue"
                        onClick={(e) => { e.stopPropagation(); onRemove([item.id]); }}>
                        <X className="h-3.5 w-3.5"/> Remove
                      </Button>
                    )}
                  </div>
                </div>


                {item.status === "downloading" && (() => {
                    // One bar from start to finish. Looking the song up and tagging
                    // it are part of downloading it, not steps to follow.
                    const pct = item.total_size > 0 && item.progress > 0 ? Math.min(100, (item.progress / item.total_size) * 100) : 0;
                    return (<div className="mt-2">
                      <div className="h-1.5 rounded-full bg-muted overflow-hidden">
                        <div role="progressbar" aria-label={`Downloading ${item.track_name}`} aria-valuenow={Math.round(pct)}
                          className="queue-bar-fill h-full rounded-full bg-primary relative overflow-hidden" style={{ width: `${Math.max(4, pct)}%` }}>
                          <div className="queue-bar-shimmer absolute inset-0 bg-gradient-to-r from-transparent via-white/40 to-transparent"/>
                        </div>
                      </div>
                      {item.note && <p className="mt-1 text-xs text-muted-foreground">{item.note}</p>}
                    </div>);
                })()}


                {item.status === "completed" && (<div className="mt-1 text-xs text-muted-foreground" title={item.file_path || undefined}>
                  {item.progress.toFixed(1)} MB{item.source && ` from ${sourceLabel(item.source)}`}
                </div>)}

                {item.status === "completed" && item.fallback_from && (<div className="mt-1.5 text-xs text-amber-600 dark:text-amber-400" title={item.fallback_reason || undefined}>
                  {sourceLabel(item.fallback_from)} (the quality badge's source) couldn't deliver
                  {item.fallback_reason ? `: ${item.fallback_reason}` : ""}. Downloaded from {sourceLabel(item.source || "")} instead.
                </div>)}


                {item.status === "skipped" && (<div className="mt-1 text-xs text-muted-foreground" title={item.file_path || undefined}>
                  {item.error_message || "Already in your library"}
                </div>)}


                {item.status === "failed" && item.error_message && (<div className="mt-1.5 text-xs text-red-500 bg-red-50 dark:bg-red-950/20 rounded px-2 py-1">
                  {item.error_message}
                </div>)}


              </div>
            </div>
          </div>);
});

// Shared queue view — rendered both as the Queue page (sidebar) and inside
// the legacy dialog. Polls while mounted.
export function DownloadQueueView({ onClose }: { onClose?: () => void }) {
    const queueInfo = useDownloadQueueData();
    // Also while other songs are still being tried, not only once all wait.
    const needsPerson = useDownloadProgress().needs_person === true;
    // Wall clock for the session timer and the waiting times.
    const [nowSecs, setNowSecs] = useState(() => Math.floor(Date.now() / 1000));
    useEffect(() => {
        const tick = setInterval(() => setNowSecs(Math.floor(Date.now() / 1000)), 1000);
        return () => clearInterval(tick);
    }, []);
    const handleClearHistory = async () => {
        try {
            await ClearCompletedDownloads();
        }
        catch (error) {
            toast.error(`Failed to clear history: ${error}`);
        }
        await refreshQueue();
    };
    const handleReset = async () => {
        try {
            await ClearAllDownloads();
            toast.success("Download queue reset");
        }
        catch (error) {
            toast.error(`Failed to reset queue: ${error}`);
        }
        await refreshQueue();
    };
    const handleExportFailed = async () => {
        try {
            const message = await ExportFailedDownloads();
            if (message.startsWith("Successfully")) {
                toast.success(message);
            }
            else if (message !== "Export cancelled") {
                toast.info(message);
            }
        }
        catch (error) {
            console.error("Failed to export:", error);
            toast.error(`Failed to export: ${error}`);
        }
    };
    const formatDuration = (startTimestamp: number) => {
        if (startTimestamp === 0)
            return "—";
        const durationSeconds = nowSecs - startTimestamp;
        const hours = Math.floor(durationSeconds / 3600);
        const minutes = Math.floor((durationSeconds % 3600) / 60);
        const seconds = durationSeconds % 60;
        if (hours > 0) {
            return `${hours}h ${minutes}m ${seconds}s`;
        }
        else if (minutes > 0) {
            return `${minutes}m ${seconds}s`;
        }
        else {
            return `${seconds}s`;
        }
    };
    const [filterStatus, setFilterStatus] = useState<string>("all");
    const [showAllDone, setShowAllDone] = useState(false);
    const toggleFilter = (status: string) => {
        setFilterStatus(prev => prev === status ? "all" : status);
    };
    // Active work first; in the unfiltered view, collapse the wall of
    // completed/skipped rows so queued and downloading items stay visible.
    const DONE_PREVIEW = 6;
    const baseQueue = queueInfo.queue.filter((item) => {
        if (filterStatus === "all")
            return true;
        return item.status === filterStatus;
    });
    const isTerminalOk = (s: string) => s === "completed" || s === "skipped";
    // The song being worked on leads, then the waiting ones, then what just
    // finished, newest first.
    const rank = (s: string) => (s === "downloading" ? 0 : isTerminalOk(s) ? 2 : 1);
    baseQueue.sort((a, b) => rank(a.status) - rank(b.status)
        || (isTerminalOk(a.status) ? (b.end_time || 0) - (a.end_time || 0) : 0));
    let hiddenDone = 0;
    let filteredQueue = baseQueue;
    if (filterStatus === "all" && !showAllDone) {
        const active = baseQueue.filter((i) => !isTerminalOk(i.status));
        const done = baseQueue.filter((i) => isTerminalOk(i.status));
        hiddenDone = Math.max(0, done.length - DONE_PREVIEW);
        filteredQueue = [...active, ...done.slice(0, DONE_PREVIEW)];
    }

    // Multi-select (ctrl toggles, shift ranges over the visible list).
    const [selected, setSelected] = useState<Set<string>>(new Set());
    const lastClickIdx = useRef(-1);
    const visibleIDs = useRef<string[]>([]);
    useEffect(() => { visibleIDs.current = filteredQueue.map((i) => i.id); });
    const onRowClick = useCallback((id: string, e: React.MouseEvent) => {
        const ids = visibleIDs.current;
        const index = ids.indexOf(id);
        const last = lastClickIdx.current;
        if (!e.shiftKey) lastClickIdx.current = index;
        const { shiftKey } = e;
        const toggle = e.ctrlKey || e.metaKey;
        setSelected((prev) => {
            if (shiftKey && last >= 0) {
                return new Set([...prev, ...ids.slice(Math.min(last, index), Math.max(last, index) + 1)]);
            }
            if (toggle) {
                const next = new Set(prev);
                if (next.has(id)) next.delete(id); else next.add(id);
                return next;
            }
            return prev.has(id) && prev.size === 1 ? new Set<string>() : new Set([id]);
        });
    }, []);

    const [retrying, setRetrying] = useState(false);
    const selectedItems = queueInfo.queue.filter((i) => selected.has(i.id));
    const retryable = selectedItems.filter((i) => i.status === "failed" || i.status === "skipped");

    // Failed/skipped items keep their metadata, so retry is just a requeue —
    // the backend runner picks them up again.
    const unselect = useCallback((ids: string[]) => setSelected((prev) => new Set([...prev].filter((id) => !ids.includes(id)))), []);
    const retry = useCallback(async (ids: string[]) => {
        if (!ids.length) return;
        setRetrying(true);
        try {
            await RequeueDownloadItems(ids);
            unselect(ids);
        } catch (error) {
            toast.error(`Failed to retry: ${error}`);
        } finally {
            setRetrying(false);
            await refreshQueue();
        }
    }, [unselect]);
    const failedIDs = queueInfo.queue.filter((i) => i.status === "failed").map((i) => i.id);

    const remove = useCallback(async (ids: string[]) => {
        try {
            await RemoveDownloadItems(ids);
            unselect(ids);
        } catch (error) {
            toast.error(`Failed to remove: ${error}`);
        }
        await refreshQueue();
    }, [unselect]);
    const removeSelected = async () => {
        if (!selectedItems.length) return;
        // An active download is cancelled and removed once it has stopped;
        // the call returns when that has happened.
        if (selectedItems.some((i) => i.status === "downloading")) toast.info("Stopping the download before removing it…");
        await remove(selectedItems.map((i) => i.id));
    };

    // Everything waits for the fast source: a check opens the backup meanwhile.
    const backupCheckHelps = !!queueInfo.limits && queueInfo.limits.blocked_to > nowSecs
        && queueInfo.limits.pass_until <= nowSecs && queueInfo.limits.refused_until <= nowSecs;

    const togglePause = async () => {
        await SetQueuePaused(!queueInfo.paused);
        await refreshQueue();
    };
    return (<div className="flex flex-col h-full min-h-0">
      <div className="px-6 pt-6 pb-4 border-b">
        <div className="flex items-center justify-between mb-4">
          <h2 className="text-lg font-semibold hover:text-primary transition-colors cursor-pointer" title="Click to reset the queue" onClick={handleReset}>Download Queue</h2>
          <div className="flex items-center gap-2">
            {failedIDs.length > 0 && (<Button variant="secondary" size="sm" className="h-8 text-xs gap-1.5" disabled={retrying} onClick={() => void retry(failedIDs)}
              title="Put every failed song back in the queue">
              <RotateCcw className="h-3.5 w-3.5"/>
              Retry all ({failedIDs.length})
            </Button>)}
            <Button variant="ghost" size="sm" className="h-7 text-xs gap-1.5" onClick={togglePause}
              title={queueInfo.paused ? "Resume downloads" : "Pause all downloads (current file finishes first)"}>
              {queueInfo.paused ? <Play className="h-3 w-3"/> : <Pause className="h-3 w-3"/>}
              {queueInfo.paused ? "Resume" : "Pause all"}
            </Button>
            {(queueInfo.completed_count > 0 || queueInfo.failed_count > 0 || queueInfo.skipped_count > 0) && (<Button variant="ghost" size="sm" className="h-7 text-xs gap-1.5" onClick={handleClearHistory}>
              <Trash2 className="h-3 w-3"/>
              Clear History
            </Button>)}
            {queueInfo.failed_count > 0 && (<Button variant="ghost" size="sm" className="h-7 text-xs gap-1.5" onClick={handleExportFailed}>
              <FileDown className="h-3 w-3"/>
              Export Failures
            </Button>)}
            {onClose && (<Button variant="ghost" size="icon" className="h-7 w-7 rounded-full hover:bg-muted" onClick={onClose}>
              <X className="h-4 w-4"/>
            </Button>)}
          </div>
        </div>


        <div className="flex items-center gap-4 text-sm">
          <div className={`flex items-center gap-1.5 cursor-pointer hover:opacity-80 transition-all select-none ${filterStatus === 'queued' ? 'bg-secondary px-2 py-0.5 rounded-md ring-1 ring-border' : ''}`} onClick={() => toggleFilter('queued')}>
            <Clock className="h-3.5 w-3.5 text-muted-foreground"/>
            <span className="text-muted-foreground">Queued:</span>
            <span className="font-semibold">{queueInfo.queued_count}</span>
          </div>
          <div className={`flex items-center gap-1.5 cursor-pointer hover:opacity-80 transition-all select-none ${filterStatus === 'completed' ? 'bg-green-500/10 px-2 py-0.5 rounded-md ring-1 ring-green-500/20' : ''}`} onClick={() => toggleFilter('completed')}>
            <CheckCircle2 className="h-3.5 w-3.5 text-green-500"/>
            <span className="text-muted-foreground">Completed:</span>
            <span className="font-semibold">{queueInfo.completed_count}</span>
          </div>
          <div className={`flex items-center gap-1.5 cursor-pointer hover:opacity-80 transition-all select-none ${filterStatus === 'skipped' ? 'bg-yellow-500/10 px-2 py-0.5 rounded-md ring-1 ring-yellow-500/20' : ''}`} onClick={() => toggleFilter('skipped')}>
            <FileCheck className="h-3.5 w-3.5 text-yellow-500"/>
            <span className="text-muted-foreground">Skipped:</span>
            <span className="font-semibold">{queueInfo.skipped_count}</span>
          </div>
          <div className={`flex items-center gap-1.5 cursor-pointer hover:opacity-80 transition-all select-none ${filterStatus === 'failed' ? 'bg-red-500/10 px-2 py-0.5 rounded-md ring-1 ring-red-500/20' : ''}`} onClick={() => toggleFilter('failed')}>
            <XCircle className="h-3.5 w-3.5 text-red-500"/>
            <span className="text-muted-foreground">Failed:</span>
            <span className="font-semibold">{queueInfo.failed_count}</span>
          </div>
        </div>


        {queueInfo.persist_error && (
          <div role="alert" className="flex items-start gap-2 mt-3 rounded-lg border border-red-500/40 bg-red-500/10 px-3 py-2 text-sm text-red-600 dark:text-red-300">
            <AlertTriangle className="h-4 w-4 shrink-0 mt-0.5"/>
            <span>Queue changes are not being saved — they will be lost on restart. {queueInfo.persist_error}</span>
          </div>
        )}

        {queueInfo.paused && (
          <div className="flex items-center gap-2 mt-3 rounded-lg border border-blue-500/40 bg-blue-500/10 px-3 py-2 text-sm text-blue-600 dark:text-blue-300">
            <Pause className="h-4 w-4 shrink-0"/>
            <span>Queue paused — downloads hold until you resume.</span>
          </div>
        )}

        {selected.size > 0 && (
          <div className="flex items-center gap-2 mt-3 rounded-lg bg-accent/60 border px-3 py-2 text-sm">
            <span className="text-muted-foreground">{selected.size} selected</span>
            <Button size="sm" variant="secondary" className="h-7 text-xs gap-1.5" disabled={!retryable.length || retrying} onClick={() => void retry(retryable.map((i) => i.id))}>
              <RotateCcw className="h-3 w-3"/> Retry ({retryable.length})
            </Button>
            <Button size="sm" variant="ghost" className="h-7 text-xs gap-1.5" onClick={removeSelected}>
              <Trash2 className="h-3 w-3"/> Remove
            </Button>
            <Button size="sm" variant="ghost" className="h-7 text-xs ml-auto" onClick={() => setSelected(new Set())}>
              Clear selection
            </Button>
          </div>
        )}

        {(queueInfo.cooldown || needsPerson) && (
          <div className="flex items-center gap-2 mt-3 rounded-lg border border-amber-500/40 bg-amber-500/10 px-3 py-2 text-sm text-amber-600 dark:text-amber-300">
            <Timer className="h-4 w-4 shrink-0"/>
            <span>
              {needsPerson
                ? "Some songs need a quick check that a person is asking. It opens once by itself while you use Kazoo, or when you press the button."
                : queueInfo.cooldown_message.includes("not delivering")
                ? `The fast source isn't delivering songs right now. Kazoo tries it again in ${formatWait(queueInfo.cooldown_secs || 0)}.`
                : queueInfo.cooldown_message.includes("hourly limit")
                ? `The fast source has reached its hourly limit. Kazoo goes on by itself in ${formatWait(queueInfo.cooldown_secs || 0)}.`
                : queueInfo.cooldown_message.includes("no more tries")
                ? `The check service says there were too many tries. Kazoo goes on by itself in ${formatWait(queueInfo.cooldown_secs || 0)}.`
                : queueInfo.cooldown_message.includes("someone")
                ? "These tracks need a quick check that a person is asking. It opens once by itself while you use Kazoo, or when you press the button."
                : queueInfo.needs_check
                ? `These tracks need a quick check in the browser. Kazoo asks again in ${formatWait(queueInfo.cooldown_secs || 0)}.`
                : `No source can deliver these tracks right now. Kazoo tries again in ${formatWait(queueInfo.cooldown_secs || 0)}.`}
            </span>
            {(needsPerson || queueInfo.needs_check || backupCheckHelps) && (
              <Button size="sm" variant="secondary" className="h-7 text-xs ml-auto shrink-0" onClick={() => { requestCheck(); StartVerification().catch(() => {}); toast.info("Opening the check…"); }}>
                {needsPerson || queueInfo.needs_check ? "Do the check now" : "Use the backup now (needs a check)"}
              </Button>
            )}
          </div>
        )}

        {queueInfo.limits && <ServiceLimitsLine limits={queueInfo.limits} nowSecs={nowSecs}/>}

        <div className="flex items-center gap-4 text-sm pt-3 mt-3 border-t">
          <div className="flex items-center gap-1.5">
            <HardDrive className="h-3.5 w-3.5 text-muted-foreground"/>
            <span className="text-muted-foreground">Downloaded:</span>
            <span className="font-semibold font-mono">
              {queueInfo.total_downloaded > 0 ? `${queueInfo.total_downloaded.toFixed(2)} MB` : "0.00 MB"}
            </span>
          </div>
          <div className="flex items-center gap-1.5">
            <Zap className="h-3.5 w-3.5 text-muted-foreground"/>
            <span className="text-muted-foreground">Speed:</span>
            <span className="font-semibold font-mono">
              {queueInfo.current_speed > 0 && queueInfo.is_downloading
            ? `${queueInfo.current_speed.toFixed(2)} MB/s`
            : "—"}
            </span>
          </div>
          <div className="flex items-center gap-1.5">
            <Timer className="h-3.5 w-3.5 text-muted-foreground"/>
            <span className="text-muted-foreground">Duration:</span>
            <span className="font-semibold font-mono">
              {queueInfo.session_start_time > 0 ? formatDuration(queueInfo.session_start_time) : "—"}
            </span>
          </div>
        </div>

      </div>


      <div className="flex-1 overflow-y-auto px-6 custom-scrollbar">
        <div className="space-y-2 py-4">
          {queueInfo.queue.length === 0 ? (<div className="text-center py-12 text-muted-foreground">
            <Download className="h-12 w-12 mx-auto mb-3 opacity-20"/>
            <p>No downloads in queue</p>
          </div>) : filteredQueue.length === 0 ? (<div className="text-center py-12 text-muted-foreground">
             <p>No downloads with status "{filterStatus}"</p>
             <Button variant="link" onClick={() => setFilterStatus("all")}>Clear filter</Button>
            </div>) : (filteredQueue.map((item) => (<QueueRow key={item.id} item={item} selected={selected.has(item.id)} onRowClick={onRowClick} onRetry={retry} onRemove={remove}/>)))}
          {hiddenDone > 0 && (
            <button type="button" onClick={() => setShowAllDone(true)}
              className="w-full text-center text-sm text-muted-foreground hover:text-foreground py-2 rounded-lg border border-dashed cursor-pointer transition-colors">
              Show {hiddenDone.toLocaleString()} more finished download{hiddenDone === 1 ? "" : "s"}
            </button>
          )}
          {showAllDone && filterStatus === "all" && queueInfo.queue.length > DONE_PREVIEW && (
            <button type="button" onClick={() => setShowAllDone(false)}
              className="w-full text-center text-sm text-muted-foreground hover:text-foreground py-2 rounded-lg border border-dashed cursor-pointer transition-colors">
              Collapse finished downloads
            </button>
          )}
        </div>
      </div>
    </div>);
}

// The full-page Queue view for the sidebar.
export function QueuePage() {
    return (<div className="h-full min-h-0">
      <DownloadQueueView />
    </div>);
}

interface DownloadQueueProps {
    isOpen: boolean;
    onClose: () => void;
}
export function DownloadQueue({ isOpen, onClose }: DownloadQueueProps) {
    return (<Dialog open={isOpen} onOpenChange={onClose}>
    <DialogContent className="max-w-[1200px] w-[95vw] max-h-[80vh] h-[80vh] flex flex-col p-0 gap-0 [&>button]:hidden">
      <DialogHeader className="sr-only">
        <DialogTitle>Download Queue</DialogTitle>
      </DialogHeader>
      <DownloadQueueView onClose={onClose}/>
    </DialogContent>
  </Dialog>);
}
