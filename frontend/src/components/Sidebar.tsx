import { useEffect, useRef, useState, type ComponentProps, type ReactNode, type RefObject } from "react";
import { SettingsIcon } from "@/components/ui/settings";
import { ActivityIcon, type ActivityIconHandle } from "@/components/ui/activity";
import { TerminalIcon } from "@/components/ui/terminal";
import { FileMusicIcon, type FileMusicIconHandle } from "@/components/ui/file-music";
import { FilePenIcon, type FilePenIconHandle } from "@/components/ui/file-pen";
import { FileTextIcon, type FileTextIconHandle } from "@/components/ui/file-text";
import { AudioLinesIcon, type AudioLinesIconHandle } from "@/components/ui/audio-lines";
import { ToolCaseIcon } from "@/components/ui/tool-case";
import { Download, Library, Search } from "lucide-react";
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuTrigger } from "@/components/ui/dropdown-menu";
import { Tooltip, TooltipContent, TooltipTrigger, } from "@/components/ui/tooltip";
import { Button } from "@/components/ui/button";
import { useServeCapabilities } from "@/lib/serve-mode";
import { GetDownloadQueueCounts } from "../../wailsjs/go/main/App";
export type PageType = "main" | "library" | "playlist-sync" | "queue" | "settings" | "debug" | "audio-analysis" | "audio-converter" | "audio-resampler" | "file-manager" | "lyrics-manager" | "projects" | "support";
interface SidebarProps {
    currentPage: PageType;
    onPageChange: (page: PageType) => void;
}
interface AnimatedIconHandle {
    startAnimation: () => void;
    stopAnimation: () => void;
}
// Tool menu icons animate while their item is hovered or focused.
function animateIcon(iconRef: RefObject<AnimatedIconHandle | null>, on: boolean) {
    if (on) iconRef.current?.startAnimation();
    else iconRef.current?.stopAnimation();
}
const TOOL_PAGES: PageType[] = ["audio-analysis", "audio-converter", "audio-resampler", "file-manager", "lyrics-manager", "debug"];
// One entry: an icon with its name beside it, or in a tooltip when the window
// is too narrow for names. Passes on what a menu trigger adds to it.
function NavButton({ label, icon, active, count = 0, ...rest }: { label: string; icon: ReactNode; active: boolean; count?: number } & ComponentProps<typeof Button>) {
    return (<Tooltip delayDuration={0}>
            <TooltipTrigger asChild>
                <Button variant="ghost" aria-label={count > 0 ? `${label}, ${count} in progress` : label} aria-current={active ? "page" : undefined} {...rest} className={`relative h-10 w-full justify-center gap-3 px-0 min-[1000px]:justify-start min-[1000px]:px-3 hover:bg-primary/10 hover:text-primary ${active ? "bg-primary/10 text-primary" : ""}`}>
                    {icon}
                    <span className="hidden min-[1000px]:inline">{label}</span>
                    {count > 0 && (<span className="absolute right-0 top-0 h-4 min-w-4 shrink-0 rounded-full bg-primary px-1 text-center text-[10px] font-semibold leading-4 text-primary-foreground min-[1000px]:static min-[1000px]:ml-auto">
                        {count > 99 ? "99+" : count}
                    </span>)}
                </Button>
            </TooltipTrigger>
            <TooltipContent side="right" className="min-[1000px]:hidden">
                <p>{label}</p>
            </TooltipContent>
        </Tooltip>);
}
export function Sidebar({ currentPage, onPageChange }: SidebarProps) {
    const caps = useServeCapabilities();
    // Live count of active work (queued + downloading) for the Queue badge.
    const [activeQueueCount, setActiveQueueCount] = useState(0);
    useEffect(() => {
        const poll = async () => {
            try {
                // Counts-only endpoint — polling the full queue marshalled
                // hundreds of rows every 2s and slowed the UI mid-download.
                const c = await GetDownloadQueueCounts();
                setActiveQueueCount((c?.queued || 0) + (c?.downloading || 0));
            }
            catch { /* backend not ready */ }
        };
        poll();
        const t = setInterval(poll, 2000);
        return () => clearInterval(t);
    }, []);
    const analyzerIconRef = useRef<ActivityIconHandle>(null);
    const resamplerIconRef = useRef<AudioLinesIconHandle>(null);
    const converterIconRef = useRef<FileMusicIconHandle>(null);
    const fileManagerIconRef = useRef<FilePenIconHandle>(null);
    const lyricsManagerIconRef = useRef<FileTextIconHandle>(null);
    return (<nav aria-label="Main" className="fixed left-0 top-0 z-30 flex h-full w-(--sidebar-w) flex-col gap-1 border-r border-border bg-card px-2 pb-3 pt-3">
            <div className="mb-3 hidden h-8 items-center px-3 text-lg font-bold min-[1000px]:flex">Kazoo</div>
            <div className="h-9 min-[1000px]:hidden"/>
            <NavButton label="Search" icon={<Search size={20}/>} active={currentPage === "main"} onClick={() => onPageChange("main")}/>
            <NavButton label="Library" icon={<Library size={20}/>} active={currentPage === "library"} onClick={() => onPageChange("library")}/>
            <NavButton label="Downloads" icon={<Download size={20}/>} active={currentPage === "queue"} count={activeQueueCount} onClick={() => onPageChange("queue")}/>
            <div className="mx-2 my-2 border-t border-border"/>
                <DropdownMenu>
                    <DropdownMenuTrigger asChild>
                        <NavButton label="Tools" icon={<ToolCaseIcon size={20}/>} active={TOOL_PAGES.includes(currentPage)}/>
                    </DropdownMenuTrigger>
                    <DropdownMenuContent side="right" sideOffset={14} className="min-w-50 ml-2">
                        {caps.audioAnalysis && (
                        <DropdownMenuItem onClick={() => onPageChange("audio-analysis")} className="gap-3 cursor-pointer py-2 px-3" onMouseEnter={() => animateIcon(analyzerIconRef, true)} onMouseLeave={() => animateIcon(analyzerIconRef, false)} onFocus={() => animateIcon(analyzerIconRef, true)} onBlur={() => animateIcon(analyzerIconRef, false)}>
                            <ActivityIcon ref={analyzerIconRef} size={16}/>
                            <span>Audio Quality Analyzer</span>
                        </DropdownMenuItem>
                        )}
                        {caps.audioResample && (
                        <DropdownMenuItem onClick={() => onPageChange("audio-resampler")} className="gap-3 cursor-pointer py-2 px-3" onMouseEnter={() => animateIcon(resamplerIconRef, true)} onMouseLeave={() => animateIcon(resamplerIconRef, false)} onFocus={() => animateIcon(resamplerIconRef, true)} onBlur={() => animateIcon(resamplerIconRef, false)}>
                            <AudioLinesIcon ref={resamplerIconRef} size={16}/>
                            <span>Audio Resampler</span>
                        </DropdownMenuItem>
                        )}
                        {caps.audioConvert && (
                        <DropdownMenuItem onClick={() => onPageChange("audio-converter")} className="gap-3 cursor-pointer py-2 px-3" onMouseEnter={() => animateIcon(converterIconRef, true)} onMouseLeave={() => animateIcon(converterIconRef, false)} onFocus={() => animateIcon(converterIconRef, true)} onBlur={() => animateIcon(converterIconRef, false)}>
                            <FileMusicIcon ref={converterIconRef} size={16}/>
                            <span>Audio Converter</span>
                        </DropdownMenuItem>
                        )}
                        {caps.fileRename && (
                        <DropdownMenuItem onClick={() => onPageChange("file-manager")} className="gap-3 cursor-pointer py-2 px-3" onMouseEnter={() => animateIcon(fileManagerIconRef, true)} onMouseLeave={() => animateIcon(fileManagerIconRef, false)} onFocus={() => animateIcon(fileManagerIconRef, true)} onBlur={() => animateIcon(fileManagerIconRef, false)}>
                            <FilePenIcon ref={fileManagerIconRef} size={16}/>
                            <span>File Organizer</span>
                        </DropdownMenuItem>
                        )}
                        {caps.lyricsFolder && (
                        <DropdownMenuItem onClick={() => onPageChange("lyrics-manager")} className="gap-3 cursor-pointer py-2 px-3" onMouseEnter={() => animateIcon(lyricsManagerIconRef, true)} onMouseLeave={() => animateIcon(lyricsManagerIconRef, false)} onFocus={() => animateIcon(lyricsManagerIconRef, true)} onBlur={() => animateIcon(lyricsManagerIconRef, false)}>
                            <FileTextIcon ref={lyricsManagerIconRef} size={16}/>
                            <span>Lyrics Manager</span>
                        </DropdownMenuItem>
                        )}
                        <DropdownMenuItem onClick={() => onPageChange("debug")} className="gap-3 cursor-pointer py-2 px-3">
                            <TerminalIcon size={16}/>
                            <span>Debug Logs</span>
                        </DropdownMenuItem>
                    </DropdownMenuContent>
                </DropdownMenu>
            <NavButton label="Settings" icon={<SettingsIcon size={20}/>} active={currentPage === "settings"} onClick={() => onPageChange("settings")}/>
        </nav>);
}
