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
	old := challengePagePollInterval
	challengePagePollInterval = 20 * time.Millisecond
	t.Cleanup(func() { challengePagePollInterval = old })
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

// Nobody may be in front of a home server, so a check waits until every song
// that needs none is done.
func TestAHomeServerAsksForTheCheckLast(t *testing.T) {
	resetVerificationState(t)
	resetQueue(t, DownloadItem{ID: "blocked", Status: StatusDownloading}, DownloadItem{ID: "easy", Status: StatusQueued})
	f := newFakeZarz(t)
	browser, _ := useFakeZarz(t, f)
	ChecksNeedAPerson.Store(true)
	t.Cleanup(func() { ChecksNeedAPerson.Store(false); checkWanted.Store(false) })

	_, err := zarzSession.ensure()
	if err == nil || browser.count() != 0 {
		t.Fatalf("err %v, %d checks opened while another song could go", err, browser.count())
	}
	ParkDownloadItem("blocked", time.Minute, "zarz verification failed: "+err.Error(), "failed")
	downloadQueueLock.Lock()
	downloadQueue[1].Status = StatusCompleted
	downloadQueueLock.Unlock()
	if otherTracksCanGo() {
		t.Fatal("a song waiting for the check holds the check back")
	}
	if _, err := zarzSession.ensure(); err != nil || browser.count() != 1 {
		t.Fatalf("with nothing else left: %v, %d checks", err, browser.count())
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
