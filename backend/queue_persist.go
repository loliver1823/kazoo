package backend

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// --- Queue persistence ------------------------------------------------------
//
// The queue survives app restarts in queue.json. The contract:
//
//   - Ordered: every mutation bumps queueVersion under downloadQueueLock.
//     Writers are serialized by queueWriteMu and take their snapshot INSIDE
//     it, so a later write always carries state at least as new as an
//     earlier one — an old snapshot can never land on top of a newer file.
//   - Coalesced: background mutations only kick one persister goroutine; a
//     burst of changes (enqueueing a 300-track playlist) costs a few writes,
//     not 300 goroutines each rewriting the whole queue.
//   - Atomic: WriteFileAtomic (temp file, fsync, rename). A crash leaves the
//     old or the new file, never a truncated one. The replaced file is kept
//     as queue.json.bak and is the recovery source.
//   - Observable: every write error is recorded and reported through
//     DownloadQueueInfo.PersistError until a write succeeds; user-initiated
//     mutations also return it directly. A failed write is retried.

var (
	// queueRetryDelay spaces re-attempts after a failed write. Guarded by
	// queueStatusMu: the persister goroutine reads it while tests change it.
	queueRetryDelay = 5 * time.Second

	// queueVersion counts persisted-state mutations. Guarded by
	// downloadQueueLock.
	queueVersion uint64

	// queueWriteMu serializes queue.json writers. queueWrittenVersion is the
	// newest version durably on disk; both guarded by queueWriteMu.
	queueWriteMu        sync.Mutex
	queueWrittenVersion uint64

	queueStatusMu   sync.RWMutex
	queueWriteErr   error // last write failed (cleared by a good write)
	queueLoadErr    error // startup could not read the saved queue (sticky)
	queueRetryArmed bool

	queuePersistKick = make(chan struct{}, 1)
	queuePersistOnce sync.Once

	// writeQueueFile performs the durable write; tests substitute failures
	// and delays here.
	writeQueueFile = func(path string, data []byte) error {
		return WriteFileAtomic(path, data, 0o644, AtomicWriteOptions{BackupPath: path + ".bak"})
	}
)

// queueFilePath resolves queue.json in the app directory. A variable so
// tests can pin it inside their temporary directory.
var queueFilePath = func() (string, error) {
	dir, err := EnsureAppDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "queue.json"), nil
}

// markQueueChangedLocked records that the persisted queue state changed.
// Callers hold downloadQueueLock for writing.
func markQueueChangedLocked() {
	queueVersion++
}

// requestQueuePersist asks the persister to write the latest queue state.
// It never blocks; requests made while a write is pending coalesce.
func requestQueuePersist() {
	queuePersistOnce.Do(func() { go queuePersister() })
	select {
	case queuePersistKick <- struct{}{}:
	default:
	}
}

func queuePersister() {
	for range queuePersistKick {
		if err := FlushDownloadQueue(); err != nil {
			Dbgf("queue persistence failed: %v\n", err)
			scheduleQueueRetry()
		}
	}
}

// scheduleQueueRetry re-attempts a failed write later, so a transient disk
// error does not leave the file stale until the next unrelated change.
func scheduleQueueRetry() {
	queueStatusMu.Lock()
	if queueRetryArmed {
		queueStatusMu.Unlock()
		return
	}
	queueRetryArmed = true
	delay := queueRetryDelay
	queueStatusMu.Unlock()
	time.AfterFunc(delay, func() {
		queueStatusMu.Lock()
		queueRetryArmed = false
		queueStatusMu.Unlock()
		requestQueuePersist()
	})
}

// FlushDownloadQueue writes the current queue to disk now and returns the
// result. It is a no-op when the newest state is already durable.
func FlushDownloadQueue() error {
	queueWriteMu.Lock()
	defer queueWriteMu.Unlock()

	downloadQueueLock.RLock()
	version := queueVersion
	snapshot := make([]DownloadItem, len(downloadQueue))
	copy(snapshot, downloadQueue)
	downloadQueueLock.RUnlock()

	queueStatusMu.RLock()
	failing := queueWriteErr != nil
	queueStatusMu.RUnlock()
	if version == queueWrittenVersion && !failing {
		return nil
	}

	err := writeQueueSnapshot(snapshot)
	queueStatusMu.Lock()
	queueWriteErr = err
	queueStatusMu.Unlock()
	if err != nil {
		return err
	}
	queueWrittenVersion = version
	return nil
}

func writeQueueSnapshot(snapshot []DownloadItem) error {
	path, err := queueFilePath()
	if err != nil {
		return fmt.Errorf("queue not saved: %w", err)
	}
	data, err := json.Marshal(snapshot)
	if err != nil {
		return fmt.Errorf("queue not saved: %w", err)
	}
	if err := writeQueueFile(path, data); err != nil {
		return fmt.Errorf("queue not saved: %w", err)
	}
	return nil
}

// QueuePersistError describes why the queue on disk may not match what is
// shown ("" when it does).
func QueuePersistError() string {
	queueStatusMu.RLock()
	defer queueStatusMu.RUnlock()
	var parts []string
	if queueWriteErr != nil {
		parts = append(parts, queueWriteErr.Error())
	}
	if queueLoadErr != nil {
		parts = append(parts, queueLoadErr.Error())
	}
	return strings.Join(parts, "; ")
}

// LoadDownloadQueue restores the persisted queue at startup. Items that were
// mid-download when the app closed go back to "queued".
//
// Recovery order: queue.json, then queue.json.bak (the copy the last write
// replaced). An unreadable primary is moved aside as queue.json.corrupt-<ts>
// rather than overwritten, so nothing is silently destroyed. The returned
// error (also reported through QueuePersistError) is non-nil only when saved
// state could not be restored.
func LoadDownloadQueue() error {
	path, err := queueFilePath()
	if err != nil {
		err = fmt.Errorf("saved queue not loaded: %w", err)
		setQueueLoadErr(err)
		return err
	}
	removeStaleQueueTemps(path)

	items, primaryErr := readQueueFile(path)
	recovered := false
	var loadErr error
	if primaryErr != nil {
		corrupt := !errors.Is(primaryErr, os.ErrNotExist)
		if corrupt {
			aside := path + ".corrupt-" + strconv.FormatInt(time.Now().Unix(), 10)
			if mvErr := os.Rename(path, aside); mvErr != nil {
				aside = path
			}
			loadErr = fmt.Errorf("saved queue was unreadable (%v); kept as %s", primaryErr, filepath.Base(aside))
		}
		backupItems, backupErr := readQueueFile(path + ".bak")
		switch {
		case backupErr == nil:
			// Either the damaged primary or a write interrupted between its
			// two renames; the backup is the newest complete state.
			items, recovered = backupItems, true
			if corrupt {
				Dbgf("queue.json unreadable, restored the previous copy: %v\n", primaryErr)
			}
			loadErr = nil
		case errors.Is(backupErr, os.ErrNotExist):
			items = nil // no backup (first run, or only the damaged primary)
		default:
			items = nil
			if loadErr == nil {
				loadErr = fmt.Errorf("saved queue backup was unreadable: %v", backupErr)
			}
		}
	}

	for i := range items {
		if items[i].Status == StatusDownloading {
			items[i].Status = StatusQueued
			items[i].Progress = 0
		}
		items[i].Speed = 0
	}

	queueWriteMu.Lock()
	downloadQueueLock.Lock()
	downloadQueue = items
	queueVersion++
	if !recovered {
		// What was read is what is on disk.
		queueWrittenVersion = queueVersion
	}
	downloadQueueLock.Unlock()
	queueWriteMu.Unlock()

	setQueueLoadErr(loadErr)
	if recovered {
		// Re-create the primary from the recovered copy right away.
		if err := FlushDownloadQueue(); err != nil && loadErr == nil {
			return err
		}
	}
	return loadErr
}

func setQueueLoadErr(err error) {
	queueStatusMu.Lock()
	queueLoadErr = err
	queueStatusMu.Unlock()
}

func readQueueFile(path string) ([]DownloadItem, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var items []DownloadItem
	if err := json.Unmarshal(data, &items); err != nil {
		return nil, fmt.Errorf("%s: %w", filepath.Base(path), err)
	}
	return items, nil
}

// removeStaleQueueTemps deletes temporary files left by a write that was
// interrupted before its rename; they were never the queue of record.
func removeStaleQueueTemps(path string) {
	matches, _ := filepath.Glob(filepath.Join(filepath.Dir(path), "."+filepath.Base(path)+".tmp-*"))
	for _, m := range matches {
		_ = os.Remove(m)
	}
}
