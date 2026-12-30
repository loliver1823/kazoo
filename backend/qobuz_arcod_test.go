package backend

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func useFakeArcod(t *testing.T, handler http.Handler) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(handler)
	oldBase := arcodBaseURL
	arcodBaseURL = srv.URL
	arcodLimitUntil.Store(0)
	t.Cleanup(func() {
		arcodLimitUntil.Store(0)
		arcodBaseURL = oldBase
		srv.Close()
	})
	return srv
}

func TestArcodResolvesRequestedFLACQualityWithoutASession(t *testing.T) {
	var requestedQuality string
	srv := useFakeArcod(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/player/stream/64603786" {
			http.NotFound(w, r)
			return
		}
		requestedQuality = r.URL.Query().Get("quality")
		_ = json.NewEncoder(w).Encode(arcodStreamResponse{
			URL:      srvURL(r) + "/audio",
			MimeType: "audio/flac",
			Quality:  27,
			TrackID:  "64603786",
		})
	}))

	got, err := NewQobuzDownloader().getQobuzArcodDownloadURL(64603786, "27")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if requestedQuality != "27" {
		t.Fatalf("quality = %q, want 27", requestedQuality)
	}
	if got != srv.URL+"/audio" {
		t.Fatalf("URL = %q", got)
	}
}

// srvURL builds a same-origin stream URL without sharing a mutable server
// pointer with the request handler's initialization.
func srvURL(r *http.Request) string {
	return "http://" + r.Host
}

func TestArcodRejectsANonFLACResponse(t *testing.T) {
	useFakeArcod(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, `{"url":"http://%s/audio","mimeType":"audio/mpeg","quality":5}`, "example.invalid")
	}))
	_, err := NewQobuzDownloader().getQobuzArcodDownloadURL(1, "6")
	if err == nil || !strings.Contains(err.Error(), "not a FLAC stream") {
		t.Fatalf("error = %v", err)
	}
}

func TestProbeQobuzFLACStreamChecksAudioHeader(t *testing.T) {
	var mu sync.Mutex
	var ranges []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		ranges = append(ranges, r.Header.Get("Range"))
		mu.Unlock()
		if r.URL.Path == "/bad" {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = io.WriteString(w, "upstream connect")
			return
		}
		w.Header().Set("Content-Type", "audio/flac")
		_, _ = w.Write([]byte("fLaC\x00\x00\x00\x22rest-of-stream"))
	}))
	defer srv.Close()
	q := NewQobuzDownloader()
	if err := q.probeQobuzFLACStream(srv.URL + "/audio"); err != nil {
		t.Fatalf("valid FLAC probe: %v", err)
	}
	if err := q.probeQobuzFLACStream(srv.URL + "/bad"); err == nil || !strings.Contains(err.Error(), "502") {
		t.Fatalf("bad gateway error = %v", err)
	}
	if len(ranges) != 2 || ranges[0] != "bytes=0-3" || ranges[1] != "bytes=0-3" {
		t.Fatalf("ranges = %v", ranges)
	}
}

func TestGetDownloadURLPrefersArcodAndLeavesZarzAlone(t *testing.T) {
	f := newFakeZarz(t)
	f.dl = qobuzOK
	browser, _ := useFakeZarz(t, f)
	srv := useFakeArcod(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/audio" {
			_, _ = w.Write([]byte("fLaC"))
			return
		}
		_ = json.NewEncoder(w).Encode(arcodStreamResponse{URL: srvURL(r) + "/audio", MimeType: "audio/flac", Quality: 27})
	}))

	got, err := NewQobuzDownloader().GetDownloadURL(64603786, "27", true)
	if err != nil {
		t.Fatalf("GetDownloadURL: %v", err)
	}
	if got != srv.URL+"/audio" {
		t.Fatalf("URL = %q", got)
	}
	if browser.count() != 0 || len(f.tickets) != 0 {
		t.Fatalf("browser checks %d, Zarz tickets %d; browserless route must not open a session", browser.count(), len(f.tickets))
	}
}

func TestGetDownloadURLFallsBackToZarzAfterArcodAudio502(t *testing.T) {
	f := newFakeZarz(t)
	f.dl = qobuzOK
	browser, _ := useFakeZarz(t, f)
	useFakeArcod(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/audio" {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = io.WriteString(w, "upstream connect")
			return
		}
		_ = json.NewEncoder(w).Encode(arcodStreamResponse{URL: srvURL(r) + "/audio", MimeType: "audio/flac", Quality: 27})
	}))

	got, err := NewQobuzDownloader().GetDownloadURL(64603786, "27", true)
	if err != nil {
		t.Fatalf("GetDownloadURL: %v", err)
	}
	if got != "https://streaming-qobuz-std.akamaized.net/file?id=1" {
		t.Fatalf("URL = %q", got)
	}
	if browser.count() != 1 || len(f.tickets) != 1 {
		t.Fatalf("browser checks %d, Zarz tickets %d", browser.count(), len(f.tickets))
	}
}

// A label can block a recording on one release and leave it on another. The
// other one is used before the source that needs a check.
func TestABlockedEditionUsesTheSameRecordingElsewhere(t *testing.T) {
	f := newFakeZarz(t)
	f.dl = qobuzOK
	browser, _ := useFakeZarz(t, f)
	srv := useFakeArcod(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/audio":
			_, _ = w.Write([]byte("fLaC"))
		case strings.HasSuffix(r.URL.Path, "/3"):
			_ = json.NewEncoder(w).Encode(arcodStreamResponse{URL: srvURL(r) + "/audio", MimeType: "audio/flac", Quality: 27})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))

	q := NewQobuzDownloader()
	q.sameRecording = []int64{2, 3}
	got, err := q.GetDownloadURL(1, "27", true)
	if err != nil || got != srv.URL+"/audio" {
		t.Fatalf("URL = %q, %v", got, err)
	}
	if browser.count() != 0 || len(f.tickets) != 0 {
		t.Fatal("asked for a check although another release has the song")
	}
}

func TestOtherEditionsAreTheSameRecordingOnly(t *testing.T) {
	mk := func(id int64, isrc string, sec, bits int, explicit bool) QobuzTrack {
		return QobuzTrack{ID: id, ISRC: isrc, Duration: sec, MaximumBitDepth: bits, ParentalWarning: explicit}
	}
	got := otherQobuzEditions(mk(1, "USABC1", 200, 24, true), []QobuzTrack{
		mk(1, "USABC1", 200, 24, true), mk(2, "USABC1", 201, 24, true), mk(3, "USABC2", 200, 24, true),
		mk(4, "USABC1", 230, 24, true), mk(5, "USABC1", 200, 16, true), mk(6, "USABC1", 200, 24, false),
	})
	if len(got) != 1 || got[0] != 2 {
		t.Fatalf("got %v, want [2]", got)
	}
}

func TestArcodIsLeftAloneOnceItsHourlyLimitIsReached(t *testing.T) {
	asked := 0
	useFakeArcod(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		asked++
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	for range 3 {
		if _, err := NewQobuzDownloader().getQobuzArcodDownloadURL(1, "27"); err == nil {
			t.Fatal("no error")
		}
	}
	if asked != 1 {
		t.Fatalf("asked %d times, want 1", asked)
	}
}

// A home server has nobody in front of it: it waits for the hourly limit to
// end rather than asking for a check, unless someone asks for the check.
func TestAHomeServerWaitsForTheHourlyLimitBeforeAskingForACheck(t *testing.T) {
	f := newFakeZarz(t)
	f.dl = qobuzOK
	browser, _ := useFakeZarz(t, f)
	useFakeArcod(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	ChecksNeedAPerson.Store(true)
	t.Cleanup(func() { ChecksNeedAPerson.Store(false); checkWanted.Store(false) })

	_, err := NewQobuzDownloader().GetDownloadURL(1, "27", true)
	if err == nil || browser.count() != 0 {
		t.Fatalf("err %v, checks %d", err, browser.count())
	}
	if wait, ok := SourceBreakWait("qobuz", err.Error()); !ok || wait < 9*time.Minute || wait > 11*time.Minute {
		t.Fatalf("%v: wait %v %v, want about 10 minutes", err, wait, ok)
	}
	StartVerification()
	if _, err := NewQobuzDownloader().GetDownloadURL(1, "27", true); err != nil || browser.count() != 1 {
		t.Fatalf("after asking for the check: %v, checks %d", err, browser.count())
	}
}
