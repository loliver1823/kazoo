package backend

import (
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func resetHifiCircuit() {
	hifiCircuit.Lock()
	hifiCircuit.until = map[string]time.Time{}
	hifiCircuit.Unlock()
}

func useFakeHifi(t *testing.T, first http.Handler, others ...http.Handler) []*httptest.Server {
	t.Helper()
	oldURLs := hifiBaseURLs
	oldClient := hifiClient
	var servers []*httptest.Server
	for _, handler := range append([]http.Handler{first}, others...) {
		srv := httptest.NewServer(handler)
		servers = append(servers, srv)
	}
	hifiBaseURLs = nil
	for _, srv := range servers {
		hifiBaseURLs = append(hifiBaseURLs, srv.URL)
	}
	resetHifiCircuit()
	hifiClient = &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{Renegotiation: tls.RenegotiateFreelyAsClient, MinVersion: tls.VersionTLS12}}}
	t.Cleanup(func() {
		hifiBaseURLs = oldURLs
		hifiClient = oldClient
		resetHifiCircuit()
		for _, srv := range servers {
			srv.Close()
		}
	})
	return servers
}

func TestFindHifiTrackRequiresExactISRC(t *testing.T) {
	var query string
	srv := useFakeHifi(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query = r.URL.Query().Get("i")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"items": []hifiTrack{
			{ID: 42, ISRC: "DIFFERENT", Duration: 100, AudioQuality: "LOSSLESS"},
			{ID: 43, ISRC: "USA2P1461155", Duration: 214, AudioQuality: "HI_RES_LOSSLESS"},
		}}})
	}))[0]
	track, err := FindHifiTrackByISRC("usa2p1461155")
	if err != nil {
		t.Fatal(err)
	}
	if track.ID != 43 || track.Duration != 214 || query != "USA2P1461155" {
		t.Fatalf("track = %+v, query = %q", track, query)
	}
	if track.AudioQuality != "HI_RES_LOSSLESS" || srv.URL == "" {
		t.Fatal("Tidal quality was not retained")
	}
}

func TestFindHifiTrackUsesNextHealthyGateway(t *testing.T) {
	useFakeHifi(t,
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "unavailable", http.StatusBadGateway) }),
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"data":{"items":[{"id":44,"isrc":"ABC123","duration":200,"audioQuality":"LOSSLESS"}]}}`))
		}),
	)
	track, err := FindHifiTrackByISRC("ABC123")
	if err != nil || track.ID != 44 {
		t.Fatalf("track = %+v, error = %v", track, err)
	}
}

func TestHifiDownloadUsesExactTrackAndFullManifest(t *testing.T) {
	manifest := base64.StdEncoding.EncodeToString([]byte(`{"mimeType":"audio/flac","codecs":"flac","urls":["https://audio.invalid/full.flac"]}`))
	useFakeHifi(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/track/" || r.URL.Query().Get("id") != "43" || r.URL.Query().Get("quality") != "HI_RES_LOSSLESS" {
			t.Fatalf("unexpected request: %s", r.URL.String())
		}
		_ = json.NewEncoder(w).Encode(TidalAPIResponseV2{Data: struct {
			TrackID           int64  `json:"trackId"`
			AssetPresentation string `json:"assetPresentation"`
			AudioMode         string `json:"audioMode"`
			AudioQuality      string `json:"audioQuality"`
			ManifestMimeType  string `json:"manifestMimeType"`
			ManifestHash      string `json:"manifestHash"`
			Manifest          string `json:"manifest"`
			BitDepth          int    `json:"bitDepth"`
			SampleRate        int    `json:"sampleRate"`
		}{TrackID: 43, AssetPresentation: "FULL", Manifest: manifest}})
	}))
	got, err := getHifiDownloadURL(hifiClient, 43, "HI_RES_LOSSLESS")
	if err != nil || !strings.HasPrefix(got, "MANIFEST:") {
		t.Fatalf("URL = %q, error = %v", got, err)
	}
}

// One dead gateway must not slow every track, and one track a gateway does
// not have must not rest it.
func TestHifiBreakerRestsOnlyUnhealthyGateways(t *testing.T) {
	parkedCalls, healthyCalls := 0, 0
	useFakeHifi(t,
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			parkedCalls++
			_, _ = w.Write([]byte("<!doctype html><title>Redirecting...</title>"))
		}),
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			healthyCalls++
			http.NotFound(w, r)
		}),
	)
	for range 3 {
		if _, err := getHifiDownloadURL(hifiClient, 43, "LOSSLESS"); err == nil {
			t.Fatal("no gateway had the track, but a URL was returned")
		}
	}
	if parkedCalls != 1 || healthyCalls != 3 {
		t.Fatalf("parked gateway asked %d times, healthy one %d; want 1 and 3", parkedCalls, healthyCalls)
	}
}

func TestHifiDownloadRefusesAnythingButTheFullExactTrack(t *testing.T) {
	for name, body := range map[string]string{
		"preview":         `{"data":{"trackId":43,"assetPresentation":"PREVIEW","manifest":"e30="}}`,
		"no presentation": `{"data":{"trackId":43,"manifest":"e30="}}`,
		"another track":   `{"data":{"trackId":44,"assetPresentation":"FULL","manifest":"e30="}}`,
		"no track ID":     `{"data":{"assetPresentation":"FULL","manifest":"e30="}}`,
	} {
		t.Run(name, func(t *testing.T) {
			useFakeHifi(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(body)) }))
			if got, err := getHifiDownloadURL(hifiClient, 43, "LOSSLESS"); err == nil {
				t.Errorf("accepted %q", got)
			}
		})
	}
}
