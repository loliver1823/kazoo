package main

import (
	"context"
	"strings"
	"testing"

	"kazoo/backend"
)

// Tidal's own catalogue is asked when the link sites have nothing. What it
// finds is downloaded; when it has nothing, Tidal is not asked for the song.
func TestTidalCatalogueFillsInAMissingLink(t *testing.T) {
	const link = "https://tidal.com/track/181607863"
	for _, have := range []bool{true, false} {
		a, asked := breakHarness(t, map[string]string{"qobuz": "track not found", "amazon": "track not found"})
		inner, gotURL := a.sourceDownloader, ""
		a.sourceDownloader = func(ctx context.Context, req *DownloadRequest, sep, spotifyURL string, isrc <-chan string) (string, string, string, error) {
			if req.Service == "tidal" {
				gotURL = req.ServiceURL
			}
			return inner(ctx, req, sep, spotifyURL, isrc)
		}
		find := findTidalTrack
		findTidalTrack = func(_ context.Context, isrc, title, artist, album string, sec int) (string, error) {
			if isrc != "QZTEST000001" || title != "Song" || artist != "Artist" || album != "Album" || sec != 222 {
				t.Errorf("looked for %q %q %q %q %d", isrc, title, artist, album, sec)
			}
			if have {
				return link, nil
			}
			return "", backend.ErrNotOnTidal
		}
		id := map[bool]string{true: "yes", false: "no"}[have]
		backend.AddToQueueEx(backend.DownloadItem{ID: id, TrackName: "Song", ArtistName: "Artist", AlbumArtist: "Artist", AlbumName: "Album", ReleaseDate: "2020-01-01", Category: "Albums", TrackNo: 1, TotalDiscs: 1, DurationMs: 222000, SpotifyID: "sp-" + id, ISRC: "QZTEST000001"})
		runClaimed(t, a)
		findTidalTrack = find
		got := queueRow(t, id)
		if have && (got.Status != backend.StatusCompleted || got.Source != "tidal" || gotURL != link) {
			t.Fatalf("asked %v with %q; row = %s (%q)", *asked, gotURL, got.Status, got.ErrorMessage)
		}
		if !have && (got.Status != backend.StatusFailed || got.RetryAt == 0 || strings.Contains(strings.Join(*asked, " "), "tidal") || !strings.Contains(got.ErrorMessage, "tidal: not on Tidal")) {
			t.Fatalf("asked %v; row = %s, retry %d (%q)", *asked, got.Status, got.RetryAt, got.ErrorMessage)
		}
	}
}
