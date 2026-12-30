package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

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

// The normal app path asks the independent Tidal gateways first; a custom
// Tidal instance is used on its own.
func TestTidalDownloaderPrefersIndependentGateways(t *testing.T) {
	if !newTidalDownloader("").HifiFirst() || !newTidalDownloader("  ").HifiFirst() {
		t.Error("the default Tidal path skips the independent gateways")
	}
	if newTidalDownloader("https://tidal.example.test").HifiFirst() {
		t.Error("a custom Tidal instance must not be bypassed")
	}
}

// Queue notes lead with the actual reason, and a long one is cut on a
// character boundary.
func TestFirstLineKeepsTheReason(t *testing.T) {
	got := firstLine("Download failed: failed to get download URL: zarz verification failed: browser check not completed; asking again in 8 min\nstack")
	if got != "zarz verification failed: browser check not completed; asking again in 8 min" {
		t.Fatalf("firstLine = %q", got)
	}
	if got := firstLine("Download failed: "); got != "Download failed:" {
		t.Fatalf("a bare wrapper became %q", got)
	}
	if got := firstLine("  "); got != "no reason given" {
		t.Fatalf("blank reason became %q", got)
	}
	long := strings.Repeat("—", 130)
	cut := firstLine(long)
	if !utf8.ValidString(cut) || utf8.RuneCountInString(cut) != 120 || !strings.HasSuffix(cut, "...") {
		t.Fatalf("long reason cut to %d runes, valid UTF-8 %v", utf8.RuneCountInString(cut), utf8.ValidString(cut))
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

// A failed attempt inside the runner's source walk must not paint the item
// "failed" while other sources are still to be tried; a standalone
// DownloadTrack call still records its own failure.
func TestQueueAttemptFailureLeavesStatusToTheRunner(t *testing.T) {
	a, music := downloadHarness(t, map[string]any{})
	a.sourceDownloader = func(_ context.Context, _ *DownloadRequest, _, _ string, _ <-chan string) (string, string, string, error) {
		return "", "", "", errors.New("qobuz community API returned status 404")
	}
	status := func(id string) string {
		for _, it := range backend.GetDownloadQueue().Queue {
			if it.ID == id {
				return string(it.Status)
			}
		}
		return ""
	}

	backend.AddToQueueEx(backend.DownloadItem{ID: "walk", TrackName: "Song", ArtistName: "Artist", Service: "qobuz", ISRC: "QZTEST000001"})
	resp, _ := a.DownloadTrack(DownloadRequest{Service: "qobuz", ItemID: "walk", TrackName: "Song", ArtistName: "Artist",
		ISRC: "QZTEST000001", OutputDir: music, FilenameFormat: "{title}", QueueAttempt: true})
	if resp.Success {
		t.Fatal("stand-in failure reported success")
	}
	if s := status("walk"); s == string(backend.StatusFailed) {
		t.Fatalf("queue attempt marked the item failed mid-walk")
	}

	backend.AddToQueueEx(backend.DownloadItem{ID: "solo", TrackName: "Song", ArtistName: "Artist", Service: "qobuz", ISRC: "QZTEST000002"})
	_, _ = a.DownloadTrack(DownloadRequest{Service: "qobuz", ItemID: "solo", TrackName: "Song", ArtistName: "Artist",
		ISRC: "QZTEST000002", OutputDir: music, FilenameFormat: "{title}"})
	if s := status("solo"); s != string(backend.StatusFailed) {
		t.Fatalf("standalone failure recorded as %q, want failed", s)
	}
}
