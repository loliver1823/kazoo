package backend

import (
	"database/sql"
	"reflect"
	"testing"
)

// Only ";" separates genres. The library really contains "Pop/Rock",
// "Punk / New Wave" and "Alternative & Indie" — splitting on "/" or "&"
// would shatter those into nonsense genres.
func TestSplitGenres(t *testing.T) {
	cases := []struct {
		in   string
		want []string
	}{
		{"Alternative Rock", []string{"Alternative Rock"}},
		{"Rock; Punk", []string{"Rock", "Punk"}},
		{"Rock;Punk", []string{"Rock", "Punk"}},
		{"Rock ; Punk ", []string{"Rock", "Punk"}},
		{"Pop/Rock", []string{"Pop/Rock"}},
		{"Punk / New Wave", []string{"Punk / New Wave"}},
		{"Alternative & Indie", []string{"Alternative & Indie"}},
		{"Pop/Rock; Punk / New Wave", []string{"Pop/Rock", "Punk / New Wave"}},
		{"", []string{}},
		{"  ;  ", []string{}},
		{"Rock;;Punk", []string{"Rock", "Punk"}},
	}
	for _, c := range cases {
		if got := splitGenres(c.in); !reflect.DeepEqual(got, c.want) {
			t.Errorf("splitGenres(%q) = %v, want %v", c.in, got, c.want)
		}
	}
}

// withTempLibrary swaps libDB for an in-memory database. It never touches
// the user's real library at ~/.spindle.
func withTempLibrary(t *testing.T, seed []struct{ path, genre string }) {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Skipf("sqlite unavailable: %v", err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`CREATE TABLE tracks (
		id INTEGER PRIMARY KEY, path TEXT UNIQUE NOT NULL,
		title TEXT, artist TEXT, album_artist TEXT, album TEXT, album_id TEXT, genre TEXT,
		year INTEGER DEFAULT 0, track_no INTEGER DEFAULT 0, disc_no INTEGER DEFAULT 0,
		duration INTEGER DEFAULT 0, bitrate INTEGER DEFAULT 0, sample_rate INTEGER DEFAULT 0,
		codec TEXT, size INTEGER DEFAULT 0, rating INTEGER DEFAULT 0, play_count INTEGER DEFAULT 0,
		date_added INTEGER DEFAULT 0, isrc TEXT DEFAULT ''
	); CREATE TABLE track_artists (track_id INTEGER, name TEXT, role TEXT);`); err != nil {
		t.Fatalf("schema: %v", err)
	}
	for _, s := range seed {
		if _, err := db.Exec(
			`INSERT INTO tracks(path,title,artist,album_artist,album,album_id,genre,codec)
			 VALUES(?,?,?,?,?,?,?,?)`,
			s.path, "t", "a", "a", "al", "alid", s.genre, "flac"); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	prev := libDB
	libDB = db
	t.Cleanup(func() { libDB = prev; db.Close() })
}

// The facet list and the filter must agree: every genre offered in the
// Genres view has to return its tracks when clicked.
func TestGenreFacetsAndFilterAgree(t *testing.T) {
	withTempLibrary(t, []struct{ path, genre string }{
		{`C:\m\a.flac`, "Rock"},
		{`C:\m\b.flac`, "Rock; Punk"},
		{`C:\m\c.flac`, "Punk"},
		{`C:\m\d.flac`, "Pop/Rock"},
		{`C:\m\e.flac`, "Punk / New Wave"},
		{`C:\m\f.flac`, "Rock;Punk"}, // no space after the separator
		{`C:\m\g.flac`, ""},
	})

	facets, err := LibraryFacets("genre", LocalPerson)
	if err != nil {
		t.Fatalf("LibraryFacets: %v", err)
	}
	got := map[string]int{}
	for _, f := range facets {
		got[f.Value] = f.Count
	}
	want := map[string]int{"Rock": 3, "Punk": 3, "Pop/Rock": 1, "Punk / New Wave": 1}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("genre facets = %v, want %v", got, want)
	}

	// Clicking each facet must return exactly the tracks it counted.
	for _, f := range facets {
		tracks, err := QueryLibrary(LibraryQuery{
			Filters: map[string]string{"genre": f.Value},
			Limit:   100,
		})
		if err != nil {
			t.Fatalf("QueryLibrary(%q): %v", f.Value, err)
		}
		if len(tracks) != f.Count {
			t.Errorf("genre %q: facet counts %d tracks, filter returns %d", f.Value, f.Count, len(tracks))
		}
	}
}

// A genre that is a prefix of another must not swallow it.
func TestGenreFilterDoesNotMatchPartialNames(t *testing.T) {
	withTempLibrary(t, []struct{ path, genre string }{
		{`C:\m\a.flac`, "Rock"},
		{`C:\m\b.flac`, "Punk Rock"},
		{`C:\m\c.flac`, "Rock; Punk Rock"},
	})
	tracks, err := QueryLibrary(LibraryQuery{
		Filters: map[string]string{"genre": "Rock"},
		Limit:   100,
	})
	if err != nil {
		t.Fatalf("QueryLibrary: %v", err)
	}
	if len(tracks) != 2 { // a.flac and c.flac — never b.flac
		t.Errorf(`filtering "Rock" returned %d tracks, want 2 (must not match "Punk Rock")`, len(tracks))
	}
}
