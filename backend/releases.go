package backend

// An artist's full Spotify discography compared against the local library, so
// the artist page can show every release and offer the missing ones.

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"
)

type ArtistReleaseCheck struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Type        string `json:"type"` // album, single, ep, compilation, appears_on
	ReleaseDate string `json:"releaseDate"`
	Cover       string `json:"cover"`
	URL         string `json:"url"`
	TotalTracks int    `json:"totalTracks"`
	// HaveTracks: how many of this release's songs the library already has, on
	// any release. InLibrary means all of them; 0 < HaveTracks < TotalTracks
	// marks the release incomplete.
	HaveTracks int  `json:"haveTracks"`
	InLibrary  bool `json:"inLibrary"`
	// AlbumID is the library album holding this release, "" when its songs are
	// only owned through other releases (a single that is on an owned album).
	AlbumID string `json:"albumId"`
	// Extra marks a missing release that isn't new music: remixes, live and
	// instrumental versions, and editions of a release listed elsewhere.
	Extra bool `json:"extra"`
}

type ArtistCatalog struct {
	SpotifyID string               `json:"spotifyId"`
	Releases  []ArtistReleaseCheck `json:"releases"`
	CheckedAt int64                `json:"checkedAt"` // unix seconds
	// Stale: the saved list is old enough to be worth refreshing.
	Stale bool `json:"stale"`
	// Partial: the songs of each release are still being fetched, so what is
	// owned and which copy is explicit isn't settled yet.
	Partial bool `json:"partial"`
}

const catalogFreshFor = 24 * time.Hour

// catalogRelease is one release as saved in artist_catalog.
type catalogRelease struct {
	ID       string         `json:"id"`
	Name     string         `json:"name"`
	Type     string         `json:"type"`
	Date     string         `json:"date"`
	Cover    string         `json:"cover"`
	URL      string         `json:"url"`
	Total    int            `json:"total"`
	Explicit bool           `json:"explicit,omitempty"`
	Tracks   []catalogTrack `json:"tracks,omitempty"`
}

type catalogTrack struct {
	Name    string `json:"name"`
	Artists string `json:"artists"`
	Seconds int    `json:"seconds"`
}

// GetArtistCatalog lists an artist's releases with what the library has of
// each. Fetching a discography takes one request per release, so the list is
// saved and answered from there; refresh fetches it again. onPartial, when
// given, gets the bare release list as soon as it is known.
func GetArtistCatalog(name string, refresh bool, onPartial func(ArtistCatalog)) (ArtistCatalog, error) {
	out := ArtistCatalog{Releases: []ArtistReleaseCheck{}}
	name = strings.TrimSpace(name)
	if name == "" {
		return out, nil
	}
	spid := artistSpotifyMatch(name)
	if spid == "" {
		if spid = autoMatchSpotifyArtist(name); spid == "" {
			return out, fmt.Errorf("artist not matched on Spotify — use Fix match on this artist first")
		}
		saveArtistSpotifyMatch(name, spid)
	}
	out.SpotifyID = spid
	list, checkedAt := loadSavedCatalog(spid)
	if refresh || checkedAt == 0 {
		var onList func([]catalogRelease)
		if onPartial != nil && checkedAt == 0 {
			onList = func(list []catalogRelease) {
				if idx, err := loadOwnedIndex(); err == nil {
					onPartial(ArtistCatalog{SpotifyID: spid, Releases: checkReleases(idx, name, list), Partial: true})
				}
			}
		}
		fetched, err := fetchCatalog(spid, onList)
		if err != nil {
			return out, err
		}
		list, checkedAt = fetched, time.Now().Unix()
		saveCatalog(spid, list, checkedAt)
	}
	idx, err := loadOwnedIndex()
	if err != nil {
		return out, err
	}
	out.Releases = checkReleases(idx, name, list)
	out.CheckedAt = checkedAt
	out.Stale = time.Since(time.Unix(checkedAt, 0)) > catalogFreshFor
	return out, nil
}

func ensureCatalogTable() {
	libDB.Exec(`CREATE TABLE IF NOT EXISTS artist_catalog (
		spotify_id TEXT PRIMARY KEY, checked_at INTEGER NOT NULL, releases TEXT NOT NULL)`)
}

func loadSavedCatalog(spid string) ([]catalogRelease, int64) {
	if libDB == nil {
		return nil, 0
	}
	ensureCatalogTable()
	var data string
	var checkedAt int64
	if libDB.QueryRow("SELECT releases, checked_at FROM artist_catalog WHERE spotify_id = ?", spid).Scan(&data, &checkedAt) != nil {
		return nil, 0
	}
	var list []catalogRelease
	if json.Unmarshal([]byte(data), &list) != nil {
		return nil, 0
	}
	return list, checkedAt
}

func saveCatalog(spid string, list []catalogRelease, checkedAt int64) {
	if libDB == nil {
		return
	}
	data, err := json.Marshal(list)
	if err != nil {
		return
	}
	ensureCatalogTable()
	if _, err := libDB.Exec(`INSERT INTO artist_catalog(spotify_id, checked_at, releases) VALUES(?,?,?)
		ON CONFLICT(spotify_id) DO UPDATE SET checked_at=excluded.checked_at, releases=excluded.releases`, spid, checkedAt, string(data)); err != nil {
		Dbgf("saving the release list failed: %v\n", err)
	}
}

func fetchCatalog(spid string, onList func([]catalogRelease)) ([]catalogRelease, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	// The callback gets the release list first, then each release's songs.
	callback := func(data interface{}) {
		if p, ok := data.(ArtistDiscographyPayload); ok && onList != nil {
			onList(catalogReleases(p))
		}
	}
	data, err := GetFilteredSpotifyData(ctx, "https://open.spotify.com/artist/"+spid+"/discography/all", false, time.Second, ", ", callback)
	if err != nil {
		return nil, err
	}
	var payload ArtistDiscographyPayload
	switch p := data.(type) {
	case ArtistDiscographyPayload:
		payload = p
	case *ArtistDiscographyPayload:
		payload = *p
	default:
		return nil, fmt.Errorf("unexpected discography response")
	}
	// Releases the artist only appears on (soundtracks, compilations, other
	// artists' albums) — the Spotify artist page's "Appears On" shelf.
	return append(catalogReleases(payload), fetchArtistAppearsOn(spid)...), nil
}

func catalogReleases(payload ArtistDiscographyPayload) []catalogRelease {
	tracks := map[string][]catalogTrack{}
	for _, t := range payload.TrackList {
		tracks[t.AlbumID] = append(tracks[t.AlbumID], catalogTrack{Name: t.Name, Artists: t.Artists, Seconds: t.DurationMS / 1000})
	}
	var list []catalogRelease
	for _, a := range payload.AlbumList {
		if a.ID == "" {
			continue
		}
		url := a.ExternalURL
		if url == "" {
			url = "https://open.spotify.com/album/" + a.ID
		}
		list = append(list, catalogRelease{ID: a.ID, Name: a.Name, Type: strings.ToLower(a.AlbumType), Date: a.ReleaseDate,
			Cover: a.Images, URL: url, Total: a.TotalTracks, Explicit: a.IsExplicit, Tracks: tracks[a.ID]})
	}
	return list
}

var (
	cleanLabelRe    = regexp.MustCompile(`(?i)[(\[]\s*clean\b|\bclean (version|edit)\b|[-–]\s*clean\s*$`)
	explicitLabelRe = regexp.MustCompile(`(?i)\s*[(\[]\s*explicit\b[^)\]]*[)\]]`)
)

// distinctReleases drops clean versions (never wanted, and never a fallback)
// and repeated listings of the same release.
func distinctReleases(list []catalogRelease) []catalogRelease {
	key := func(r catalogRelease) string {
		return fmt.Sprintf("%s|%s|%d", normArtistName(explicitLabelRe.ReplaceAllString(r.Name, "")), r.Type, r.Total)
	}
	explicit := map[string]bool{}
	for _, r := range list {
		if r.Explicit {
			explicit[key(r)] = true
		}
	}
	out := []catalogRelease{}
	seen := map[string]bool{}
	for _, r := range list {
		k := key(r)
		if cleanLabelRe.MatchString(r.Name) || (!r.Explicit && explicit[k]) || seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, r)
	}
	return out
}

// extraReleaseRe matches release titles that are another version of known
// songs. Words that are also ordinary titles only count in brackets, after a
// dash, or in a phrase ("Live Forever" is a song, "Live in Texas" is not).
var extraReleaseRe = regexp.MustCompile(`(?i)\bremix(es|ed)?\b|\binstrumentals?\b|\ba ?cappellas?\b|\bacapellas?\b|\bkaraoke\b|\bcommentary\b|\btrack by track\b|\binterview\b|\bdemos\b|\bsetlist\b|\bunplugged\b|\bspotify sessions?\b|\blive (at|in|from|around|on)\b|([(\[]| - )[^)\]]*\b(live|acoustic|mix|rework|demo|video|sped up|slowed)\b`)

// markExtras sorts out what "missing" should mean: of several editions one is
// the release (the one most owned, else the largest) and the others are extras.
func markExtras(list []ArtistReleaseCheck) {
	group := func(r ArtistReleaseCheck) string {
		kind := r.Type
		if kind == "ep" {
			kind = "single"
		}
		return kind + "|" + recordingKey(r.Name)
	}
	best := map[string]int{}
	for i, r := range list {
		b, ok := best[group(r)]
		if ok {
			o := list[b]
			// Shares compared as cross products: have/total without division.
			mine, theirs := r.HaveTracks*max(o.TotalTracks, 1), o.HaveTracks*max(r.TotalTracks, 1)
			if mine < theirs || (mine == theirs && r.TotalTracks <= o.TotalTracks) {
				continue
			}
		}
		best[group(r)] = i
	}
	for i := range list {
		r := &list[i]
		// A single you have the song of is only missing its B-sides.
		bSides := r.Type == "single" && r.HaveTracks > 0
		r.Extra = !r.InLibrary && (bSides || extraReleaseRe.MatchString(r.Name) || best[group(*r)] != i)
	}
}

func checkReleases(idx *ownedIndex, artist string, list []catalogRelease) []ArtistReleaseCheck {
	out := []ArtistReleaseCheck{}
	page := normArtistName(artist)
	for _, r := range distinctReleases(list) {
		c := ArtistReleaseCheck{ID: r.ID, Name: r.Name, Type: r.Type, ReleaseDate: r.Date, Cover: r.Cover, URL: r.URL, TotalTracks: max(r.Total, len(r.Tracks))}
		onAlbum := 0
		if al := idx.albumByTitle([]string{page}, r.Name); al != nil {
			c.AlbumID, onAlbum = al.album.ID, len(al.tracks)
		}
		albumKey := recordingKey(r.Name)
		for _, t := range r.Tracks {
			if idx.track(append([]string{page}, creditKeys(t.Artists)...), t.Name, t.Seconds, albumKey) != 0 {
				c.HaveTracks++
			}
		}
		// Titles can be spelled differently on disk; owning at least as many
		// songs of this very release counts as well.
		c.HaveTracks = max(c.HaveTracks, onAlbum)
		if c.TotalTracks > 0 {
			c.HaveTracks = min(c.HaveTracks, c.TotalTracks)
		}
		c.InLibrary = c.HaveTracks > 0 && c.HaveTracks >= c.TotalTracks
		out = append(out, c)
	}
	markExtras(out)
	sort.SliceStable(out, func(i, j int) bool { return out[i].ReleaseDate > out[j].ReleaseDate })
	return out
}

// fetchArtistAppearsOn parses the "Appears On" shelf out of the artist
// overview call. Best-effort: an empty result just hides the section.
func fetchArtistAppearsOn(artistID string) []catalogRelease {
	out := []catalogRelease{}
	client := NewSpotifyClient()
	if err := client.Initialize(); err != nil {
		return out
	}
	payload := map[string]interface{}{
		"variables":     map[string]interface{}{"uri": "spotify:artist:" + artistID, "locale": ""},
		"operationName": "queryArtistOverview",
		"extensions": map[string]interface{}{
			"persistedQuery": map[string]interface{}{"version": 1, "sha256Hash": artistOverviewQueryHash},
		},
	}
	data, err := client.Query(payload)
	if err != nil {
		return out
	}
	items := getSlice(getMap(getMap(getMap(getMap(data, "data"), "artistUnion"), "relatedContent"), "appearsOn"), "items")
	for _, it := range items {
		m, ok := it.(map[string]interface{})
		if !ok {
			continue
		}
		rels := getSlice(getMap(m, "releases"), "items")
		if len(rels) == 0 {
			continue
		}
		r, ok := rels[0].(map[string]interface{})
		if !ok {
			continue
		}
		id, name := getString(r, "id"), getString(r, "name")
		if id == "" || name == "" {
			continue
		}
		year := 0
		if d := getMap(r, "date"); d != nil {
			if y, ok := d["year"].(float64); ok {
				year = int(y)
			}
		}
		cover := ""
		if ca := getMap(r, "coverArt"); ca != nil {
			for _, src := range getSlice(ca, "sources") {
				if sm, ok := src.(map[string]interface{}); ok {
					if h, ok := sm["height"].(float64); ok && int(h) == 300 {
						cover = getString(sm, "url")
					}
					if cover == "" {
						cover = getString(sm, "url")
					}
				}
			}
		}
		date := ""
		if year > 0 {
			date = fmt.Sprintf("%d", year)
		}
		out = append(out, catalogRelease{
			ID: id, Name: name, Type: "appears_on", Date: date,
			Cover: cover, URL: "https://open.spotify.com/album/" + id,
		})
	}
	return out
}
