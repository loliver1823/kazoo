package backend

// Songs an artist only has on somebody else's record: a soundtrack exclusive,
// a guest spot. Spotify's "Appears On" shelf is mostly compilations repeating
// songs from the artist's own albums, so what matters is the songs, not the
// records.

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// newGuestSongs picks, per appears_on release, the artist's songs that are on
// none of their own releases and not in the library. A live take or another
// mix of a known song isn't a different song. One found on several records is
// listed on the first of them.
func newGuestSongs(idx *ownedIndex, page string, list []catalogRelease) map[string][]MissingSong {
	known := map[string]bool{}
	lastOwn := ""
	var guests []catalogRelease
	for _, r := range list {
		if r.Type == "appears_on" {
			guests = append(guests, r)
			continue
		}
		lastOwn = max(lastOwn, r.Date)
		known[songKey(r.Name)] = true
		for _, t := range r.Tracks {
			known[songKey(t.Name)] = true
		}
	}
	// The earliest record is the likeliest original, a compilation the least.
	sort.SliceStable(guests, func(i, j int) bool {
		if guests[i].Date != guests[j].Date {
			return guests[i].Date < guests[j].Date
		}
		return !guests[i].Various && guests[j].Various
	})
	out := map[string][]MissingSong{}
	for _, r := range guests {
		if !r.Various && yearsBetween(lastOwn, r.Date) > guestGapYears {
			continue
		}
		albumKey := recordingKey(r.Name)
		for _, t := range r.Tracks {
			key := songKey(t.Name)
			if key == "" || known[key] || len(idx.songs[page+"|"+key]) > 0 || idx.owns(t, page, albumKey) {
				continue
			}
			known[key] = true
			out[r.ID] = append(out[r.ID], missingSong(t))
		}
	}
	return out
}

// Long after a band's last record, a "feature" on someone else's is nearly
// always another act of the same name filed under them.
const guestGapYears = 8

// yearsBetween compares the years of two release dates, 0 when either is
// unknown.
func yearsBetween(from, to string) int {
	if len(from) < 4 || len(to) < 4 {
		return 0
	}
	a, errA := strconv.Atoi(from[:4])
	b, errB := strconv.Atoi(to[:4])
	if errA != nil || errB != nil {
		return 0
	}
	return b - a
}

// fetchArtistAppearsOn reads the "Appears On" shelf out of the artist
// overview call, with the artist's songs on each release. Best-effort: a
// release whose songs can't be read is left out.
func fetchArtistAppearsOn(ctx context.Context, artistID string) []catalogRelease {
	client := NewSpotifyClient()
	if err := client.Initialize(); err != nil {
		return nil
	}
	data, err := client.Query(map[string]interface{}{
		"variables":     map[string]interface{}{"uri": "spotify:artist:" + artistID, "locale": ""},
		"operationName": "queryArtistOverview",
		"extensions": map[string]interface{}{
			"persistedQuery": map[string]interface{}{"version": 1, "sha256Hash": artistOverviewQueryHash},
		},
	})
	if err != nil {
		return nil
	}
	list := parseAppearsOn(data)
	var wg sync.WaitGroup
	slots := make(chan struct{}, 4)
	for i := range list {
		wg.Add(1)
		go func(r *catalogRelease) {
			defer wg.Done()
			slots <- struct{}{}
			defer func() { <-slots }()
			if ctx.Err() == nil {
				r.Tracks = fetchSongsBy(client, r.ID, artistID)
			}
		}(&list[i])
	}
	wg.Wait()
	out := []catalogRelease{}
	for _, r := range list {
		if len(r.Tracks) > 0 {
			out = append(out, r)
		}
	}
	return out
}

func parseAppearsOn(data map[string]interface{}) []catalogRelease {
	out := []catalogRelease{}
	for _, it := range getSlice(getMap(getMap(getMap(getMap(data, "data"), "artistUnion"), "relatedContent"), "appearsOn"), "items") {
		m, _ := it.(map[string]interface{})
		rels := getSlice(getMap(m, "releases"), "items")
		if len(rels) == 0 {
			continue
		}
		r, _ := rels[0].(map[string]interface{})
		id, name := getString(r, "id"), getString(r, "name")
		if id == "" || name == "" {
			continue
		}
		date := ""
		if year := int(getFloat64(getMap(r, "date"), "year")); year > 0 {
			date = fmt.Sprintf("%d", year)
		}
		cover := ""
		for _, src := range getSlice(getMap(r, "coverArt"), "sources") {
			if sm, ok := src.(map[string]interface{}); ok && (cover == "" || int(getFloat64(sm, "height")) == 300) {
				cover = getString(sm, "url")
			}
		}
		out = append(out, catalogRelease{
			ID: id, Name: name, Type: "appears_on", Date: date, Cover: cover,
			URL: "https://open.spotify.com/album/" + id, Various: getString(r, "type") == "COMPILATION",
		})
	}
	return out
}

// fetchSongsBy lists the songs on an album credited to one artist, by ID.
func fetchSongsBy(client *SpotifyClient, albumID, artistID string) []catalogTrack {
	data, err := client.Query(map[string]interface{}{
		"variables":     map[string]interface{}{"uri": "spotify:album:" + albumID, "locale": "", "offset": 0, "limit": 300},
		"operationName": "getAlbum",
		"extensions": map[string]interface{}{
			"persistedQuery": map[string]interface{}{"version": 1, "sha256Hash": albumQueryHash},
		},
	})
	if err != nil {
		return nil
	}
	return songsBy(data, artistID)
}

func songsBy(album map[string]interface{}, artistID string) []catalogTrack {
	var out []catalogTrack
	for _, it := range getSlice(getMap(getMap(getMap(album, "data"), "albumUnion"), "tracksV2"), "items") {
		m, _ := it.(map[string]interface{})
		t := getMap(m, "track")
		var names []string
		credited := false
		for _, a := range getSlice(getMap(t, "artists"), "items") {
			am, _ := a.(map[string]interface{})
			credited = credited || getString(am, "uri") == "spotify:artist:"+artistID
			names = append(names, getString(getMap(am, "profile"), "name"))
		}
		if credited {
			out = append(out, catalogTrack{
				ID: strings.TrimPrefix(getString(t, "uri"), "spotify:track:"), Name: getString(t, "name"),
				Artists: strings.Join(names, ", "), Seconds: int(getFloat64(getMap(t, "duration"), "totalMilliseconds") / 1000),
			})
		}
	}
	return out
}
