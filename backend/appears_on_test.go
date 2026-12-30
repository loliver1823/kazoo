package backend

import (
	"encoding/json"
	"errors"
	"testing"
	"time"
)

func TestAppearsOnKeepsOnlySongsFoundNowhereElse(t *testing.T) {
	openTestLibrary(t)
	addSong(t, "Owned Exclusive", "Some Band", "Film Songs", 200)
	mustExec(t, libDB, "INSERT INTO artist_art(name, path, spotify_id) VALUES('Some Band', '', 'sp-s')")
	song := func(id, name string) catalogTrack {
		return catalogTrack{ID: id, Name: name, Artists: "Some Band", Seconds: 200}
	}
	guest := func(id, date string, various bool, tracks ...catalogTrack) catalogRelease {
		return catalogRelease{ID: id, Name: id, Type: "appears_on", Date: date, Various: various, Tracks: tracks}
	}
	list := []catalogRelease{
		{ID: "album", Name: "The Album", Type: "album", Date: "2006-01-01", Total: 2, Tracks: []catalogTrack{song("1", "Hit"), song("2", "Deep Cut")}},
		guest("Greatest Punk", "2008", true, song("3", "Hit - 2008 Remaster"), song("4", "Deep Cut")),
		guest("Charity Concert", "2007", true, song("5", "Hit - Live at the Park, 2nd July 2007")),
		guest("Later Compilation", "2012", true, song("6", "Exclusive")),
		guest("Soundtrack", "2007", true, song("7", "Exclusive"), song("8", "Hit"), song("9", "Owned Exclusive")),
		guest("Friend's Single", "2009", false, song("10", "Duet (feat. Some Band)")),
		guest("Namesake's Tape", "2023", false, song("11", "Trap Trap")),
	}
	saveCatalog("sp-s", list, time.Now().Unix())
	cat, err := GetArtistCatalog("Some Band", false, nil)
	if err != nil || cat.Stale {
		t.Fatalf("stale %v, err %v; want a current list", cat.Stale, err)
	}
	got := map[string][]MissingSong{}
	for _, r := range cat.Releases {
		if r.Type == "appears_on" {
			got[r.ID] = r.Missing
			if r.TotalTracks != len(r.Missing) || r.InLibrary {
				t.Errorf("%s: total %d for %d missing songs, inLibrary %v", r.ID, r.TotalTracks, len(r.Missing), r.InLibrary)
			}
		}
	}
	if len(got) != 2 || len(got["Soundtrack"]) != 1 || got["Soundtrack"][0].ID != "7" || len(got["Friend's Single"]) != 1 {
		t.Errorf("got %v, want only the soundtrack's exclusive and the friend's single", got)
	}

	// Saved before songs were looked up: hidden, and refreshed.
	saveCatalog("sp-s", []catalogRelease{list[0], {ID: "old", Name: "Old", Type: "appears_on"}}, time.Now().Unix())
	if cat, err = GetArtistCatalog("Some Band", false, nil); err != nil || !cat.Stale || len(cat.Releases) != 1 {
		t.Errorf("old list: %d releases, stale %v, err %v; want 1, true", len(cat.Releases), cat.Stale, err)
	}
}

func TestSongsByGoesByArtistID(t *testing.T) {
	var album map[string]interface{}
	if err := json.Unmarshal([]byte(`{"data":{"albumUnion":{"tracksV2":{"items":[
		{"track":{"uri":"spotify:track:a","name":"Ours","duration":{"totalMilliseconds":61000},"artists":{"items":[{"uri":"spotify:artist:x","profile":{"name":"Host"}},{"uri":"spotify:artist:me","profile":{"name":"Me"}}]}}},
		{"track":{"uri":"spotify:track:b","name":"Theirs","artists":{"items":[{"uri":"spotify:artist:other","profile":{"name":"Me"}}]}}}]}}}}`), &album); err != nil {
		t.Fatal(err)
	}
	got := songsBy(album, "me")
	if len(got) != 1 || got[0] != (catalogTrack{ID: "a", Name: "Ours", Artists: "Host, Me", Seconds: 61}) {
		t.Errorf("got %+v", got)
	}
}

func TestArtistPlaylistsBelongToThatArtist(t *testing.T) {
	openTestLibrary(t)
	mustExec(t, libDB, "INSERT INTO artist_art(name, path, spotify_id) VALUES('Halo', '', 'game')")
	// Saved under the bare name by earlier versions, namesakes included.
	mustExec(t, libDB, "INSERT INTO artist_sp_playlists(artist, pos, spid, url, name, image) VALUES('Halo', 0, 'wrong', '', 'This Is Halo', '')")
	mustExec(t, libDB, "INSERT INTO artist_sp_playlists_meta(artist, checked_at) VALUES('Halo', ?)", time.Now().Unix())
	oldSearch, oldRefs := searchPlaylists, playlistTrackRefs
	t.Cleanup(func() { searchPlaylists, playlistTrackRefs = oldSearch, oldRefs })
	searches, failing := 0, true
	searchPlaylists = func(q string) ([]SearchResult, error) {
		searches++
		hit := func(id, owner string) SearchResult {
			return SearchResult{ID: id, Name: q, Owner: owner, ExternalURL: id}
		}
		if q == "This Is Halo" {
			return []SearchResult{hit("singer", "Spotify"), hit("fan", "Someone"), hit("game", "Spotify")}, nil
		}
		return []SearchResult{hit("singer-radio", "Spotify")}, nil
	}
	playlistTrackRefs = func(url string) ([]SpotifyTrackRef, error) {
		if failing {
			return nil, errors.New("offline")
		}
		if url == "game" {
			return []SpotifyTrackRef{{ArtistID: "guest"}, {ArtistID: "game"}, {ArtistID: "game"}}, nil
		}
		return []SpotifyTrackRef{{ArtistID: "singer"}, {ArtistID: "singer"}, {ArtistID: "game"}}, nil
	}
	if got, err := GetArtistSpotifyPlaylists("Halo"); err != nil || len(got) != 0 {
		t.Fatalf("offline: %v, %v; the old list must not come back", got, err)
	}
	failing = false
	for range 2 {
		got, err := GetArtistSpotifyPlaylists("Halo")
		if err != nil || len(got) != 1 || got[0].ID != "game" {
			t.Fatalf("got %v, %v; want only the matched artist's playlist", got, err)
		}
	}
	if searches != 3 { // one failed look, one complete one, then the saved list
		t.Errorf("%d searches, want 3", searches)
	}
}
