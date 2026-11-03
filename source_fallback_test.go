package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"kazoo/backend"
)

// AUD-006: auto mode falls back from the quality badge's source, and the
// queue says so.
func TestDeliveryNote(t *testing.T) {
	cases := []struct {
		name, preferred, delivered, badgeErr string
		wantFrom, wantReason                 string
	}{
		{"no badge", "", "tidal", "", "", ""},
		{"badge source delivered", "qobuz", "qobuz", "", "", ""},
		{"badge source delivered, case differs", "Qobuz", "qobuz", "", "", ""},
		{"fallback with reason", "qobuz", "tidal", "qobuz community API returned status 404", "qobuz", "qobuz community API returned status 404"},
		{"fallback, badge source skipped", "Tidal", "qobuz", "", "tidal", "not available from that source"},
	}
	for _, c := range cases {
		from, reason := deliveryNote(c.preferred, c.delivered, c.badgeErr)
		if from != c.wantFrom || reason != c.wantReason {
			t.Errorf("%s: got (%q, %q), want (%q, %q)", c.name, from, reason, c.wantFrom, c.wantReason)
		}
	}
}

func TestSetItemDeliveryIsShownAndPersisted(t *testing.T) {
	downloadHarness(t, map[string]any{})
	backend.AddToQueueEx(backend.DownloadItem{ID: "fb", TrackName: "Song", ArtistName: "Artist"})
	backend.SetItemDelivery("fb", "tidal", "qobuz", "qobuz community API returned status 404")

	var got backend.DownloadItem
	for _, it := range backend.GetDownloadQueue().Queue {
		if it.ID == "fb" {
			got = it
		}
	}
	if got.Source != "tidal" || got.FallbackFrom != "qobuz" || got.FallbackReason == "" {
		t.Fatalf("delivery not recorded: %+v", got)
	}
}

// A pinned source that delivers is recorded as the source, with no fallback.
func TestRunnerRecordsPinnedSourceDelivery(t *testing.T) {
	a, _ := downloadHarness(t, map[string]any{"folderTemplate": ""})
	a.sourceDownloader = func(_ context.Context, req *DownloadRequest, _, _ string, _ <-chan string) (string, string, string, error) {
		out := filepath.Join(req.OutputDir, "Song.flac")
		if err := os.MkdirAll(req.OutputDir, 0o755); err != nil {
			return "", "", "", err
		}
		return out, "", "", os.WriteFile(out, make([]byte, 1024), 0o644)
	}
	backend.AddToQueueEx(backend.DownloadItem{ID: "pin", TrackName: "Song", ArtistName: "Artist", Service: "qobuz", ISRC: "qobuz_7"})
	runClaimed(t, a)

	for _, it := range backend.GetDownloadQueue().Queue {
		if it.ID == "pin" {
			if it.Source != "qobuz" || it.FallbackFrom != "" {
				t.Fatalf("pinned delivery recorded as source=%q fallback=%q (status %s, err %q)", it.Source, it.FallbackFrom, it.Status, it.ErrorMessage)
			}
			return
		}
	}
	t.Fatal("item missing from queue")
}
