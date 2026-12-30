package backend

// Deciding what the library already has: online search results and an
// artist's releases are compared with the local tracks here, so both pages
// agree on what is owned and what can be fetched.

import (
	"regexp"
	"strings"
)

// Decorations that name the same recording. Anything else in brackets or
// after a dash (live, acoustic, remix, "Taylor's Version") is a different one
// and stays part of the key.
var sameRecordingRe = regexp.MustCompile(`^(feat\b|ft\b|featuring\b|with )|remaster|deluxe|expanded|anniversary|explicit|bonus track|\bedition\b|^(album|single|original|stereo|mono)( version| mix)?$|soundtrack|motion picture|^(us|uk|international|int'l|japan(ese)?|standard)\b`)

var anniversaryTailRe = regexp.MustCompile(`\s+\d+(st|nd|rd|th) anniversary( edition)?$`)

var titleBracketRe = regexp.MustCompile(`\(([^()]*)\)|\[([^\[\]]*)\]`)

// recordingKey reduces a track or album title to what identifies it: "Red",
// "Red (Deluxe Edition)" and "Red - Remastered" are one, "Red (Live)" is not.
func recordingKey(title string) string {
	s := strings.ToLower(title)
	s = titleBracketRe.ReplaceAllStringFunc(s, func(m string) string {
		inner := strings.TrimSpace(m[1 : len(m)-1])
		if sameRecordingRe.MatchString(inner) {
			return " "
		}
		return " " + inner + " "
	})
	s = anniversaryTailRe.ReplaceAllString(strings.TrimSpace(s), "")
	if i := strings.LastIndex(s, " - "); i > 0 && sameRecordingRe.MatchString(strings.TrimSpace(s[i+3:])) {
		s = s[:i]
	}
	for _, m := range []string{" feat. ", " feat ", " ft. ", " ft ", " featuring "} {
		if i := strings.Index(s, m); i > 0 {
			s = s[:i]
		}
	}
	return normArtistName(s)
}

// songKey is the bare song name, shared by every version of it.
func songKey(title string) string {
	s := strings.ToLower(title)
	for _, mark := range []string{" - ", " (", " ["} {
		if i := strings.Index(s, mark); i > 0 {
			s = s[:i]
		}
	}
	return normArtistName(s)
}

type ownedTrack struct {
	id      int64
	title   string
	album   string // recordingKey of its album
	seconds int
}

type ownedAlbum struct {
	album  LibraryAlbum
	tracks map[int64]bool
}

// ownedIndex answers "is this in the library?" for any artist. Keys are
// normalized names joined with "|", artist first.
type ownedIndex struct {
	tracks map[string][]ownedTrack // by recordingKey
	songs  map[string][]ownedTrack // by songKey
	albums map[string]*ownedAlbum
	// Matches fixed by hand: Spotify ID to library track, and the lengths of
	// those songs by recordingKey (see applyFixedMatches).
	fixed      map[string]int64
	fixedSongs map[string][]int
}

func loadOwnedIndex() (*ownedIndex, error) {
	idx := &ownedIndex{tracks: map[string][]ownedTrack{}, songs: map[string][]ownedTrack{}, albums: map[string]*ownedAlbum{}, fixed: map[string]int64{}}
	if libDB == nil {
		return idx, nil
	}
	fixed, err := libDB.Query("SELECT o.spotify_id, o.track_id FROM track_match_overrides o JOIN tracks t ON t.id = o.track_id")
	if err != nil {
		return nil, err
	}
	for fixed.Next() {
		var spotifyID string
		var trackID int64
		if fixed.Scan(&spotifyID, &trackID) == nil && spotifyID != "" {
			idx.fixed[spotifyID] = trackID
		}
	}
	fixed.Close()
	// The second half is virtual membership: a song that appears on two
	// releases is one file, listed on the other release through album_refs.
	rows, err := libDB.Query(`
		SELECT t.id, COALESCE(t.title,''), COALESCE(t.album,''), COALESCE(t.album_id,''), COALESCE(t.album_artist,''),
			COALESCE(t.year,0), COALESCE(t.duration,0), t.path, COALESCE(ta.name,'')
			FROM tracks t LEFT JOIN track_artists ta ON ta.track_id = t.id
		UNION ALL
		SELECT t.id, COALESCE(t.title,''), COALESCE(r.album,''), r.album_id, COALESCE(r.album_artist,''),
			COALESCE(r.year,0), COALESCE(t.duration,0), t.path, ''
			FROM album_refs r JOIN tracks t ON t.id = r.track_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	artistKeys := map[string]string{}
	artistKey := func(name string) string {
		k, ok := artistKeys[name]
		if !ok {
			k = normArtistName(name)
			artistKeys[name] = k
		}
		return k
	}
	for rows.Next() {
		var id int64
		var title, album, albumID, albumArtist, path, artist string
		var year, seconds int
		if err := rows.Scan(&id, &title, &album, &albumID, &albumArtist, &year, &seconds, &path, &artist); err != nil {
			return nil, err
		}
		titleKey, albumKey := recordingKey(title), recordingKey(album)
		seen := ""
		for _, name := range []string{albumArtist, artist} {
			ak := artistKey(name)
			if ak == "" || ak == seen {
				continue
			}
			seen = ak
			if titleKey != "" {
				t := ownedTrack{id: id, title: title, album: albumKey, seconds: seconds}
				idx.tracks[ak+"|"+titleKey] = append(idx.tracks[ak+"|"+titleKey], t)
				song := ak + "|" + songKey(title)
				idx.songs[song] = append(idx.songs[song], t)
			}
			if albumKey == "" || albumID == "" {
				continue
			}
			a := idx.albums[ak+"|"+albumKey]
			if a == nil {
				a = &ownedAlbum{
					album:  LibraryAlbum{ID: albumID, Title: album, AlbumArtist: albumArtist, Year: year, CoverPath: path},
					tracks: map[int64]bool{},
				}
				idx.albums[ak+"|"+albumKey] = a
			}
			a.tracks[id] = true
		}
	}
	return idx, rows.Err()
}

// Online credits arrive joined with ", ", library ones with ";".
var creditSeparatorRe = regexp.MustCompile(`\s*[;；]\s*|, `)

// creditKeys lists the names a joined credit may stand for. The whole string
// is tried too: "Tyler, The Creator" is one artist.
func creditKeys(credit string) []string {
	var out []string
	for _, name := range append([]string{credit}, creditSeparatorRe.Split(credit, -1)...) {
		if k := normArtistName(name); k != "" {
			out = append(out, k)
		}
	}
	return out
}

// sameLengthSeconds: two copies of one recording differ by a moment of
// silence at most; a live take or an edit under the same name differs more.
const sameLengthSeconds = 3

// track returns the library track holding this recording (0 = not owned).
// albumKey, when known, also accepts the same song on the same album.
func (x *ownedIndex) track(artists []string, title string, seconds int, albumKey string) int64 {
	key := recordingKey(title)
	if key == "" {
		return 0
	}
	for _, a := range artists {
		for _, t := range x.tracks[a+"|"+key] {
			diff := t.seconds - seconds
			if t.seconds == 0 || seconds == 0 || (diff <= sameLengthSeconds && diff >= -sameLengthSeconds) ||
				(albumKey != "" && t.album == albumKey) {
				return t.id
			}
		}
	}
	// Stores word a version differently ("Live at X - 12.17.24" and "Live at
	// X, 12.17.2024"): same song, same length, nearly the same wording.
	if seconds == 0 {
		return 0
	}
	for _, a := range artists {
		for _, t := range x.songs[a+"|"+songKey(title)] {
			if diff := t.seconds - seconds; diff <= 1 && diff >= -1 && versionWordsAgree(t.title, title) {
				return t.id
			}
		}
	}
	return 0
}

var wordRe = regexp.MustCompile(`[\p{L}\p{N}]+`)

// versionWordsAgree reports whether two decorated titles describe the same
// version. An instrumental and an a cappella share a length but not words.
func versionWordsAgree(a, b string) bool {
	words := func(s string) map[string]bool {
		out := map[string]bool{}
		for _, w := range wordRe.FindAllString(strings.ToLower(s), -1) {
			out[w] = true
		}
		for w := range out {
			if len(w) == 4 && strings.HasPrefix(w, "20") { // 2024 and 24
				delete(out, w)
				out[w[2:]] = true
			}
		}
		return out
	}
	wa, wb := words(a), words(b)
	if len(wa) < len(wb) {
		wa, wb = wb, wa
	}
	shared := 0
	for w := range wb {
		if wa[w] {
			shared++
		}
	}
	// Short titles need every word to agree; long ones may differ by a fifth.
	return len(wb) > 0 && shared*5 >= len(wa)*4
}

func (x *ownedIndex) albumByTitle(artists []string, title string) *ownedAlbum {
	key := recordingKey(title)
	if key == "" {
		return nil
	}
	for _, a := range artists {
		if al := x.albums[a+"|"+key]; al != nil {
			return al
		}
	}
	return nil
}

// OnlineItem is one search result to look up in the library.
type OnlineItem struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Artist      string `json:"artist"`
	DurationMS  int    `json:"durationMs"`
	TotalTracks int    `json:"totalTracks"`
}

type OnlineMatchRequest struct {
	Artists []OnlineItem `json:"artists"`
	Albums  []OnlineItem `json:"albums"`
	Tracks  []OnlineItem `json:"tracks"`
}

type OnlineAlbumMatch struct {
	Album LibraryAlbum `json:"album"`
	Have  int          `json:"have"`
}

// OnlineMatches holds only what the library has, keyed by online id.
type OnlineMatches struct {
	Artists map[string]string           `json:"artists"`
	Albums  map[string]OnlineAlbumMatch `json:"albums"`
	Tracks  map[string]int64            `json:"tracks"`
}

// MatchOnline reports which online results the library already has.
func MatchOnline(req OnlineMatchRequest) (OnlineMatches, error) {
	out := OnlineMatches{Artists: map[string]string{}, Albums: map[string]OnlineAlbumMatch{}, Tracks: map[string]int64{}}
	if libDB == nil {
		return out, nil
	}
	for _, a := range req.Artists {
		name, err := FindLibraryArtistName(a.Name)
		if err != nil {
			return out, err
		}
		// Two artists can share a name: a stored match to another one wins.
		if stored := artistSpotifyMatch(name); name == "" || (stored != "" && stored != a.ID) {
			continue
		}
		out.Artists[a.ID] = name
	}
	if len(req.Albums) == 0 && len(req.Tracks) == 0 {
		return out, nil
	}
	idx, err := loadOwnedIndex()
	if err != nil {
		return out, err
	}
	for _, a := range req.Albums {
		if al := idx.albumByTitle(creditKeys(a.Artist), a.Name); al != nil {
			al.album.TrackCount = len(al.tracks)
			out.Albums[a.ID] = OnlineAlbumMatch{Album: al.album, Have: len(al.tracks)}
		}
	}
	for _, t := range req.Tracks {
		if id := idx.track(creditKeys(t.Artist), t.Name, t.DurationMS/1000, ""); id != 0 {
			out.Tracks[t.ID] = id
		}
	}
	return out, nil
}

// LinkOnlineArtist returns the name under which an online artist's page opens:
// the library's spelling when the artist is there, else the online one. It is
// "" when that name already belongs to a different artist.
func LinkOnlineArtist(name, spotifyID string) (string, error) {
	name, spotifyID = strings.TrimSpace(name), strings.TrimSpace(spotifyID)
	if libDB == nil || name == "" || spotifyID == "" {
		return "", nil
	}
	own, err := FindLibraryArtistName(name)
	if err != nil {
		return "", err
	}
	if own != "" {
		name = own
	}
	switch artistSpotifyMatch(name) {
	case spotifyID:
	case "":
		saveArtistSpotifyMatch(name, spotifyID)
	default:
		return "", nil
	}
	return name, nil
}
