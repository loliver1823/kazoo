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
)

func useFakeArcod(t *testing.T, handler http.Handler) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(handler)
	oldBase := arcodBaseURL
	arcodBaseURL = srv.URL
	t.Cleanup(func() {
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
