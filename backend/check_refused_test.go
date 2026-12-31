package backend

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

func resetQueue(t *testing.T, items ...DownloadItem) {
	t.Helper()
	set := func(items []DownloadItem) {
		downloadQueueLock.Lock()
		downloadQueue = items
		downloadQueueLock.Unlock()
		parkedMu.Lock()
		parkedItems = map[string]parkedItem{}
		parkedMu.Unlock()
	}
	set(items)
	t.Cleanup(func() { set(nil) })
}

// The server may refuse before a check opens. It is then left alone for as long
// as it says, also when someone presses "Do the check now".
func TestARefusedCheckIsNotRepeated(t *testing.T) {
	resetVerificationState(t)
	resetQueue(t)
	f := newFakeZarz(t)
	f.bootstrapStatus = http.StatusTooManyRequests
	browser, _ := useFakeZarz(t, f)
	t.Cleanup(func() { checkWanted.Store(false) })

	_, err := zarzSession.ensure()
	if err == nil || !IsSignedSessionError(err) || !strings.Contains(err.Error(), checkRefusedText) {
		t.Fatalf("err = %v, want the refusal", err)
	}
	if wait, ok := SourceBreakWait("qobuz", "zarz verification failed: "+err.Error()); !ok || wait != checkRefusedWait {
		t.Fatalf("%v: wait %v %v", err, wait, ok)
	}
	StartVerification()
	if _, err := zarzSession.ensure(); err == nil || !strings.Contains(err.Error(), "asking again in 30 min") {
		t.Fatalf("second try: %v", err)
	}
	if len(f.bootstrapQueries) != 1 || browser.count() != 0 {
		t.Fatalf("asked %d times, %d checks opened", len(f.bootstrapQueries), browser.count())
	}

	zarzSession.mu.Lock()
	zarzSession.refusedUntil = time.Now().Add(-time.Second)
	zarzSession.verifyFailedAt = time.Time{}
	zarzSession.mu.Unlock()
	f.mu.Lock()
	f.bootstrapStatus, f.bootstrapSession = 0, true
	f.mu.Unlock()
	if _, err := zarzSession.ensure(); err != nil {
		t.Fatalf("after the refusal: %v", err)
	}
}

// Or while the check is open: the wait for it ends at once, not after minutes.
func TestARefusalEndsTheWaitForTheCheck(t *testing.T) {
	resetVerificationState(t)
	resetQueue(t)
	pollFast(t)
	f := newFakeZarz(t)
	f.srv.Config.Handler.(*http.ServeMux).HandleFunc("/v2/challenge", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "3540")
		w.WriteHeader(http.StatusTooManyRequests)
	})
	browser, _ := useFakeZarz(t, f)
	browser.ignore = true

	start := time.Now()
	_, err := zarzSession.ensure()
	if err == nil || !strings.Contains(err.Error(), "too many check attempts; asking again in 60 min") {
		t.Fatalf("err = %v, want the refusal", err)
	}
	if took := time.Since(start); took > 10*time.Second {
		t.Fatalf("the queue was held for %v", took)
	}
}

// Nobody may be in front of a home server, and a check lapses in minutes: it is
// only opened when someone asks for it, however long that takes.
func TestAHomeServerOpensACheckOnlyWhenSomeoneAsks(t *testing.T) {
	resetVerificationState(t)
	resetQueue(t, DownloadItem{ID: "x", SpotifyID: "sp", Status: StatusQueued})
	f := newFakeZarz(t)
	browser, _ := useFakeZarz(t, f)
	ChecksNeedAPerson.Store(true)
	t.Cleanup(func() { ChecksNeedAPerson.Store(false); checkWanted.Store(false) })
	changeLimits(func(l *serviceLimitState) { l.RefusedUntil = 0 }) // left by other tests

	for range parkMaxRounds + 2 {
		_, err := zarzSession.ensure()
		if err == nil || browser.count() != 0 || len(f.bootstrapQueries) != 0 {
			t.Fatalf("err %v, %d checks opened with nobody there", err, browser.count())
		}
		msg := "zarz verification failed: " + err.Error()
		wait, ok := SourceBreakWait("tidal", msg)
		if !ok {
			t.Fatalf("%q does not wait", msg)
		}
		ParkDownloadItem("x", wait, msg, "failed")
	}
	if q := GetDownloadQueue(); q.Queue[0].Status != StatusQueued || !q.NeedsCheck || q.CooldownMessage != parkPersonMessage {
		t.Fatalf("%s, needs check %v, %q", q.Queue[0].Status, q.NeedsCheck, q.CooldownMessage)
	}
	if !GetDownloadProgress().NeedsPerson {
		t.Fatal("the page is not told that a song waits for a person")
	}
	SetQueuePaused(true)
	paused := GetDownloadProgress().NeedsPerson
	SetQueuePaused(false)
	changeLimits(func(l *serviceLimitState) { l.RefusedUntil = time.Now().Add(time.Hour).Unix() })
	refused := GetDownloadProgress().NeedsPerson
	changeLimits(func(l *serviceLimitState) { l.RefusedUntil = 0 })
	if paused || refused {
		t.Fatalf("asks for a person while paused (%v) or refused (%v)", paused, refused)
	}

	// A request nobody needed any more has lapsed.
	StartVerification()
	checkWanted.atMs.Store(getCurrentTimeMillis() - checkRequestLasts.Milliseconds())
	if _, err := zarzSession.ensure(); err == nil || browser.count() != 0 {
		t.Fatalf("an old request opened a check: %v", err)
	}

	StartVerification()
	if parkedUntil("x", getCurrentTimeMillis()) != 0 {
		t.Fatal("the song still waits")
	}
	if GetDownloadProgress().NeedsPerson {
		t.Fatal("still asks for a person after someone started the check")
	}
	if _, err := zarzSession.ensure(); err != nil || browser.count() != 1 {
		t.Fatalf("after asking: %v, %d checks", err, browser.count())
	}
}

// Someone passed the check, and the service refuses the pass at once: they
// must not be asked again for every song, also not with "Do the check now".
func TestAPassRefusedRightAfterTheCheckIsNotAskedForAgain(t *testing.T) {
	resetVerificationState(t)
	resetQueue(t)
	f := newFakeZarz(t)
	f.bootstrapSession = true
	useFakeZarz(t, f)
	t.Cleanup(func() { checkWanted.Store(false) })
	if _, err := zarzSession.ensure(); err != nil {
		t.Fatal(err)
	}
	asked := len(f.bootstrapQueries)

	zarzSession.mu.Lock()
	zarzSession.personPassedAt = time.Now()
	zarzSession.mu.Unlock()
	zarzSession.invalidate(nil)
	if _, err := zarzSession.ensure(); err != nil {
		t.Fatalf("one refusal is checked again: %v", err)
	}
	asked++
	zarzSession.invalidate(nil)
	for range 2 {
		_, err := zarzSession.ensure()
		if err == nil || !strings.Contains(err.Error(), passRefusedText) {
			t.Fatalf("err = %v", err)
		}
		if wait, ok := SourceBreakWait("tidal", "zarz verification failed: "+err.Error()); !ok || wait != passRefusedPause {
			t.Fatalf("wait %v %v", wait, ok)
		}
		StartVerification()
	}
	if len(f.bootstrapQueries) != asked {
		t.Fatal("asked again")
	}
}

// A service may give one batch of songs per check. A pass that ends after its
// batch was used up, not refused: the next check is asked for as usual, however
// often that happens.
func TestAPassThatBroughtSongsIsUsedUpNotRefused(t *testing.T) {
	resetVerificationState(t)
	resetQueue(t)
	f := newFakeZarz(t)
	f.bootstrapSession = true
	useFakeZarz(t, f)
	t.Cleanup(func() { zarzSession.given.Store(0) })

	for batch := range 4 {
		if _, err := zarzSession.ensure(); err != nil {
			t.Fatalf("batch %d: %v", batch, err)
		}
		if GetDownloadProgress().PassWorked {
			t.Fatal("a new pass has brought nothing yet")
		}
		zarzSession.mu.Lock()
		zarzSession.personPassedAt = time.Now()
		zarzSession.mu.Unlock()
		zarzSession.given.Add(27)
		zarzSession.invalidate(nil)
		if !GetDownloadProgress().PassWorked {
			t.Fatal("the page is not told that the check brought songs")
		}
	}
}
