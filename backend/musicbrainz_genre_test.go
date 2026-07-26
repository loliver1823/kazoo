package backend

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func credit(names ...string) []mbArtistCredit {
	out := make([]mbArtistCredit, 0, len(names))
	for _, n := range names {
		c := mbArtistCredit{}
		c.Artist.Name = n
		c.Artist.ID = "id-" + n
		out = append(out, c)
	}
	return out
}

func TestRecordingMatchesArtist(t *testing.T) {
	cases := []struct {
		name     string
		credits  []string
		expected string
		want     bool
	}{
		{"exact", []string{"A Day to Remember"}, "A Day To Remember", true},
		{"case and spacing folded", []string{"blink-182"}, "Blink-182", true},
		{"guest credit counts", []string{"Marshmello", "A Day to Remember"}, "A Day To Remember", true},
		{"primary credit counts", []string{"Marshmello", "A Day to Remember"}, "Marshmello", true},
		// The failure this guards: a recycled ISRC floats a stranger's
		// recording to the top of the search and its genre gets written here.
		{"different artist rejected", []string{"Above & Beyond"}, "A Day To Remember", false},
		// Our multi-artist fields are ";"-separated; either side may match.
		{"semicolon expectation", []string{"A Day to Remember"}, "Marshmello; A Day To Remember", true},
		// Nothing to check against must not reject everything, or a track
		// with no artist name would never get a genre.
		{"empty expectation matches", []string{"Anyone At All"}, "", true},
		{"no credits cannot match", nil, "A Day To Remember", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := mbRecording{ArtistCredit: credit(tc.credits...)}
			if got := recordingMatchesArtist(rec, tc.expected); got != tc.want {
				t.Fatalf("recordingMatchesArtist(%v, %q) = %v, want %v",
					tc.credits, tc.expected, got, tc.want)
			}
		})
	}
}

func TestPrimaryArtistIDIsFirstCredit(t *testing.T) {
	// First credit = primary artist, matching parseArtists. A guest must
	// never decide the record's genre.
	rec := mbRecording{ArtistCredit: credit("Marshmello", "A Day to Remember")}
	if got := primaryArtistID(rec); got != "id-Marshmello" {
		t.Fatalf("primaryArtistID = %q, want the first credit", got)
	}
	if got := primaryArtistID(mbRecording{}); got != "" {
		t.Fatalf("primaryArtistID with no credits = %q, want empty", got)
	}
}

func TestMatchingReleaseGroupIDPrefersTheAlbumBeingDownloaded(t *testing.T) {
	rel := func(title string, rgTitle, rgID string) mbRelease {
		r := mbRelease{Title: title}
		r.ReleaseGroup.Title = rgTitle
		r.ReleaseGroup.ID = rgID
		return r
	}
	releases := []mbRelease{
		rel("100 Greatest Metal", "100 Greatest Metal", "comp"),
		rel("You're Welcome", "You’re Welcome", "welcome"),
		rel("Resentment", "Resentment", "single"),
	}

	// The compilation is listed first; the album actually being downloaded
	// must win regardless of order.
	if got := matchingReleaseGroupID(releases, "You're Welcome"); got != "welcome" {
		t.Fatalf("got %q, want the album's own release group", got)
	}
	// Curly apostrophe on the MusicBrainz side must still fold to a match.
	if got := matchingReleaseGroupID(releases, "You’re Welcome"); got != "welcome" {
		t.Fatalf("curly apostrophe: got %q, want %q", got, "welcome")
	}
	if got := matchingReleaseGroupID(releases, "Resentment"); got != "single" {
		t.Fatalf("got %q, want the single's release group", got)
	}
	// No match is better than a guess: an unrelated album must not silently
	// borrow the compilation's genre.
	if got := matchingReleaseGroupID(releases, "Common Courtesy"); got != "" {
		t.Fatalf("got %q, want no match", got)
	}
	if got := matchingReleaseGroupID(releases, ""); got != "" {
		t.Fatalf("empty album: got %q, want no match", got)
	}
}

func TestArtistGenreCacheDoesNotRememberAFailure(t *testing.T) {
	// A transient 503 partway through a library repair must not be recorded
	// as "this artist has no genres". It was: Green Day and Bowling For Soup
	// resolved, Bleachers and Linkin Park hit a refusal early and every later
	// track by them inherited the failure and kept its old bad genre.
	artistGenreCache.Delete("mbid-under-test")

	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"genres":[{"name":"indie rock","count":3}]}`))
	}))
	defer server.Close()

	// First call fails outright and must leave nothing behind.
	if tags, ok := fetchMusicBrainzGenres(server.Client(), server.URL); ok && len(tags) == 0 {
		t.Fatal("a 503 reported success with no genres, want failure")
	}
	if _, cached := artistGenreCache.Load("mbid-under-test"); cached {
		t.Fatal("a failed lookup was cached")
	}

	// A later call gets the real answer.
	tags, ok := fetchMusicBrainzGenres(server.Client(), server.URL)
	if !ok {
		t.Fatal("second call did not succeed")
	}
	if len(tags) != 1 || tags[0].Name != "indie rock" {
		t.Fatalf("got %+v, want the real genres", tags)
	}
}

func TestFetchGenresSeparatesEmptyFromFailed(t *testing.T) {
	// An artist genuinely carrying no genres is a real answer worth caching;
	// a refusal is not. Both used to look identical to the caller.
	empty := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"genres":[]}`))
	}))
	defer empty.Close()

	tags, ok := fetchMusicBrainzGenres(empty.Client(), empty.URL)
	if !ok {
		t.Fatal("an empty genre list reported failure, want success")
	}
	if len(tags) != 0 {
		t.Fatalf("got %d genres, want 0", len(tags))
	}
}
