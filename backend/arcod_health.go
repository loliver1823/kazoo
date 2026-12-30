package backend

import (
	"errors"
	"net/http"
	"regexp"
	"sync"
	"time"
)

// Arcod counts every request against its hourly allowance, also the ones it
// then does not deliver. When it has a bad day, asking for one song after the
// other uses up the hour for nothing, so after a few different songs in a row
// it is left alone for a while. The songs wait for it like they wait for the
// hourly limit.
const (
	arcodFailuresAllowed = 3
	// "Not available" is normal for a song its label blocks, so more of those
	// are needed before arcod itself is doubted.
	arcodBlockedAllowed = 5
	arcodDownPause      = 15 * time.Minute
	arcodDownLongest    = time.Hour
)

var arcodHealth struct {
	sync.Mutex
	failures int
	blocked  int
	last     int64 // the song that failed last: its other qualities don't count
	good     int64 // the song delivered last, to tell a blocked album from an outage
	pause    time.Duration
}

var (
	errArcodPaused = errors.New("arcod is left alone for now")
	// errArcodQuality: the answer may be different for another quality.
	errArcodQuality = errors.New("not in this quality")
)

// arcodStream asks arcod for a song and checks that audio really comes. The
// resolver can succeed while its shared upstream account pool returns 502.
func (q *QobuzDownloader) arcodStream(trackID int64, quality string) (string, error) {
	streamURL, err := q.getQobuzArcodDownloadURL(trackID, quality)
	if err == nil {
		err = q.probeQobuzFLACStream(streamURL)
	}
	if noteArcodResult(trackID, err, time.Now()) {
		q.checkArcodWithAKnownSong(quality)
	}
	if err != nil {
		return "", err
	}
	return streamURL, nil
}

var reAnyLink = regexp.MustCompile(`https?://\S+`)

// checkArcodWithAKnownSong settles whether a run of blocked songs is a blocked
// album or arcod having nothing at all.
func (q *QobuzDownloader) checkArcodWithAKnownSong(quality string) {
	arcodHealth.Lock()
	good := arcodHealth.good
	arcodHealth.Unlock()
	if good != 0 {
		if _, err := q.getQobuzArcodDownloadURL(good, quality); err == nil || IsDownloadCancelledError(err) || errors.Is(err, errArcodPaused) {
			return
		}
	}
	arcodHealth.Lock()
	defer arcodHealth.Unlock()
	leaveArcodLocked(time.Now())
}

// noteArcodResult keeps count. It reports true when so many songs in a row were
// blocked that arcod itself has to be checked.
func noteArcodResult(trackID int64, err error, now time.Time) (doubtful bool) {
	if err != nil && (IsDownloadCancelledError(err) || errors.Is(err, errArcodPaused)) {
		return false // says nothing about arcod
	}
	arcodHealth.Lock()
	defer arcodHealth.Unlock()
	if err == nil {
		arcodHealth.failures, arcodHealth.blocked, arcodHealth.last, arcodHealth.pause = 0, 0, 0, 0
		arcodHealth.good = trackID
		return false
	}
	Notef("arcod did not deliver song %d: %s", trackID, reAnyLink.ReplaceAllString(err.Error(), "(link)"))
	if trackID == arcodHealth.last {
		return false
	}
	arcodHealth.last = trackID
	if errors.Is(err, errQobuzEditionBlocked) {
		if arcodHealth.blocked++; arcodHealth.blocked < arcodBlockedAllowed {
			return false
		}
		arcodHealth.blocked = 0
		return true
	}
	if arcodHealth.failures++; arcodHealth.failures >= arcodFailuresAllowed {
		leaveArcodLocked(now)
	}
	return false
}

func leaveArcodLocked(now time.Time) {
	arcodHealth.pause = min(max(arcodDownPause, 2*arcodHealth.pause), arcodDownLongest)
	// Next time two songs decide: one alone may have a problem of its own.
	arcodHealth.failures, arcodHealth.blocked, arcodHealth.last = arcodFailuresAllowed-2, arcodBlockedAllowed-2, 0
	until := now.Add(arcodHealth.pause)
	arcodLimitUntil.Store(until.UnixMilli())
	changeLimits(func(l *serviceLimitState) { l.BlockedToMs, l.ArcodDown = until.UnixMilli(), true })
	Notef("arcod is not delivering, next try in %v", arcodHealth.pause)
}

// arcodIsDown reports whether arcod is left alone because it does not deliver,
// and not because its allowance is used up.
func arcodIsDown() bool {
	limitsMu.Lock()
	defer limitsMu.Unlock()
	return limits.ArcodDown
}

// arcodAgain is the next quality worth asking for after err, given how the
// tiers go down (27, 7, 6). Only the lowest one is, when the trouble may lie
// with the high ones, and none for a release that is blocked altogether.
func arcodAgain(err error, quality string) bool {
	switch {
	case err == nil, errors.Is(err, errArcodQuality):
		return true
	case errors.Is(err, errQobuzEditionBlocked), errors.Is(err, errArcodPaused):
		return false
	}
	return quality == "6"
}

func arcodStatusDependsOnQuality(status int) bool {
	return status == http.StatusBadRequest || status == http.StatusUnprocessableEntity
}
