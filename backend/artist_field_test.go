package backend

import (
	"encoding/json"
	"reflect"
	"testing"

	"kazoo/backend/internal/taglib"
)

// AUD-011: only ";" separates artists in a serialized field. These names
// are each ONE artist, and every helper that splits artist text must keep
// them whole.
var oneArtistNames = []string{
	"Chunk! No, Captain Chunk!",
	"Tyler, The Creator",
	"Earth, Wind & Fire",
	"Simon & Garfunkel",
	"AC/DC",
	"Crosby, Stills, Nash & Young",
}

func TestSplitArtistFieldSplitsOnSemicolonOnly(t *testing.T) {
	cases := []struct {
		in   string
		want []string
	}{
		{"Chunk! No, Captain Chunk!", []string{"Chunk! No, Captain Chunk!"}},
		{"Chunk! No, Captain Chunk!; We The Kings", []string{"Chunk! No, Captain Chunk!", "We The Kings"}},
		{"Simon & Garfunkel;AC/DC", []string{"Simon & Garfunkel", "AC/DC"}},
		{"A ； B", []string{"A", "B"}}, // fullwidth semicolon, as the scanner accepts
		{" ; Lone ; ", []string{"Lone"}},
		{"", nil},
	}
	for _, tc := range cases {
		got := SplitArtistField(tc.in)
		if len(got) == 0 && len(tc.want) == 0 {
			continue
		}
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("SplitArtistField(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
	for _, name := range oneArtistNames {
		if got := SplitArtistField(name); len(got) != 1 || got[0] != name {
			t.Errorf("SplitArtistField(%q) = %q, want it whole", name, got)
		}
	}
}

func TestJoinArtistFieldRoundTripsThroughSplit(t *testing.T) {
	names := []string{"Chunk! No, Captain Chunk!", "Simon & Garfunkel", "AC/DC"}
	joined := JoinArtistField(append([]string{" "}, names...))
	if joined != "Chunk! No, Captain Chunk!; Simon & Garfunkel; AC/DC" {
		t.Fatalf("JoinArtistField = %q", joined)
	}
	if got := SplitArtistField(joined); !reflect.DeepEqual(got, names) {
		t.Fatalf("round trip = %q, want %q", got, names)
	}
}

func TestGetFirstArtistKeepsCommaAmpersandAndSlashNames(t *testing.T) {
	cases := map[string]string{
		"Chunk! No, Captain Chunk!":               "Chunk! No, Captain Chunk!",
		"Chunk! No, Captain Chunk!; We The Kings": "Chunk! No, Captain Chunk!",
		"Simon & Garfunkel":                       "Simon & Garfunkel",
		"AC/DC; Someone":                          "AC/DC",
		"Earth, Wind & Fire":                      "Earth, Wind & Fire",
		"  Padded  ":                              "Padded",
		"":                                        "",
		"Crosby, Stills, Nash & Young; Neil Young": "Crosby, Stills, Nash & Young",
	}
	for in, want := range cases {
		if got := GetFirstArtist(in); got != want {
			t.Errorf("GetFirstArtist(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestFirstArtistFilenameKeepsCommaName(t *testing.T) {
	// "Use first artist only" renders file names through GetFirstArtist.
	// Before AUD-011 this produced "Chunk! No - Hide Out.flac".
	got := BuildExpectedFilename("Hide Out", GetFirstArtist("Chunk! No, Captain Chunk!"), "Pardon My French",
		GetFirstArtist("Chunk! No, Captain Chunk!"), "2013-03-19", "{artist} - {title}", "", "", false, 0, 1, 1, true, "")
	if want := "Chunk! No, Captain Chunk! - Hide Out.flac"; got != want {
		t.Fatalf("filename = %q, want %q", got, want)
	}
}

func TestTagWriterNeverSplitsArtistsOnComma(t *testing.T) {
	// Even with the "comma" artist separator chosen, a comma is part of a
	// name: the tag writer must not turn one band into two ARTIST values.
	for _, sep := range []string{",", ";"} {
		tags := buildTagMap("song.flac", Metadata{
			Title:       "Hide Out",
			Artist:      "Chunk! No, Captain Chunk!",
			AlbumArtist: "Chunk! No, Captain Chunk!",
			Composer:    "Bert Poncet, Paul Poncet",
			Separator:   sep,
		})
		if got := tags[taglib.Artist]; !reflect.DeepEqual(got, []string{"Chunk! No, Captain Chunk!"}) {
			t.Errorf("separator %q: ARTIST = %q, want the one band", sep, got)
		}
		if got := tags[taglib.AlbumArtist]; !reflect.DeepEqual(got, []string{"Chunk! No, Captain Chunk!"}) {
			t.Errorf("separator %q: ALBUMARTIST = %q, want the one band", sep, got)
		}
		if got := tags[taglib.Composer]; !reflect.DeepEqual(got, []string{"Bert Poncet, Paul Poncet"}) {
			t.Errorf("separator %q: COMPOSER = %q, want it unsplit", sep, got)
		}
	}
	// A semicolon still makes a multi-value tag, whatever the setting.
	tags := buildTagMap("song.flac", Metadata{Artist: "Chunk! No, Captain Chunk!; We The Kings", Separator: ","})
	if got := tags[taglib.Artist]; !reflect.DeepEqual(got, []string{"Chunk! No, Captain Chunk!", "We The Kings"}) {
		t.Errorf("ARTIST = %q, want two values split on ';'", got)
	}
}

func TestPlaylistRefKeepsCommaArtistName(t *testing.T) {
	// Playlist Sync / playlist matching fetch rows joined with
	// ArtistFieldSeparator; the ref must carry the real credited names.
	ref := SpotifyTrackRefFromPlaylistTrack(AlbumTrackMetadata{
		SpotifyID:  "sp1",
		Name:       "Hide Out",
		Artists:    JoinArtistField([]string{"Chunk! No, Captain Chunk!", "Simon & Garfunkel"}),
		AlbumName:  "Pardon My French",
		DurationMS: 201000,
		AlbumID:    "al1",
		ArtistID:   "ar1",
	})
	want := []string{"Chunk! No, Captain Chunk!", "Simon & Garfunkel"}
	if !reflect.DeepEqual(ref.ArtistNames, want) {
		t.Fatalf("ArtistNames = %q, want %q", ref.ArtistNames, want)
	}
	if ref.SpotifyID != "sp1" || ref.Album != "Pardon My French" || ref.DurationMs != 201000 || ref.AlbumID != "al1" || ref.ArtistID != "ar1" {
		t.Fatalf("ref fields not carried over: %+v", ref)
	}
}

func TestSpotifyTrackArtistsDataKeepsCommaName(t *testing.T) {
	// Clickable artist links pair names with artist IDs by position.
	raw := &apiTrackResponse{
		ID:        "t1",
		Name:      "Hide Out",
		Artists:   "Chunk! No, Captain Chunk!; We The Kings",
		ArtistIds: []string{"id-chunk", "id-wtk"},
	}
	got := (&SpotifyMetadataClient{}).formatTrackData(raw).Track.ArtistsData
	if len(got) != 2 {
		t.Fatalf("ArtistsData = %+v, want two artists", got)
	}
	if got[0].ID != "id-chunk" || got[0].Name != "Chunk! No, Captain Chunk!" {
		t.Errorf("first artist = %+v, want id-chunk named \"Chunk! No, Captain Chunk!\"", got[0])
	}
	if got[1].ID != "id-wtk" || got[1].Name != "We The Kings" {
		t.Errorf("second artist = %+v, want id-wtk named \"We The Kings\"", got[1])
	}
}

// albumFixture is the minimal Spotify albumUnion shape FilterAlbum reads:
// one track credited to the comma-named band plus a second artist.
func albumFixture() map[string]interface{} {
	artist := func(id, name string) map[string]interface{} {
		return map[string]interface{}{"uri": "spotify:artist:" + id, "profile": map[string]interface{}{"name": name}}
	}
	return map[string]interface{}{"data": map[string]interface{}{"albumUnion": map[string]interface{}{
		"name":    "Pardon My French",
		"artists": map[string]interface{}{"items": []interface{}{artist("id-chunk", "Chunk! No, Captain Chunk!")}},
		"tracksV2": map[string]interface{}{"items": []interface{}{
			map[string]interface{}{"track": map[string]interface{}{
				"name": "Hide Out",
				"uri":  "spotify:track:t1",
				"artists": map[string]interface{}{"items": []interface{}{
					artist("id-chunk", "Chunk! No, Captain Chunk!"),
					artist("id-wtk", "We The Kings"),
				}},
			}},
		}},
	}}}
}

func TestAlbumArtistLinksPairIDsWithStructuredNames(t *testing.T) {
	// Clickable artist links must name each ID by the artist it belongs to,
	// whatever separator the credit text was joined with — even "comma",
	// where "Chunk! No, Captain Chunk!, We The Kings" cannot be split back.
	for _, sep := range []string{", ", "; "} {
		raw, err := json.Marshal(FilterAlbum(albumFixture(), sep))
		if err != nil {
			t.Fatal(err)
		}
		var album apiAlbumResponse
		if err := json.Unmarshal(raw, &album); err != nil {
			t.Fatal(err)
		}
		payload, err := (&SpotifyMetadataClient{}).formatAlbumData(&album, nil)
		if err != nil || len(payload.TrackList) != 1 {
			t.Fatalf("separator %q: payload = %+v, err = %v", sep, payload, err)
		}
		got := payload.TrackList[0].ArtistsData
		want := []ArtistSimple{
			{ID: "id-chunk", Name: "Chunk! No, Captain Chunk!", ExternalURL: "https://open.spotify.com/artist/id-chunk"},
			{ID: "id-wtk", Name: "We The Kings", ExternalURL: "https://open.spotify.com/artist/id-wtk"},
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("separator %q: ArtistsData = %+v, want %+v", sep, got, want)
		}
	}
}

func TestArtistsDataFromLeavesNamesEmptyWhenMisaligned(t *testing.T) {
	// A name list that does not line up with the IDs is not guessed at.
	got := artistsDataFrom([]string{"a", "b"}, []string{"Only One"})
	if len(got) != 2 || got[0].Name != "" || got[1].Name != "" || got[0].ID != "a" || got[1].ID != "b" {
		t.Fatalf("artistsDataFrom = %+v, want IDs kept and names left empty", got)
	}
}
