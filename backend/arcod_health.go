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
	arcodDownPause       = 15 * time.Minute
	arcodDownLongest     = time.Hour
)

var arcodHealth struct {
	sync.Mutex
	failures int
	last     int64 // the song that failed last: its other qualities don't count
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
	noteArcodResult(trackID, err, time.Now())
	if err != nil {
		return "", err
	}
	return streamURL, nil
}

var reAnyLink = regexp.MustCompile(`https?://\S+`)

func noteArcodResult(trackID int64, err error, now time.Time) {
	if err != nil && (IsDownloadCancelledError(err) || errors.Is(err, errArcodPaused) || errors.Is(err, errQobuzEditionBlocked)) {
		return // says nothing about arcod
	}
	arcodHealth.Lock()
	defer arcodHealth.Unlock()
	if err == nil {
		arcodHealth.failures, arcodHealth.last, arcodHealth.pause = 0, 0, 0
		return
	}
	Notef("arcod did not deliver song %d: %s", trackID, reAnyLink.ReplaceAllString(err.Error(), "(link)"))
	if trackID == arcodHealth.last {
		return
	}
	arcodHealth.last = trackID
	if arcodHealth.failures++; arcodHealth.failures < arcodFailuresAllowed {
		return
	}
	arcodHealth.pause = min(max(arcodDownPause, 2*arcodHealth.pause), arcodDownLongest)
	// Next time two songs decide: one alone may have a problem of its own.
	arcodHealth.failures, arcodHealth.last = arcodFailuresAllowed-2, 0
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
