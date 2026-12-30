package backend

import (
	"testing"
	"time"
)

func addSong(t *testing.T, title, artist, album string, seconds int) int64 {
	t.Helper()
	r := mustExec(t, libDB, `INSERT INTO tracks(path, title, artist, album_artist, album, album_id, genre, codec, duration)
		VALUES(?, ?, ?, ?, ?, ?, '', 'flac', ?)`,
		artist+"/"+album+"/"+title+".flac", title, artist, artist, album, artist+"-"+album, seconds)
	id, err := r.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, libDB, "INSERT INTO track_artists(track_id, name, role) VALUES(?, ?, 'primary')", id, artist)
	return id
}

func TestRecordingKey(t *testing.T) {
	same := [][2]string{
		{"Red", "Red (Deluxe Edition)"},
		{"Numb", "Numb - Remastered 2020"},
		{"Don't Take The Money", "Don’t Take the Money (feat. Lorde)"},
		{"Goodbye", "Goodbye [Explicit]"},
		{"Secret", "Secret (Album Version)"},
	}
	for _, p := range same {
		if recordingKey(p[0]) != recordingKey(p[1]) {
			t.Errorf("%q and %q should be the same recording", p[0], p[1])
		}
	}
	different := [][2]string{
		{"Red", "Red (Taylor's Version)"},
		{"Rollercoaster", "Rollercoaster - Live at Radio City"},
		{"Rollercoaster", "Rollercoaster (Acoustic)"},
		{"Terrible Thrills, Vol. 2", "Terrible Thrills, Vol. 3"},
		{"Interlude (Part 1)", "Interlude (Part 2)"},
	}
	for _, p := range different {
		if recordingKey(p[0]) == recordingKey(p[1]) {
			t.Errorf("%q and %q should be different recordings", p[0], p[1])
		}
	}
}

func TestMatchOnlineFindsOnlyWhatIsOwned(t *testing.T) {
	openTestLibrary(t)
	song := addSong(t, "Rollercoaster", "Bleachers", "Strange Desire", 187)
	addSong(t, "Wild Heart", "Bleachers", "Strange Desire", 240)
	addSong(t, "Rollercoaster", "Red Hot Chili Peppers", "Demos", 187)
	mustExec(t, libDB, "INSERT INTO artist_art(name, path, spotify_id) VALUES('Bleachers', '', 'sp-bleachers')")

	got, err := MatchOnline(OnlineMatchRequest{
		Artists: []OnlineItem{{ID: "sp-bleachers", Name: "BLEACHERS"}, {ID: "sp-namesake", Name: "Bleachers"}, {ID: "sp-x", Name: "Nobody"}},
		Albums: []OnlineItem{
			{ID: "al-own", Name: "Strange Desire", Artist: "Bleachers"},
			{ID: "al-other-artist", Name: "Strange Desire", Artist: "Somebody Else"},
			{ID: "al-live", Name: "Strange Desire (Live)", Artist: "Bleachers"},
		},
		Tracks: []OnlineItem{
			{ID: "t-own", Name: "Rollercoaster", Artist: "Bleachers, Lorde", DurationMS: 188000},
			{ID: "t-longer", Name: "Rollercoaster", Artist: "Bleachers", DurationMS: 320000},
			{ID: "t-new", Name: "Modern Girl", Artist: "Bleachers", DurationMS: 200000},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Artists) != 1 || got.Artists["sp-bleachers"] != "Bleachers" {
		t.Errorf("artists = %v, want only the matched Bleachers", got.Artists)
	}
	if len(got.Albums) != 1 || got.Albums["al-own"].Have != 2 || got.Albums["al-own"].Album.ID != "Bleachers-Strange Desire" {
		t.Errorf("albums = %+v, want only al-own with 2 songs", got.Albums)
	}
	if len(got.Tracks) != 1 || got.Tracks["t-own"] != song {
		t.Errorf("tracks = %v, want only t-own", got.Tracks)
	}
}

func TestCatalogMarksWhatIsMissing(t *testing.T) {
	openTestLibrary(t)
	addSong(t, "Rollercoaster", "Bleachers", "Strange Desire", 187)
	addSong(t, "Wild Heart", "Bleachers", "Strange Desire", 240)
	linked := addSong(t, "Goodmorning", "Bleachers", "Gone Now", 210)
	mustExec(t, libDB, "INSERT INTO album_refs(album_id, album, album_artist, track_id) VALUES('b-mornings', 'Mornings', 'Bleachers', ?)", linked)
	mustExec(t, libDB, "INSERT INTO artist_art(name, path, spotify_id) VALUES('Bleachers', '', 'sp-b')")

	track := func(name string, seconds int) catalogTrack {
		return catalogTrack{ID: "id-" + name, Name: name, Artists: "Bleachers", Seconds: seconds}
	}
	saveCatalog("sp-b", []catalogRelease{
		{ID: "own", Name: "Strange Desire", Type: "album", Date: "2014", Total: 2, Tracks: []catalogTrack{track("Rollercoaster", 187), track("Wild Heart", 240)}},
		{ID: "single", Name: "Rollercoaster", Type: "single", Date: "2013", Total: 1, Tracks: []catalogTrack{track("Rollercoaster", 188)}},
		{ID: "live", Name: "Rollercoaster (Live)", Type: "single", Date: "2015", Total: 1, Tracks: []catalogTrack{track("Rollercoaster - Live", 187)}},
		{ID: "partly", Name: "Gone Now", Type: "album", Date: "2017", Total: 3, Tracks: []catalogTrack{track("Goodmorning", 210), track("Hate That You Know Me", 200), track("Foreign Girls", 190)}},
		{ID: "linked", Name: "Mornings", Type: "single", Date: "2018", Total: 1},
		{ID: "clean", Name: "Bleachers", Type: "album", Date: "2024", Total: 14},
		{ID: "explicit", Name: "Bleachers", Type: "album", Date: "2024", Total: 14, Explicit: true},
		{ID: "clean-label", Name: "Tiny Moves (Clean)", Type: "single", Date: "2024", Total: 1},
		{ID: "guest", Name: "Some Soundtrack", Type: "appears_on", Date: "2016", Tracks: []catalogTrack{track("Soundtrack Song", 200)}},
	}, time.Now().Unix())

	cat, err := GetArtistCatalog("Bleachers", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if cat.Stale {
		t.Error("a list saved just now is not stale")
	}
	got := map[string]ArtistReleaseCheck{}
	for _, r := range cat.Releases {
		got[r.ID] = r
	}
	for _, id := range []string{"clean", "clean-label"} {
		if _, ok := got[id]; ok {
			t.Errorf("%s: a clean version must never be offered", id)
		}
	}
	for id, want := range map[string]struct {
		have  int
		owned bool
	}{
		"own": {2, true}, "single": {1, true}, "live": {0, false}, "partly": {1, false},
		"linked": {1, true}, "explicit": {0, false}, "guest": {0, false},
	} {
		if r, ok := got[id]; !ok || r.HaveTracks != want.have || r.InLibrary != want.owned {
			t.Errorf("%s = have %d owned %v (listed %v), want %d %v", id, r.HaveTracks, r.InLibrary, ok, want.have, want.owned)
		}
	}
	if m := got["partly"].Missing; len(m) != 2 || m[0] != (MissingSong{ID: "id-Hate That You Know Me", Name: "Hate That You Know Me", Artists: "Bleachers", Seconds: 200}) {
		t.Errorf("partly owned album is missing %+v, want its two other songs", m)
	}
	if got["own"].AlbumID == "" || got["single"].AlbumID != "" {
		t.Errorf("only the owned album links to the library: own=%q single=%q", got["own"].AlbumID, got["single"].AlbumID)
	}
}

func TestOldCatalogIsShownButMarkedStale(t *testing.T) {
	openTestLibrary(t)
	mustExec(t, libDB, "INSERT INTO artist_art(name, path, spotify_id) VALUES('Bleachers', '', 'sp-b')")
	saveCatalog("sp-b", []catalogRelease{{ID: "a", Name: "Gone Now", Type: "album", Total: 12}}, time.Now().Add(-48*time.Hour).Unix())
	cat, err := GetArtistCatalog("Bleachers", false, nil)
	if err != nil || len(cat.Releases) != 1 || !cat.Stale {
		t.Fatalf("got %+v, %v; want the saved release, marked stale", cat, err)
	}
}

func TestVersionsWordedDifferently(t *testing.T) {
	openTestLibrary(t)
	id := addSong(t, "Real Love (Acoustic Set - New York City - 03.07.2024)", "Bleachers", "Studio to Stage", 231)
	addSong(t, "Numb (Instrumental)", "Linkin Park", "Extras", 187)
	idx, err := loadOwnedIndex()
	if err != nil {
		t.Fatal(err)
	}
	if got := idx.track([]string{"bleachers"}, "Real Love - Live Acoustic Set - New York City - 03.07.24", 231, ""); got != id {
		t.Errorf("same recording under another spelling = %d, want %d", got, id)
	}
	if got := idx.track([]string{"bleachers"}, "Real Love", 231, ""); got != 0 {
		t.Error("the studio song is not the live one")
	}
	if got := idx.track([]string{"linkinpark"}, "Numb (A Cappella)", 187, ""); got != 0 {
		t.Error("an a cappella is not the instrumental, even at the same length")
	}
}

func TestExtrasAreNotMissingMusic(t *testing.T) {
	list := []ArtistReleaseCheck{
		{ID: "standard", Name: "Meteora", Type: "album", TotalTracks: 13, HaveTracks: 13, InLibrary: true},
		{ID: "anniversary", Name: "Meteora 20th Anniversary Edition", Type: "album", TotalTracks: 89, HaveTracks: 20},
		{ID: "bonus", Name: "Meteora (Bonus Edition)", Type: "album", TotalTracks: 16, HaveTracks: 15},
		{ID: "midnights", Name: "Midnights", Type: "album", TotalTracks: 13},
		{ID: "midnights-3am", Name: "Midnights (3am Edition)", Type: "album", TotalTracks: 20},
		{ID: "remix", Name: "I Wanna Get Better (RZA Mix)", Type: "single", TotalTracks: 1},
		{ID: "live", Name: "Live in Texas", Type: "album", TotalTracks: 12},
		{ID: "own-live", Name: "Live At Electric Lady", Type: "album", TotalTracks: 8, HaveTracks: 8, InLibrary: true},
		{ID: "song", Name: "Live Forever", Type: "single", TotalTracks: 1},
		{ID: "b-sides", Name: "Given Up", Type: "single", TotalTracks: 3, HaveTracks: 1},
		{ID: "retake", Name: "Red (Taylor's Version)", Type: "album", TotalTracks: 30},
	}
	markExtras(list)
	want := map[string]bool{"anniversary": true, "bonus": true, "midnights": true, "remix": true, "live": true, "b-sides": true}
	for _, r := range list {
		if r.Extra != want[r.ID] {
			t.Errorf("%s: extra = %v, want %v", r.ID, r.Extra, want[r.ID])
		}
	}
}

func TestLinkOnlineArtist(t *testing.T) {
	openTestLibrary(t)
	addSong(t, "Dammit", "blink‐182", "Dude Ranch", 165)
	for _, step := range []struct{ name, id, want string }{
		{"blink-182", "sp-blink", "blink‐182"}, // the library's spelling, now linked
		{"blink-182", "sp-blink", "blink‐182"}, // and again
		{"blink-182", "sp-tribute", ""},        // a namesake doesn't take over the page
		{"Not Owned", "sp-new", "Not Owned"},   // artists outside the library open too
	} {
		if got, err := LinkOnlineArtist(step.name, step.id); err != nil || got != step.want {
			t.Errorf("LinkOnlineArtist(%q, %q) = %q, %v; want %q", step.name, step.id, got, err, step.want)
		}
	}
}

// A song the library has under a name nothing matches by itself.
func TestFixedMatchCountsAsOwned(t *testing.T) {
	openTestLibrary(t)
	file := addSong(t, "Track 07", "Various", "Mixtape", 200)
	mustExec(t, libDB, "INSERT INTO artist_art(name, path, spotify_id) VALUES('Bleachers', '', 'sp-b')")
	mustExec(t, libDB, "INSERT INTO track_match_overrides(spotify_id, track_id) VALUES('on-album', ?)", file)
	song := func(id string, seconds int) []catalogTrack {
		return []catalogTrack{{ID: id, Name: "Foreign Girls", Artists: "Bleachers", Seconds: seconds}}
	}
	saveCatalog("sp-b", []catalogRelease{
		{ID: "album", Name: "Gone Now", Type: "album", Total: 1, Tracks: song("on-album", 190)},
		{ID: "single", Name: "Foreign Girls", Type: "single", Total: 1, Tracks: song("on-single", 191)},
		{ID: "extended", Name: "Foreign Girls 12", Type: "single", Total: 1, Tracks: song("other-take", 400)},
	}, time.Now().Unix())
	cat, err := GetArtistCatalog("Bleachers", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range cat.Releases {
		if want := r.ID != "extended"; r.InLibrary != want || (len(r.Missing) == 0) != want {
			t.Errorf("%s: in library %v, missing %v; want owned %v", r.ID, r.InLibrary, r.Missing, want)
		}
	}
}
