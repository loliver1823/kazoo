package backend

import (
	"encoding/json"
	"testing"
)

// A track downloaded straight from a Qobuz search result has no Spotify
// metadata behind it: whatever the result leaves out is missing from the file.
func TestQobuzSearchResultCarriesWhatTheDownloadTags(t *testing.T) {
	var track QobuzTrack
	if err := json.Unmarshal([]byte(`{
		"id": 206291241, "title": "Opening Suite", "duration": 213, "isrc": "USSR20600293",
		"track_number": 1, "media_number": 2, "copyright": "(C) 2002 Label",
		"release_date_original": "2002-06-11", "performer": {"name": "Martin O'Donnell"},
		"album": {"title": "Halo", "tracks_count": 26, "media_count": 3, "artist": {"name": "Halo"},
			"label": {"name": "Label"}, "image": {"small": "s.jpg", "large": "l.jpg"}}
	}`), &track); err != nil {
		t.Fatal(err)
	}
	want := QobuzSearchTrack{
		ID: 206291241, Title: "Opening Suite", Artist: "Martin O'Donnell", Album: "Halo",
		Cover: "s.jpg", DurationMs: 213000, ISRC: "USSR20600293", ReleaseDate: "2002-06-11",
		AlbumArtist: "Halo", CoverLarge: "l.jpg", TrackNumber: 1, DiscNumber: 2,
		TotalTracks: 26, TotalDiscs: 3, Copyright: "(C) 2002 Label", Publisher: "Label",
	}
	if got := qobuzSearchResult(track); got != want {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
}

func TestQobuzRealISRCReplacesOnlyThePseudoID(t *testing.T) {
	for _, tc := range []struct{ requested, track, want string }{
		{"qobuz_206291241", "ussr20600293", "USSR20600293"},
		{"qobuz_206291241", "", ""},
		{"USA2P1461155", "OTHER", "USA2P1461155"},
		{"", "USSR20600293", ""},
	} {
		if got := qobuzRealISRC(tc.requested, QobuzTrack{ISRC: tc.track}); got != tc.want {
			t.Errorf("qobuzRealISRC(%q, %q) = %q, want %q", tc.requested, tc.track, got, tc.want)
		}
	}
}
