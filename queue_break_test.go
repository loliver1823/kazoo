package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"kazoo/backend"
)

const tidalBreak = "The server is taking a scheduled short break. Please try again in about 40 minute(s)."

func queueRow(t *testing.T, id string) backend.DownloadItem {
	t.Helper()
	for _, it := range backend.GetDownloadQueue().Queue {
		if it.ID == id {
			return it
		}
	}
	t.Fatalf("%s is not in the queue", id)
	return backend.DownloadItem{}
}

// breakHarness answers per source: an error text, or "" to deliver.
func breakHarness(t *testing.T, answers map[string]string) (*App, *[]string) {
	t.Helper()
	a, _ := downloadHarness(t, map[string]any{"folderTemplate": "", "autoOrder": "tidal-qobuz-amazon", "autoDownloadLyrics": false})
	probe, urls := probeTrackQuality, lookUpSourceURLs
	probeTrackQuality = func(string) (backend.TrackQuality, error) {
		return backend.TrackQuality{Found: true, Source: "Tidal"}, nil
	}
	lookUpSourceURLs = func(context.Context, string) *backend.SongLinkURLs { return nil }
	t.Cleanup(func() {
		probeTrackQuality, lookUpSourceURLs = probe, urls
	})
	var asked []string
	a.sourceDownloader = func(_ context.Context, req *DownloadRequest, _, _ string, _ <-chan string) (string, string, string, error) {
		asked = append(asked, req.Service)
		if msg := answers[req.Service]; msg != "" {
			return "", "", "", errors.New(msg)
		}
		out := filepath.Join(req.OutputDir, req.TrackName+".flac")
		if err := os.MkdirAll(req.OutputDir, 0o755); err != nil {
			return "", "", "", err
		}
		return out, "", "", os.WriteFile(out, make([]byte, 1024), 0o644)
	}
	return a, &asked
}

// A source on a break is one source: the next one is asked straight away.
func TestBreakOnOneSourceTriesTheNext(t *testing.T) {
	a, asked := breakHarness(t, map[string]string{"tidal": tidalBreak})
	backend.AddToQueueEx(backend.DownloadItem{ID: "x", TrackName: "Song", ArtistName: "Artist", AlbumArtist: "Artist", ReleaseDate: "2020-01-01", Category: "Albums", TrackNo: 1, TotalDiscs: 1, SpotifyID: "sp1", ISRC: "QZTEST000001"})
	runClaimed(t, a)
	if got := queueRow(t, "x"); got.Status != backend.StatusCompleted || got.Source != "qobuz" || got.FallbackFrom != "tidal" {
		t.Fatalf("asked %v; row = %s from %q (fallback %q, %q)", *asked, got.Status, got.Source, got.FallbackFrom, got.ErrorMessage)
	}
}

// When nobody else has the track it waits, and the rest of the queue goes on.
func TestTrackWaitsOutABreakWithoutBlockingTheQueue(t *testing.T) {
	a, _ := breakHarness(t, map[string]string{"tidal": tidalBreak, "qobuz": "track not found on Qobuz"})
	backend.AddToQueueEx(backend.DownloadItem{ID: "waits", TrackName: "One", ArtistName: "Artist", Service: "tidal", ISRC: "qobuz_1"})
	// A Qobuz pseudo-ISRC pins the stamped service, so no other source is asked.
	runClaimed(t, a)
	if got := queueRow(t, "waits"); got.Status != backend.StatusQueued {
		t.Fatalf("waiting track is %s (%s), want queued", got.Status, got.ErrorMessage)
	}
	info := backend.GetDownloadQueue()
	if !info.Cooldown || info.CooldownSecs < 39*60 || info.CooldownSecs > 41*60 {
		t.Fatalf("only waiting tracks left: cooldown=%v %ds, want about 40 min", info.Cooldown, info.CooldownSecs)
	}
	if _, _, _, ok := backend.ClaimNextQueued(); ok {
		t.Fatal("a waiting track was claimed before the break ended")
	}

	backend.AddToQueueEx(backend.DownloadItem{ID: "goes", TrackName: "Two", ArtistName: "Artist", Service: "amazon", ISRC: "qobuz_2"})
	if info := backend.GetDownloadQueue(); info.Cooldown {
		t.Fatal("a countdown is shown while a track can still download")
	}
	runClaimed(t, a)
	if got := queueRow(t, "goes"); got.Status != backend.StatusCompleted {
		t.Fatalf("the other track is %s (%s), want completed", got.Status, got.ErrorMessage)
	}
}

// Every source is asked before a track waits, whatever order they fail in.
func TestTrackWaitsWhenTheOthersFailForGood(t *testing.T) {
	a, asked := breakHarness(t, map[string]string{"tidal": tidalBreak, "qobuz": "track not found on Qobuz", "amazon": "no Amazon match"})
	backend.AddToQueueEx(backend.DownloadItem{ID: "x", TrackName: "Song", ArtistName: "Artist", AlbumArtist: "Artist", ReleaseDate: "2020-01-01", Category: "Albums", TrackNo: 1, TotalDiscs: 1, SpotifyID: "sp1", ISRC: "QZTEST000001"})
	runClaimed(t, a)
	if got := queueRow(t, "x"); got.Status != backend.StatusQueued || len(*asked) != 3 {
		t.Fatalf("asked %v; row is %s (%s), want queued until the break ends", *asked, got.Status, got.ErrorMessage)
	}
}

func TestFailureWithoutABreakStillFails(t *testing.T) {
	a, _ := breakHarness(t, map[string]string{"qobuz": "track not found on Qobuz"})
	backend.AddToQueueEx(backend.DownloadItem{ID: "x", TrackName: "Song", ArtistName: "Artist", Service: "qobuz", ISRC: "qobuz_1"})
	runClaimed(t, a)
	if got := queueRow(t, "x"); got.Status != backend.StatusFailed {
		t.Fatalf("row is %s, want failed", got.Status)
	}
	if backend.GetDownloadQueue().Cooldown {
		t.Fatal("a failure is shown as a break")
	}
}

// A service that never comes back can't keep a row queued forever.
func TestTrackStopsWaitingEventually(t *testing.T) {
	downloadHarness(t, map[string]any{})
	backend.AddToQueueEx(backend.DownloadItem{ID: "x", TrackName: "Song", ArtistName: "Artist"})
	for i := 0; i < 8; i++ {
		backend.ParkDownloadItem("x", time.Minute, tidalBreak, tidalBreak)
		if got := queueRow(t, "x"); got.Status != backend.StatusQueued {
			t.Fatalf("wait %d: row is %s, want queued", i+1, got.Status)
		}
	}
	backend.ParkDownloadItem("x", time.Minute, tidalBreak, tidalBreak)
	if got := queueRow(t, "x"); got.Status != backend.StatusFailed || got.ErrorMessage != tidalBreak {
		t.Fatalf("row is %s (%q), want failed with the reason", got.Status, got.ErrorMessage)
	}
}

// A source that wants its browser check done first holds the songs only it has;
// once the check passes they go on at once.
func TestTracksWaitForTheCheckInsteadOfFailing(t *testing.T) {
	answers := map[string]string{"qobuz": "zarz verification failed: browser check not completed; asking again in 10 min", "tidal": "no match", "amazon": "no match"}
	a, _ := breakHarness(t, answers)
	backend.AddToQueueEx(backend.DownloadItem{ID: "x", TrackName: "Song", ArtistName: "Artist", AlbumArtist: "Artist", ReleaseDate: "2020-01-01", Category: "Albums", TrackNo: 1, TotalDiscs: 1, SpotifyID: "sp1", ISRC: "QZTEST000001"})
	runClaimed(t, a)
	if got := queueRow(t, "x"); got.Status != backend.StatusQueued {
		t.Fatalf("row is %s (%s), want queued", got.Status, got.ErrorMessage)
	}
	if info := backend.GetDownloadQueue(); !info.NeedsCheck || !info.Cooldown {
		t.Fatalf("the queue does not say it waits for the check: %+v", info)
	}
	answers["qobuz"] = ""
	backend.ResumeAfterCheck()
	runClaimed(t, a)
	if got := queueRow(t, "x"); got.Status != backend.StatusCompleted {
		t.Fatalf("after the check the row is %s (%s), want completed", got.Status, got.ErrorMessage)
	}
}

// The hourly limit holds for every song, so they all wait at once.
func TestTheHourlyLimitHoldsTheWholeQueue(t *testing.T) {
	a, asked := breakHarness(t, map[string]string{"qobuz": "zarz verification failed: hourly limit cooldown, trying again in about 10 minutes"})
	for _, id := range []string{"one", "two", "three"} {
		backend.AddToQueueEx(backend.DownloadItem{ID: id, TrackName: id, ArtistName: "Artist", Service: "qobuz", ISRC: "qobuz_" + id})
	}
	runClaimed(t, a)
	if _, _, _, ok := backend.ClaimNextQueued(); ok || len(*asked) != 1 {
		t.Fatalf("another song was tried during the limit (asked %v)", *asked)
	}
	if info := backend.GetDownloadQueue(); !info.Cooldown || info.NeedsCheck || info.QueuedCount != 3 || info.CooldownSecs > 11*60 {
		t.Fatalf("the queue does not show the wait: %+v", info)
	}
	backend.ResumeAfterCheck()
	if _, _, end, ok := backend.ClaimNextQueued(); !ok {
		t.Fatal("the queue did not go on")
	} else {
		end()
	}
}

// "Too many attempts" is about the check, not the song: nothing fails, however
// long it lasts, and nobody is offered a check that would only be refused.
func TestARefusedCheckNeverFailsTheQueue(t *testing.T) {
	refused := "zarz verification failed: too many check attempts; asking again in 30 min"
	answers := map[string]string{"qobuz": refused}
	a, _ := breakHarness(t, answers)
	for _, id := range []string{"one", "two"} {
		backend.AddToQueueEx(backend.DownloadItem{ID: id, TrackName: id, ArtistName: "Artist", Service: "qobuz", ISRC: "qobuz_" + id})
	}
	runClaimed(t, a)
	runClaimed(t, a)
	if info := backend.GetDownloadQueue(); !info.Cooldown || info.NeedsCheck || info.QueuedCount != 2 || info.CooldownSecs < 29*60 {
		t.Fatalf("the queue does not wait: %+v", info)
	}
	for range 20 {
		backend.ParkDownloadItem("one", time.Minute, refused, refused)
	}
	if got := queueRow(t, "one"); got.Status != backend.StatusQueued {
		t.Fatalf("after many waits the row is %s, want queued", got.Status)
	}
	answers["qobuz"] = ""
	backend.ResumeAfterCheck()
	runClaimed(t, a)
	runClaimed(t, a)
	for _, id := range []string{"one", "two"} {
		if got := queueRow(t, id); got.Status != backend.StatusCompleted {
			t.Fatalf("%s is %s (%s), want completed", id, got.Status, got.ErrorMessage)
		}
	}
}
