package backend

import (
	"database/sql"
	"path/filepath"
	"testing"

	"kazoo/backend/internal/taglib"
)

func TestReleaseSectionReadsTheTitle(t *testing.T) {
	for want, titles := range map[string][]string{
		sectionLive: {"Live at the Royal Albert Hall", "Live In Texas (DMD Album) (Live)", "Live in NY, '99", "Kill It Live", "MTV Hard Rock Live",
			"MTV Unplugged", "AOL Music Sessions", "Live & Rare", "Agony & Irony (Past Live)", "Meteora Live Around the World", "The Wonder Years Live From Maida Vale"},
		sectionDemos:        {`The "Reset" Demo 10 Year Anniversary Edition`, "To the Stars… Demos, Odds and Ends"},
		sectionRemixes:      {"Collected (Remixes)", "Animals - Slowed", "Remixed"},
		sectionCompilations: {"Greatest Hits", "International Superhits!", "Hits", "Rebirth: Greatest Hits", "Sleeping on Trash: A Collection of Songs Recorded 2005-2010"},
		sectionAlbums: {"Live Forever", "Long Live", "The Way We Live", "Live in the Moment", "The Best Of Luck Club", "Democratic National Convention",
			"Days That Shape Our Lives", "Mixed Emotions", "Hits and Misses", "Alive"},
	} {
		for _, title := range titles {
			if got := releaseSection(title, "ALBUM", 12, 0); got != want {
				t.Errorf("%q went under %s, want %s", title, got, want)
			}
		}
	}
}

func TestReleaseSectionUsesTypeThenSize(t *testing.T) {
	for _, c := range []struct {
		title, spotify string
		songs, seconds int
		want           string
	}{
		{"Miracle", "single", 1, 0, sectionSingles},
		{"Life Is A Nightmare", "ep", 6, 0, sectionEPs},
		{"Short Songs", "ALBUM", 6, 0, sectionAlbums},
		{"Early Work", "COMPILATION", 20, 0, sectionCompilations},
		{"The Last of Us: Season 1 (Soundtrack from the HBO Original Series)", "COMPILATION", 66, 0, sectionAlbums},
		{"Interstellar (Original Motion Picture Score)", "compilation", 16, 0, sectionAlbums},
		{"Blush EP", "", 0, 0, sectionEPs},
		{"E.P.", "", 3, 540, sectionEPs},
		{"Oblivion", "", 1, 200, sectionSingles},
		{"Monuments", "", 5, 1000, sectionEPs},
		{"Long Pieces", "", 5, 2700, sectionAlbums},
		{"Repeat", "", 0, 200, sectionAlbums}, // one song of an unknown number
	} {
		if got := releaseSection(c.title, c.spotify, c.songs, c.seconds); got != c.want {
			t.Errorf("%s (%s, %d songs) went under %s, want %s", c.title, c.spotify, c.songs, got, c.want)
		}
	}
}

func TestOnlineSinglesWithManySongs(t *testing.T) {
	if got := onlineSection("Brick Wall", "SINGLE", 4, []string{"Brick Wall", "Mindreader", "Resentment", "Degenerates"}); got != sectionSingles {
		t.Errorf("a single with earlier singles went under %s", got)
	}
	if got := onlineSection("Bear-Sides", "SINGLE", 4, []string{"A", "B", "C", "D"}); got != sectionEPs {
		t.Errorf("an EP went under %s", got)
	}
}

func TestReleaseTagsAreReadBack(t *testing.T) {
	if got := releaseBucket(map[string][]string{}); got != "" {
		t.Errorf("an untagged file is %q", got)
	}
	for section, tag := range sectionTags {
		if got := releaseBucket(map[string][]string{taglib.ReleaseType: {tag}}); got != section {
			t.Errorf("tag %q reads as %q, want %q", tag, got, section)
		}
	}
}

func TestMigrateReleaseTypesRunsOnce(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "x.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE schema_versions(component TEXT PRIMARY KEY, version INTEGER);
		CREATE TABLE tracks(id INTEGER, release_type TEXT); INSERT INTO tracks VALUES(1,'Albums'),(2,'Live')`); err != nil {
		t.Fatal(err)
	}
	count := func(kind string) (n int) {
		db.QueryRow("SELECT COUNT(*) FROM tracks WHERE release_type = ?", kind).Scan(&n)
		return n
	}
	if err := migrateReleaseTypes(db); err != nil || count("") != 1 || count("Live") != 1 {
		t.Fatalf("first run: %v, %d untagged, %d live", err, count(""), count("Live"))
	}
	db.Exec("UPDATE tracks SET release_type = 'Albums' WHERE id = 1") // tagged since
	if err := migrateReleaseTypes(db); err != nil || count("Albums") != 1 {
		t.Fatalf("second run: %v, %d albums", err, count("Albums"))
	}
}
