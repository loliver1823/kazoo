// Decoded mono samples kept per analysed file so its spectrum can be redrawn
// with other FFT settings without re-reading the file. A batch analysis used
// to keep every file's samples for the whole session (tens of MB per track,
// unbounded); this is a least-recently-used cache with a byte budget (AUD-017).
// The entry just stored is never evicted, even when it alone exceeds the
// budget, so the file on screen can always be re-rendered.
export const SESSION_SAMPLE_CACHE_BYTES = 256 * 1024 * 1024;

export class AnalysisSampleCache {
    private readonly entries = new Map<string, Float32Array>();
    private bytes = 0;
    private readonly budgetBytes: number;

    constructor(budgetBytes: number) {
        this.budgetBytes = budgetBytes;
    }

    get totalBytes(): number {
        return this.bytes;
    }

    has(key: string): boolean {
        return this.entries.has(key);
    }

    // Returns the samples and marks them most recently used.
    get(key: string): Float32Array | null {
        const samples = this.entries.get(key);
        if (!samples) {
            return null;
        }
        this.entries.delete(key);
        this.entries.set(key, samples);
        return samples;
    }

    set(key: string, samples: Float32Array): void {
        this.delete(key);
        this.entries.set(key, samples);
        this.bytes += samples.byteLength;
        // Map iteration is insertion order, i.e. least recently used first.
        for (const [k, s] of this.entries) {
            if (this.bytes <= this.budgetBytes) {
                break;
            }
            if (k === key) {
                continue;
            }
            this.entries.delete(k);
            this.bytes -= s.byteLength;
        }
    }

    delete(key: string): void {
        const samples = this.entries.get(key);
        if (!samples) {
            return;
        }
        this.entries.delete(key);
        this.bytes -= samples.byteLength;
    }

    clear(): void {
        this.entries.clear();
        this.bytes = 0;
    }
}
