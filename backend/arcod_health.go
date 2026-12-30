package backend

import (
	"errors"
	"net/http"
	"regexp"
	"strings"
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
	// A label can close its songs to the country of arcod's account. After this
	// many songs of an artist on that label the rest is not asked for either.
	arcodBlockedAllowed = 5
	arcodBlockedFor     = 24 * time.Hour
	// Songs of this many artists blocked in a row: arcod itself has nothing.
	arcodBlockedArtists = 4
	// Other releases of a blocked song are often blocked too.
	arcodOtherReleases = 2
	arcodDownPause     = 15 * time.Minute
	arcodDownLongest   = time.Hour
)

var arcodHealth struct {
	sync.Mutex
	failures int
	last     int64 // the song that failed last: its other qualities don't count
	pause    time.Duration
	blocked  map[string]int // songs in a row blocked, by artist and label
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
	if err != nil && (IsDownloadCancelledError(err) || errors.Is(err, errArcodPaused)) {
		return // says nothing about arcod
	}
	arcodHealth.Lock()
	defer arcodHealth.Unlock()
	if err == nil {
		arcodHealth.failures, arcodHealth.last, arcodHealth.pause, arcodHealth.blocked = 0, 0, 0, nil
		return
	}
	Notef("arcod did not deliver song %d: %s", trackID, reAnyLink.ReplaceAllString(err.Error(), "(link)"))
	if trackID == arcodHealth.last || errors.Is(err, errQobuzEditionBlocked) {
		return
	}
	arcodHealth.last = trackID
	if arcodHealth.failures++; arcodHealth.failures >= arcodFailuresAllowed {
		leaveArcodLocked(now)
	}
}

// noteArcodBlocked counts a song that arcod has on none of its releases. owner
// is the artist and label (arcodOwner).
func noteArcodBlocked(owner string, now time.Time) {
	if owner == "" {
		return
	}
	arcodHealth.Lock()
	defer arcodHealth.Unlock()
	if arcodHealth.blocked == nil {
		arcodHealth.blocked = map[string]int{}
	}
	arcodHealth.blocked[owner]++
	if arcodHealth.blocked[owner] >= arcodBlockedAllowed {
		changeLimits(func(l *serviceLimitState) {
			if l.BlockedOwners == nil {
				l.BlockedOwners = map[string]int64{}
			}
			for other, until := range l.BlockedOwners {
				if until <= now.Unix() {
					delete(l.BlockedOwners, other)
				}
			}
			l.BlockedOwners[owner] = now.Add(arcodBlockedFor).Unix()
		})
		Notef("arcod may not deliver %s, not asked for it until tomorrow", owner)
	}
	if len(arcodHealth.blocked) >= arcodBlockedArtists {
		leaveArcodLocked(now)
	}
}

// arcodBlocks reports whether arcod had nothing by this artist on this label
// lately.
func arcodBlocks(owner string, now time.Time) bool {
	limitsMu.Lock()
	defer limitsMu.Unlock()
	return owner != "" && limits.BlockedOwners[owner] > now.Unix()
}

func arcodOwner(track QobuzTrack) string {
	artist, label := strings.TrimSpace(track.Performer.Name), strings.TrimSpace(track.Album.Label.Name)
	if artist == "" || label == "" {
		return ""
	}
	return artist + " (" + label + ")"
}

func leaveArcodLocked(now time.Time) {
	arcodHealth.pause = min(max(arcodDownPause, 2*arcodHealth.pause), arcodDownLongest)
	// Next time two songs decide: one alone may have a problem of its own.
	arcodHealth.failures, arcodHealth.last, arcodHealth.blocked = arcodFailuresAllowed-2, 0, nil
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
