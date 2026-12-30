package backend

// Waiting out a source's break.
//
// A source on a scheduled break is not a failed track, but it is no reason to
// stop the queue either: the runner asks the other sources first, and only a
// track nobody else could deliver is parked here until the break ends. The
// other queued tracks keep going. The same goes for a source that wants its
// browser check done first: failing the whole queue for that helps no one.

import (
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// A source that announces no end, or a very short one, is asked again
	// after this long, doubling each time.
	parkFirstWait = time.Minute
	parkMaxWait   = 90 * time.Minute
	// After this many waits in a row the track fails with its reasons, so a
	// service that is gone for good can't keep a row queued forever.
	parkMaxRounds = 8

	parkWaitingMessage = "Every source for the queued tracks is on a break."
	parkCheckMessage   = "The queued tracks need a quick check first."
)

type parkedItem struct {
	untilMs int64
	rounds  int
	check   bool // waits for a browser check rather than a break
}

var (
	parkedMu    sync.Mutex // taken after downloadQueueLock, never before it
	parkedItems = map[string]parkedItem{}
)

var (
	reBreakMinutes = regexp.MustCompile(`(\d+)\s*minute`)
	reBreakSeconds = regexp.MustCompile(`(\d+)\s*second`)
	reCheckMinutes = regexp.MustCompile(`asking again in (\d+) min`)
)

// isCheckMessage reports whether an error text says a source is waiting for
// its browser check (signedSession.ensure).
func isCheckMessage(msg string) bool {
	lower := strings.ToLower(msg)
	return strings.Contains(lower, "browser check not completed") || strings.Contains(lower, "verification timed out")
}

// IsBreakMessage reports whether an error text describes a source's break.
func IsBreakMessage(msg string) bool {
	lower := strings.ToLower(msg)
	return strings.Contains(lower, "short break") || strings.Contains(lower, "scheduled") || strings.Contains(lower, "cooldown")
}

// breakWait reads the length of a break from its message, with a little
// slack; zero when the message doesn't say.
func breakWait(msg string) time.Duration {
	lower := strings.ToLower(msg)
	if m := reBreakMinutes.FindStringSubmatch(lower); m != nil {
		if n, err := strconv.Atoi(m[1]); err == nil && n < 24*60 {
			return time.Duration(n)*time.Minute + 15*time.Second
		}
	}
	if m := reBreakSeconds.FindStringSubmatch(lower); m != nil {
		if n, err := strconv.Atoi(m[1]); err == nil && n < 24*3600 {
			return time.Duration(n)*time.Second + 15*time.Second
		}
	}
	return 0
}

// SourceBreakWait is how long to wait for a source that just failed with msg:
// its recorded break, or the time its message gives. ok is false when the
// failure had nothing to do with a break.
func SourceBreakWait(service, msg string) (wait time.Duration, ok bool) {
	if left := ServiceCooldownRemaining(service); left > 0 {
		return left, true
	}
	if IsBreakMessage(msg) {
		return breakWait(msg), true
	}
	if isCheckMessage(msg) {
		if m := reCheckMinutes.FindStringSubmatch(msg); m != nil {
			n, _ := strconv.Atoi(m[1])
			return time.Duration(n) * time.Minute, true
		}
		return signedSessionVerifyCooldown, true
	}
	return 0, false
}

// parkItem schedules the next try. It reports false once the track has waited
// often enough.
func parkItem(id string, wait time.Duration, check bool) bool {
	parkedMu.Lock()
	defer parkedMu.Unlock()
	p := parkedItems[id]
	if p.rounds >= parkMaxRounds {
		delete(parkedItems, id)
		return false
	}
	wait = min(max(wait, parkFirstWait<<p.rounds), parkMaxWait)
	p.rounds++
	p.check = check
	p.untilMs = getCurrentTimeMillis() + wait.Milliseconds()
	parkedItems[id] = p
	return true
}

// ResumeAfterCheck lets the tracks that wait for a check go on now.
func ResumeAfterCheck() {
	parkedMu.Lock()
	for id, p := range parkedItems {
		if p.check {
			delete(parkedItems, id)
		}
	}
	parkedMu.Unlock()
	downloadQueueLock.Lock()
	markQueueChangedLocked()
	downloadQueueLock.Unlock()
}

func unparkItem(id string) {
	parkedMu.Lock()
	delete(parkedItems, id)
	parkedMu.Unlock()
}

// parkedUntil returns when a parked item may be tried again, 0 if it may now.
func parkedUntil(id string, nowMs int64) int64 {
	parkedMu.Lock()
	defer parkedMu.Unlock()
	if p, ok := parkedItems[id]; ok && p.untilMs > nowMs {
		return p.untilMs
	}
	return 0
}

func parkedForCheck(id string) bool {
	parkedMu.Lock()
	defer parkedMu.Unlock()
	return parkedItems[id].check
}

// ParkDownloadItem puts an item back in the queue until a break ends. After
// too many waits it fails with errorMsg instead.
func ParkDownloadItem(id string, wait time.Duration, errorMsg string) {
	parked := parkItem(id, wait, isCheckMessage(errorMsg))
	downloadQueueLock.Lock()
	for i := range downloadQueue {
		if downloadQueue[i].ID != id {
			continue
		}
		if parked {
			downloadQueue[i].Status = StatusQueued
			downloadQueue[i].ErrorMessage = ""
			downloadQueue[i].Progress = 0
			downloadQueue[i].Speed = 0
		} else {
			downloadQueue[i].Status = StatusFailed
			downloadQueue[i].EndTime = time.Now().Unix()
			downloadQueue[i].ErrorMessage = errorMsg
		}
		break
	}
	markQueueChangedLocked()
	downloadQueueLock.Unlock()
	requestQueuePersist()
}

// queueWaitLocked reports the moment the queue can go on when every queued
// track is waiting out a break, and 0 while anything can still download. The
// caller holds downloadQueueLock.
func queueWaitLocked(nowMs int64) (untilMs int64, message string) {
	for i := range downloadQueue {
		switch downloadQueue[i].Status {
		case StatusDownloading:
			return 0, ""
		case StatusQueued:
			until := parkedUntil(downloadQueue[i].ID, nowMs)
			if until == 0 || isItemDownloadActive(downloadQueue[i].ID) {
				return 0, ""
			}
			if untilMs == 0 || until < untilMs {
				untilMs = until
			}
			if parkedForCheck(downloadQueue[i].ID) {
				message = parkCheckMessage
			}
		}
	}
	if untilMs == 0 {
		return 0, ""
	}
	if message == "" {
		message = parkWaitingMessage
	}
	return untilMs, message
}
