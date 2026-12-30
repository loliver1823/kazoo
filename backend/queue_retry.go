package backend

import "time"

// A failed song is tried again by itself: right after an outage it is often
// only an hour's wait, and songs do appear on a service later. Each wait is
// longer than the one before, and after the last the song stays failed.
var failedRetryWaits = []time.Duration{time.Hour, 6 * time.Hour, 24 * time.Hour, 3 * 24 * time.Hour, 7 * 24 * time.Hour}

// markFailedLocked marks a row as failed and plans its next try. The caller
// holds downloadQueueLock.
func markFailedLocked(item *DownloadItem, errorMsg string) {
	now := time.Now()
	item.Status = StatusFailed
	item.EndTime = now.Unix()
	item.ErrorMessage = errorMsg
	item.RetryAt = 0
	if item.SpotifyID != "" && item.Retries < len(failedRetryWaits) {
		item.RetryAt = now.Add(failedRetryWaits[item.Retries]).Unix()
	}
}

// RetryFailedDownloads puts the failed songs whose wait is over back in the
// queue. It waits for a time when nobody has to do a check for them.
func RetryFailedDownloads(now time.Time) int {
	due := func(item *DownloadItem) bool {
		return item.Status == StatusFailed && item.RetryAt > 0 && item.RetryAt <= now.Unix()
	}
	downloadQueueLock.RLock()
	n := 0
	for i := range downloadQueue {
		if due(&downloadQueue[i]) {
			n++
		}
	}
	downloadQueueLock.RUnlock()
	if n == 0 || !zarzSession.hasUsableSession() {
		return 0
	}
	n = 0
	downloadQueueLock.Lock()
	for i := range downloadQueue {
		if item := &downloadQueue[i]; due(item) {
			item.Status = StatusQueued
			item.ErrorMessage = ""
			item.Progress, item.Speed = 0, 0
			item.RetryAt = 0
			item.Retries++
			n++
		}
	}
	markQueueChangedLocked()
	downloadQueueLock.Unlock()
	requestQueuePersist()
	return n
}
