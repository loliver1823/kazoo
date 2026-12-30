package backend

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"
)

func resetArcodHealth(t *testing.T) {
	t.Helper()
	reset := func() {
		arcodHealth.Lock()
		arcodHealth.failures, arcodHealth.blocked, arcodHealth.last, arcodHealth.good, arcodHealth.pause = 0, 0, 0, 0, 0
		arcodHealth.Unlock()
		arcodLimitUntil.Store(0)
		changeLimits(func(l *serviceLimitState) { *l = serviceLimitState{} })
	}
	reset()
	t.Cleanup(reset)
}

// Songs that arcod cannot deliver cost its allowance all the same. A queue of
// them stops after a few instead of using up the hour.
func TestArcodIsLeftAloneWhenItStopsDelivering(t *testing.T) {
	resetArcodHealth(t)
	asked := 0
	useFakeArcod(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		asked++
		w.WriteHeader(http.StatusBadGateway)
	}))
	ask := func(id int64) error {
		_, err := NewQobuzDownloader().arcodStream(id, "27")
		return err
	}
	for range 4 { // one song with a problem of its own
		_ = ask(1)
	}
	if arcodLimitUntil.Load() != 0 {
		t.Fatal("one song was enough to give up on arcod")
	}
	_, _ = ask(2), ask(3)
	if asked != 6 {
		t.Fatalf("asked %d times, want 6", asked)
	}
	if err := ask(4); !errors.Is(err, errArcodPaused) || asked != 6 {
		t.Fatalf("still asked: %v, %d", err, asked)
	}
	limits := GetServiceLimits(time.Now())
	if left := limits.BlockedTo - time.Now().Unix(); !limits.ArcodDown || left < 14*60 || left > 16*60 {
		t.Fatalf("limits %+v", limits)
	}

	// Later one song alone does not close it again, a second one does, for longer.
	arcodLimitUntil.Store(0)
	_ = ask(5)
	if arcodLimitUntil.Load() != 0 {
		t.Fatal("closed again after one song")
	}
	_ = ask(6)
	if left := time.Until(time.UnixMilli(arcodLimitUntil.Load())); left < 29*time.Minute || left > 31*time.Minute {
		t.Fatalf("second pause %v, want 30 minutes", left)
	}
}

func TestADeliveredSongClearsArcodsFailures(t *testing.T) {
	resetArcodHealth(t)
	broken := true
	useFakeArcod(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case broken:
			w.WriteHeader(http.StatusInternalServerError)
		case r.URL.Path == "/audio":
			_, _ = w.Write([]byte("fLaC"))
		default:
			_ = json.NewEncoder(w).Encode(arcodStreamResponse{URL: srvURL(r) + "/audio", MimeType: "audio/flac"})
		}
	}))
	q := NewQobuzDownloader()
	for id := int64(1); id <= 6; id++ {
		broken = id%3 != 0
		_, _ = q.arcodStream(id, "27")
	}
	if arcodLimitUntil.Load() != 0 {
		t.Fatal("arcod was given up although it delivers")
	}
}

func TestABadSongAsksArcodOnlyWhereItCanHelp(t *testing.T) {
	for status, want := range map[int]int{
		http.StatusBadGateway: 2, // the first quality and the plainest one
		http.StatusBadRequest: 3, // may well be the quality
		http.StatusNotFound:   1, // blocked in every quality
	} {
		resetArcodHealth(t)
		f := newFakeZarz(t)
		f.dl = func(w http.ResponseWriter, _ int) { w.WriteHeader(http.StatusNotFound) }
		useFakeZarz(t, f)
		asked := 0
		useFakeArcod(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			asked++
			w.WriteHeader(status)
		}))
		_, _ = NewQobuzDownloader().GetDownloadURL(1, "27", true)
		if asked != want {
			t.Errorf("status %d: asked %d times, want %d", status, asked, want)
		}
	}
}

func TestArcodsReasonIsNotedWithoutLinks(t *testing.T) {
	if got := reAnyLink.ReplaceAllString(`probe failed: Get "https://cdn.example/x?sig=secret": EOF`, "(link)"); strings.Contains(got, "secret") {
		t.Fatal(got)
	}
}

// Seen on 2026-12-31: arcod answered "not available" for every song and
// counted each one, so a queue used up the hour without a download.
func TestArcodIsLeftAloneWhenEverySongIsNotAvailable(t *testing.T) {
	resetArcodHealth(t)
	asked := 0
	useFakeArcod(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		asked++
		w.WriteHeader(http.StatusNotFound)
	}))
	for id := int64(1); id <= 100; id++ {
		_, _ = NewQobuzDownloader().arcodStream(id, "27")
	}
	if asked != arcodBlockedAllowed || !GetServiceLimits(time.Now()).ArcodDown {
		t.Fatalf("asked %d times, want %d; %+v", asked, arcodBlockedAllowed, GetServiceLimits(time.Now()))
	}
}

// One album that its label blocks is no reason to leave arcod alone.
func TestABlockedAlbumDoesNotStopArcod(t *testing.T) {
	resetArcodHealth(t)
	useFakeArcod(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/audio":
			_, _ = w.Write([]byte("fLaC"))
		case strings.HasSuffix(r.URL.Path, "/900"):
			_ = json.NewEncoder(w).Encode(arcodStreamResponse{URL: srvURL(r) + "/audio", MimeType: "audio/flac"})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	q := NewQobuzDownloader()
	if _, err := q.arcodStream(900, "27"); err != nil {
		t.Fatal(err)
	}
	for id := int64(1); id <= 20; id++ {
		_, _ = q.arcodStream(id, "27")
	}
	if arcodLimitUntil.Load() != 0 {
		t.Fatal("arcod was left alone although it still delivers")
	}
}
