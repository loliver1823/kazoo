package backend

import "testing"

// AUD-025: a materialized copy (a recording already in the library, copied
// into another album instead of re-downloaded) must be named exactly like
// a fresh download into that album, or {date} templates disagree and the
// existence check misses the copy.

func materializeFixture() (LibraryTrack, *AlbumRef) {
	src := LibraryTrack{
		Title:  "Hide Out",
		Artist: "Chunk! No, Captain Chunk!",
		Path:   `C:\Music\Chunk! No, Captain Chunk!\[2010] Something for Nothing\05. Hide Out.flac`,
		ISRC:   "FR6V81000005",
	}
	ref := &AlbumRef{
		Album:       "Pardon My French",
		AlbumArtist: "Chunk! No, Captain Chunk!",
		Year:        2013,
		ReleaseDate: "2013-03-19",
		TrackNo:     4,
		DiscNo:      1,
	}
	return src, ref
}

func TestMaterializedFilenameUsesTheFullReleaseDate(t *testing.T) {
	src, ref := materializeFixture()
	got := MaterializedFilename(src, ref, "{date} - {title}", false, 1)
	if want := "2013-03-19 - Hide Out.flac"; got != want {
		t.Fatalf("materialized name = %q, want %q (the year alone was the AUD-025 bug)", got, want)
	}
}

func TestMaterializedFilenameMatchesAFreshDownload(t *testing.T) {
	src, ref := materializeFixture()
	for _, tpl := range []string{
		"{date} - {title}",
		"[{year}] {disc}-{track}. {title}",
		"{disc}-{track}. {title}",
		"{album_artist} - {album} ({date}) - {track} {artist} - {title} [{isrc}]",
	} {
		// What a fresh download into this album — and the existence check
		// in front of it — computes: same metadata, the album's full
		// release date, album track numbers.
		fresh := BuildExpectedFilename(src.Title, src.Artist, ref.Album, ref.AlbumArtist, ref.ReleaseDate,
			tpl, "", "", false, ref.TrackNo, ref.DiscNo, 1, true, src.ISRC)
		if got := MaterializedFilename(src, ref, tpl, false, 1); got != fresh {
			t.Errorf("template %q: materialized %q, fresh download %q", tpl, got, fresh)
		}
	}
}

func TestMaterializedFilenameKeepsTheSourceExtension(t *testing.T) {
	src, ref := materializeFixture()
	src.Path = `C:\Music\elsewhere\Hide Out.m4a`
	if got, want := MaterializedFilename(src, ref, "{date} - {title}", false, 1), "2013-03-19 - Hide Out.m4a"; got != want {
		t.Fatalf("name = %q, want %q", got, want)
	}
}

func TestReleaseDateOrYearFallsBackToTheYear(t *testing.T) {
	cases := []struct {
		ref  AlbumRef
		want string
	}{
		{AlbumRef{Year: 2013, ReleaseDate: "2013-03-19"}, "2013-03-19"},
		{AlbumRef{Year: 2013, ReleaseDate: "  "}, "2013"},
		{AlbumRef{Year: 2013}, "2013"},
		{AlbumRef{}, ""},
	}
	for _, tc := range cases {
		if got := tc.ref.ReleaseDateOrYear(); got != tc.want {
			t.Errorf("%+v: ReleaseDateOrYear() = %q, want %q", tc.ref, got, tc.want)
		}
	}
	// Only a year known: {date} carries the year, as a fresh download
	// with only a year would.
	src, ref := materializeFixture()
	ref.ReleaseDate = ""
	if got := MaterializedFilename(src, ref, "{date} - {title}", false, 1); got != "2013 - Hide Out.flac" {
		t.Fatalf("year-only name = %q", got)
	}
}
