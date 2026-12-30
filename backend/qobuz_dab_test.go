package backend

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func resetDABCircuit() {
	dabCircuit.Lock()
	dabCircuit.until, dabCircuit.pause = time.Time{}, 0
	dabCircuit.Unlock()
}

func useFakeDAB(t *testing.T, handler http.Handler) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(handler)
	oldBase := dabBaseURL
	dabBaseURL = srv.URL
	resetDABCircuit()
	t.Cleanup(func() {
		dabBaseURL = oldBase
		srv.Close()
	})
	return srv
}

func TestDABResolvesAStreamURLWithTheExactQobuzTrackID(t *testing.T) {
	var requestedTrack, requestedQuality string
	srv := useFakeDAB(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/stream" {
			http.NotFound(w, r)
			return
		}
		requestedTrack = r.URL.Query().Get("trackId")
		requestedQuality = r.URL.Query().Get("quality")
		_ = json.NewEncoder(w).Encode(dabStreamResponse{StreamURL: srvURL(r) + "/audio"})
	}))
	got, err := NewQobuzDownloader().getQobuzDABDownloadURL(206269989, "27")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if requestedTrack != "206269989" || requestedQuality != "27" {
		t.Fatalf("track = %q quality = %q", requestedTrack, requestedQuality)
	}
	if got != srv.URL+"/audio" {
		t.Fatalf("URL = %q", got)
	}
}

func TestDABHealthFailureOpensBreakerWithoutPausingZarz(t *testing.T) {
	f := newFakeZarz(t)
	f.dl = qobuzOK
	_, _ = useFakeZarz(t, f)
	dabCalls := 0
	useFakeDAB(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		dabCalls++
		http.Error(w, "upstream unavailable", http.StatusBadGateway)
	}))
	for _, quality := range []string{"27", "7", "6"} {
		if _, err := NewQobuzDownloader().GetDownloadURL(206269989, quality, false); err != nil {
			t.Fatalf("quality %s: %v", quality, err)
		}
	}
	if dabCalls != 1 {
		t.Fatalf("DAB calls = %d, want one per circuit-breaker window", dabCalls)
	}
	if len(f.tickets) != 3 {
		t.Fatalf("Zarz tickets = %d, want one per independent quality request", len(f.tickets))
	}
}

func TestGetDownloadURLPrefersDABAndLeavesOtherSourcesAlone(t *testing.T) {
	f := newFakeZarz(t)
	f.dl = qobuzOK
	browser, _ := useFakeZarz(t, f)
	arcodCalls := 0
	useFakeArcod(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		arcodCalls++
		http.Error(w, "unexpected Arcod request", http.StatusBadGateway)
	}))
	srv := useFakeDAB(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/audio" {
			_, _ = w.Write([]byte("fLaC"))
			return
		}
		_ = json.NewEncoder(w).Encode(dabStreamResponse{StreamURL: srvURL(r) + "/audio"})
	}))
	got, err := NewQobuzDownloader().GetDownloadURL(206269989, "27", true)
	if err != nil {
		t.Fatalf("GetDownloadURL: %v", err)
	}
	if got != srv.URL+"/audio" {
		t.Fatalf("URL = %q", got)
	}
	if arcodCalls != 0 || browser.count() != 0 || len(f.tickets) != 0 {
		t.Fatalf("Arcod calls %d, browser checks %d, Zarz tickets %d", arcodCalls, browser.count(), len(f.tickets))
	}
}
