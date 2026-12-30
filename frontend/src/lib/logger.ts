export type LogLevel = "info" | "success" | "warning" | "error" | "debug";
export interface LogEntry {
    timestamp: Date;
    level: LogLevel;
    message: string;
}
class Logger {
    private logs: LogEntry[] = [];
    private maxLogs = 500;
    private listeners: Set<() => void> = new Set();
    // Copy handed to React's useSyncExternalStore: the same array until the
    // next change, then rebuilt on demand.
    private snapshot: LogEntry[] | null = null;
    private addLog(level: LogLevel, message: string) {
        const entry: LogEntry = {
            timestamp: new Date(),
            level,
            message: message,
        };
        this.logs.push(entry);
        if (this.logs.length > this.maxLogs) {
            this.logs.shift();
        }
        this.notifyListeners();
    }
    info(message: string) {
        this.addLog("info", message);
    }
    success(message: string) {
        this.addLog("success", message);
    }
    warning(message: string) {
        this.addLog("warning", message);
    }
    error(message: string) {
        this.addLog("error", message);
    }
    debug(message: string) {
        this.addLog("debug", message);
    }
    getLogs(): LogEntry[] {
        return [...this.logs];
    }
    getSnapshot(): LogEntry[] {
        if (this.snapshot === null) {
            this.snapshot = [...this.logs];
        }
        return this.snapshot;
    }
    clear() {
        this.logs = [];
        this.notifyListeners();
    }
    subscribe(listener: () => void) {
        this.listeners.add(listener);
        return () => this.listeners.delete(listener);
    }
    private notifyListeners() {
        this.snapshot = null;
        this.listeners.forEach((listener) => listener());
    }
}
export const logger = new Logger();
