package backend

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/text/cases"
	"golang.org/x/text/language"
)

var AppVersion = "Unknown"

const (
	musicBrainzAPIBase               = "https://musicbrainz.org/ws/2"
	musicBrainzRequestTimeout        = 10 * time.Second
	musicBrainzRequestRetries        = 3
	musicBrainzRequestRetryWait      = 3 * time.Second
	musicBrainzMinRequestInterval    = 1100 * time.Millisecond
	musicBrainzThrottleCooldownOn503 = 5 * time.Second
	musicBrainzStatusCheckSkipWindow = 5 * time.Minute
	// Long enough that a download does not repeat the lookup made ahead of it.
	musicBrainzNoGenreWindow = 2 * time.Minute
)

type musicBrainzStatusError struct {
	StatusCode int
}

func (e *musicBrainzStatusError) Error() string {
	return fmt.Sprintf("MusicBrainz API returned status: %d", e.StatusCode)
}

var errNoMusicBrainzGenre = errors.New("no genre tags found in MusicBrainz")

type musicBrainzInflightCall struct {
	done   chan struct{}
	result Metadata
	err    error
}

var (
	musicBrainzCache      sync.Map
	musicBrainzNoGenre    sync.Map // cache key -> when no genre was found
	musicBrainzInflightMu sync.Mutex
	musicBrainzInflight   = make(map[string]*musicBrainzInflightCall)

	musicBrainzThrottleMu  sync.Mutex
	musicBrainzNextRequest time.Time
	musicBrainzBlockedTill time.Time

	musicBrainzStatusMu          sync.RWMutex
	musicBrainzLastCheckedAt     time.Time
	musicBrainzLastCheckedOnline bool
)

func SetMusicBrainzStatusCheckResult(online bool) {
	musicBrainzStatusMu.Lock()
	defer musicBrainzStatusMu.Unlock()

	musicBrainzLastCheckedAt = time.Now()
	musicBrainzLastCheckedOnline = online
}

func ShouldSkipMusicBrainzMetadataFetch() bool {
	musicBrainzStatusMu.RLock()
	defer musicBrainzStatusMu.RUnlock()

	if musicBrainzLastCheckedAt.IsZero() {
		return false
	}

	if musicBrainzLastCheckedOnline {
		return false
	}

	return time.Since(musicBrainzLastCheckedAt) <= musicBrainzStatusCheckSkipWindow
}

type mbRelease struct {
	ID           string `json:"id"`
	Title        string `json:"title"`
	Status       string `json:"status"`
	ReleaseGroup struct {
		ID          string `json:"id"`
		Title       string `json:"title"`
		PrimaryType string `json:"primary-type"`
	} `json:"release-group"`
	Date    string `json:"date"`
	Country string `json:"country"`
	Media   []struct {
		Format string `json:"format"`
	} `json:"media"`
	LabelInfo []struct {
		Label struct {
			Name string `json:"name"`
		} `json:"label"`
	} `json:"label-info"`
}

type mbArtistCredit struct {
	Artist struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"artist"`
}

type mbRecording struct {
	ID           string           `json:"id"`
	Title        string           `json:"title"`
	Length       int              `json:"length"`
	Releases     []mbRelease      `json:"releases"`
	ArtistCredit []mbArtistCredit `json:"artist-credit"`
	Tags         []mbTag          `json:"tags"`
	Genres       []mbTag          `json:"genres"`
}

type MusicBrainzRecordingResponse struct {
	Recordings []mbRecording `json:"recordings"`
}

func musicBrainzCacheKey(isrc string, useSingleGenre bool) string {
	separator := strings.TrimSpace(GetSeparator())
	if separator == "" {
		separator = ";"
	}

	return strings.ToUpper(strings.TrimSpace(isrc)) + "|" + fmt.Sprintf("%t", useSingleGenre) + "|" + separator
}

func waitForMusicBrainzRequestSlot() {
	musicBrainzThrottleMu.Lock()

	readyAt := musicBrainzNextRequest
	if musicBrainzBlockedTill.After(readyAt) {
		readyAt = musicBrainzBlockedTill
	}

	now := time.Now()
	if readyAt.Before(now) {
		readyAt = now
	}

	musicBrainzNextRequest = readyAt.Add(musicBrainzMinRequestInterval)
	waitDuration := time.Until(readyAt)

	musicBrainzThrottleMu.Unlock()

	if waitDuration > 0 {
		time.Sleep(waitDuration)
	}
}

func noteMusicBrainzThrottle() {
	musicBrainzThrottleMu.Lock()
	defer musicBrainzThrottleMu.Unlock()

	cooldownUntil := time.Now().Add(musicBrainzThrottleCooldownOn503)
	if cooldownUntil.After(musicBrainzBlockedTill) {
		musicBrainzBlockedTill = cooldownUntil
	}
	if musicBrainzNextRequest.Before(musicBrainzBlockedTill) {
		musicBrainzNextRequest = musicBrainzBlockedTill
	}
}

func shouldRetryMusicBrainzRequest(err error) bool {
	if err == nil {
		return false
	}

	statusErr, ok := err.(*musicBrainzStatusError)
	if !ok {
		return true
	}

	return statusErr.StatusCode == http.StatusServiceUnavailable || statusErr.StatusCode >= http.StatusInternalServerError
}

// mbTag mirrors the anonymous tag shape used in the recording response, so
// release-group tags can stand in for recording tags directly.
type mbTag = struct {
	Count int    `json:"count"`
	Name  string `json:"name"`
}

var releaseGroupTagCache sync.Map // release-group id -> []mbTag
var artistGenreCache sync.Map     // artist mbid -> []mbTag

// recordingMatchesArtist reports whether a search hit is actually by the
// artist we asked about. An "isrc:" query is a search, not an exact lookup:
// a mis-registered or recycled ISRC can float someone else's recording to
// the top, and taking it blindly writes that stranger's genre onto this file.
// An empty expectation matches anything — no artist to check against is not
// grounds for rejecting every candidate.
func recordingMatchesArtist(rec mbRecording, artist string) bool {
	want := map[string]bool{}
	for _, a := range strings.Split(artist, ";") {
		if n := normalizeMatch(a); n != "" {
			want[n] = true
		}
	}
	if len(want) == 0 {
		return true
	}
	for _, credit := range rec.ArtistCredit {
		if want[normalizeMatch(credit.Artist.Name)] {
			return true
		}
	}
	return false
}

// primaryArtistID is the MBID of the first credited artist. First credit =
// primary artist, the same rule the library uses for multi-artist fields, so
// a guest never decides the record's genre.
func primaryArtistID(rec mbRecording) string {
	if len(rec.ArtistCredit) == 0 {
		return ""
	}
	return strings.TrimSpace(rec.ArtistCredit[0].Artist.ID)
}

// artistGenres is the last resort for a track whose release group and
// recording both carry no curated genre. MusicBrainz tags artists far more
// completely than it tags individual release groups — early records, live
// albums and B-side collections usually have none of their own — so without
// this a third of a well-known artist's catalogue lands with no genre at all.
// Still curated genres, never the free tag cloud, so the chart bookkeeping
// ("1-4 Wochen", "Offizielle Charts") that this vocabulary excludes cannot
// come back in through the fallback.
func artistGenres(client *http.Client, artistID string) []mbTag {
	artistID = strings.TrimSpace(artistID)
	if artistID == "" {
		return nil
	}
	if cached, ok := artistGenreCache.Load(artistID); ok {
		return cached.([]mbTag)
	}
	tags, ok := fetchMusicBrainzGenres(client,
		fmt.Sprintf("%s/artist/%s?fmt=json&inc=genres", musicBrainzAPIBase, url.PathEscape(artistID)))
	// Only a real answer is worth remembering. Caching a failed request as
	// "this artist has no genres" would blank that artist for the rest of
	// the run off one transient 503.
	if ok {
		artistGenreCache.Store(artistID, tags)
	}
	return tags
}

// formatGenreTags renders MusicBrainz genres into the tag value: title case,
// most-used first, capped at five so a heavily tagged record does not fill
// the field. Shared so a repaired file is worded exactly like a fresh
// download's — otherwise the same genre reads as two different ones in the
// library's facet list.
func formatGenreTags(tags []mbTag, useSingleGenre bool) string {
	caser := cases.Title(language.English)
	if useSingleGenre {
		maxCount := -1
		var bestTag string
		for _, tag := range tags {
			if tag.Count > maxCount {
				maxCount = tag.Count
				bestTag = tag.Name
			}
		}
		if bestTag == "" {
			return ""
		}
		return caser.String(bestTag)
	}
	genres := make([]string, 0, len(tags))
	for _, tag := range tags {
		genres = append(genres, caser.String(tag.Name))
	}
	if len(genres) == 0 {
		return ""
	}
	if len(genres) > 5 {
		genres = genres[:5]
	}
	return strings.Join(genres, GetSeparator())
}

var artistIDByNameCache sync.Map // folded artist name -> mbid ("" when unknown)

// ArtistGenresByName resolves an artist by name and returns their curated
// genres. The recording path needs an ISRC, and a track that was imported
// rather than downloaded usually has none — for those the artist is the only
// handle there is, and an artist's curated genres beat a streaming service's
// localised shelf label ("Musica alternativa e indie").
//
// The name must match what MusicBrainz came back with. A search always
// returns its best guess, and accepting that unchecked is how one artist
// ends up wearing another's genres.
func ArtistGenresByName(name string, useSingleGenre bool) string {
	client := &http.Client{Timeout: musicBrainzRequestTimeout}
	return formatGenreTags(artistGenresByName(client, name), useSingleGenre)
}

func artistGenresByName(client *http.Client, name string) []mbTag {
	// First credit is the primary artist, the rule the library uses
	// everywhere else.
	if i := strings.Index(name, ";"); i >= 0 {
		name = name[:i]
	}
	folded := normalizeMatch(name)
	if folded == "" {
		return nil
	}
	if cached, ok := artistIDByNameCache.Load(folded); ok {
		return artistGenres(client, cached.(string))
	}

	id, ok := searchArtistID(client, name, folded)
	if !ok {
		// The search never answered. Leaving it uncached lets the next
		// track by this artist try again instead of inheriting the failure.
		return nil
	}
	artistIDByNameCache.Store(folded, id)
	if id == "" {
		return nil
	}
	return artistGenres(client, id)
}

// searchArtistID resolves a name to an MBID. The bool reports whether the
// search answered at all; an empty id with ok=true means MusicBrainz
// answered and nothing matched the name exactly.
func searchArtistID(client *http.Client, name, folded string) (string, bool) {
	reqURL := fmt.Sprintf("%s/artist?query=%s&fmt=json&limit=5", musicBrainzAPIBase,
		url.QueryEscape(`artist:"`+strings.ReplaceAll(name, `"`, "")+`"`))
	for attempt := 0; attempt < musicBrainzRequestRetries; attempt++ {
		req, err := http.NewRequest(http.MethodGet, reqURL, nil)
		if err != nil {
			return "", false
		}
		req.Header.Set("User-Agent", fmt.Sprintf("Kazoo Music Manager/%s ( https://github.com/loliver1823 )", AppVersion))
		req.Header.Set("Accept", "application/json")

		waitForMusicBrainzRequestSlot()
		resp, doErr := client.Do(req)
		if doErr != nil {
			time.Sleep(musicBrainzRequestRetryWait)
			continue
		}
		if resp.StatusCode != http.StatusOK {
			if resp.StatusCode == http.StatusServiceUnavailable {
				noteMusicBrainzThrottle()
			}
			resp.Body.Close()
			time.Sleep(musicBrainzRequestRetryWait)
			continue
		}
		var parsed struct {
			Artists []struct {
				ID   string `json:"id"`
				Name string `json:"name"`
			} `json:"artists"`
		}
		decodeErr := json.NewDecoder(io.LimitReader(resp.Body, 256*1024)).Decode(&parsed)
		resp.Body.Close()
		if decodeErr != nil {
			return "", false
		}
		for _, a := range parsed.Artists {
			if normalizeMatch(a.Name) == folded {
				return a.ID, true
			}
		}
		return "", true
	}
	return "", false
}

// fetchMusicBrainzGenres reads the "genres" list off any MusicBrainz entity,
// highest count first. The bool separates "this entity has no genres" from
// "the request did not work" — they are not the same, and callers that cache
// must not remember a failure as an answer.
func fetchMusicBrainzGenres(client *http.Client, reqURL string) ([]mbTag, bool) {
	for attempt := 0; attempt < musicBrainzRequestRetries; attempt++ {
		req, err := http.NewRequest(http.MethodGet, reqURL, nil)
		if err != nil {
			return nil, false
		}
		req.Header.Set("User-Agent", fmt.Sprintf("Kazoo Music Manager/%s ( https://github.com/loliver1823 )", AppVersion))
		req.Header.Set("Accept", "application/json")

		waitForMusicBrainzRequestSlot()
		resp, err := client.Do(req)
		if err != nil {
			time.Sleep(musicBrainzRequestRetryWait)
			continue
		}
		if resp.StatusCode != http.StatusOK {
			if resp.StatusCode == http.StatusServiceUnavailable {
				noteMusicBrainzThrottle()
			}
			resp.Body.Close()
			time.Sleep(musicBrainzRequestRetryWait)
			continue
		}
		var parsed struct {
			Tags []mbTag `json:"genres"`
		}
		decodeErr := json.NewDecoder(io.LimitReader(resp.Body, 256*1024)).Decode(&parsed)
		resp.Body.Close()
		if decodeErr != nil {
			return nil, false
		}
		sort.SliceStable(parsed.Tags, func(i, j int) bool { return parsed.Tags[i].Count > parsed.Tags[j].Count })
		return parsed.Tags, true
	}
	return nil, false
}

// matchingReleaseGroupID finds the release group for the album actually being
// downloaded. Without this the first listed release wins, which for a widely
// compiled track is some unrelated chart compilation whose tags have nothing
// to do with the record. Returns "" when nothing matches, so an uncertain
// guess never supplies a genre.
func matchingReleaseGroupID(releases []mbRelease, album string) string {
	want := normalizeMatch(album)
	if want == "" {
		return ""
	}
	for _, rel := range releases {
		if normalizeMatch(rel.ReleaseGroup.Title) == want || normalizeMatch(rel.Title) == want {
			return rel.ReleaseGroup.ID
		}
	}
	// Same record with an edition suffix ("… (Deluxe)") still counts.
	for _, rel := range releases {
		if t := normalizeMatch(rel.ReleaseGroup.Title); t != "" &&
			(strings.HasPrefix(t, want) || strings.HasPrefix(want, t)) {
			return rel.ReleaseGroup.ID
		}
	}
	return ""
}

// releaseGroupTags fetches an album's tags once and reuses them for every
// track on it, which is what keeps a downloaded album's genre uniform.
// Best-effort: no tags simply means the recording's own tags are used.
func releaseGroupTags(client *http.Client, releaseGroupID string) []mbTag {
	if cached, ok := releaseGroupTagCache.Load(releaseGroupID); ok {
		return cached.([]mbTag)
	}
	// "genres", not "tags": MusicBrainz curates genres against a controlled
	// vocabulary, while tags are free folksonomy and carry things like
	// "1-4 Wochen", "Offizielle Charts" and "English" — chart bookkeeping
	// that is not a genre and should never reach a file.
	tags, ok := fetchMusicBrainzGenres(client,
		fmt.Sprintf("%s/release-group/%s?fmt=json&inc=genres", musicBrainzAPIBase, url.PathEscape(releaseGroupID)))
	if ok {
		releaseGroupTagCache.Store(releaseGroupID, tags)
	}
	return tags
}

func queryMusicBrainzRecordings(client *http.Client, query string) (*MusicBrainzRecordingResponse, error) {
	reqURL := fmt.Sprintf("%s/recording?query=%s&fmt=json&inc=releases+artist-credits+tags+genres+media+release-groups+labels", musicBrainzAPIBase, url.QueryEscape(query))

	req, err := http.NewRequest(http.MethodGet, reqURL, nil)
	if err != nil {
		return nil, err
	}

	req.Header.Set("User-Agent", fmt.Sprintf("Kazoo Music Manager/%s ( https://github.com/loliver1823 )", AppVersion))
	req.Header.Set("Accept", "application/json")

	var lastErr error
	for attempt := 0; attempt < musicBrainzRequestRetries; attempt++ {
		waitForMusicBrainzRequestSlot()

		resp, err := client.Do(req)
		if err == nil && resp != nil && resp.StatusCode == http.StatusOK {
			defer resp.Body.Close()

			var mbResp MusicBrainzRecordingResponse
			if decodeErr := json.NewDecoder(resp.Body).Decode(&mbResp); decodeErr != nil {
				return nil, decodeErr
			}

			return &mbResp, nil
		}

		if err != nil {
			lastErr = err
		} else if resp == nil {
			lastErr = fmt.Errorf("empty response from MusicBrainz")
		} else {
			if resp.StatusCode == http.StatusServiceUnavailable {
				noteMusicBrainzThrottle()
			}
			lastErr = &musicBrainzStatusError{StatusCode: resp.StatusCode}
			resp.Body.Close()
		}

		if attempt < musicBrainzRequestRetries-1 && shouldRetryMusicBrainzRequest(lastErr) {
			time.Sleep(musicBrainzRequestRetryWait)
			continue
		}

		break
	}

	if lastErr == nil {
		lastErr = fmt.Errorf("empty response from MusicBrainz")
	}

	return nil, lastErr
}

func FetchMusicBrainzMetadata(isrc, title, artist, album string, useSingleGenre bool, embedGenre bool) (Metadata, error) {
	var meta Metadata
	var resultErr error

	if !embedGenre {
		return meta, nil
	}

	if isrc == "" {
		resultErr = fmt.Errorf("no ISRC provided")
		return meta, resultErr
	}

	cacheKey := musicBrainzCacheKey(isrc, useSingleGenre)
	if cached, ok := musicBrainzCache.Load(cacheKey); ok {
		return cached.(Metadata), nil
	}
	if at, ok := musicBrainzNoGenre.Load(cacheKey); ok && time.Since(at.(time.Time)) < musicBrainzNoGenreWindow {
		return meta, errNoMusicBrainzGenre
	}

	if ShouldSkipMusicBrainzMetadataFetch() {
		resultErr = fmt.Errorf("skipping MusicBrainz lookup because the latest status check reported offline")
		return meta, resultErr
	}

	musicBrainzInflightMu.Lock()
	if call, ok := musicBrainzInflight[cacheKey]; ok {
		musicBrainzInflightMu.Unlock()
		<-call.done
		return call.result, call.err
	}

	call := &musicBrainzInflightCall{done: make(chan struct{})}
	musicBrainzInflight[cacheKey] = call
	musicBrainzInflightMu.Unlock()

	defer func() {
		call.result = meta
		call.err = resultErr

		musicBrainzInflightMu.Lock()
		delete(musicBrainzInflight, cacheKey)
		close(call.done)
		musicBrainzInflightMu.Unlock()
	}()

	client := &http.Client{
		Timeout: musicBrainzRequestTimeout,
	}

	query := fmt.Sprintf("isrc:%s", isrc)
	mbResp, err := queryMusicBrainzRecordings(client, query)
	if err != nil {
		resultErr = err
		return meta, resultErr
	}

	if len(mbResp.Recordings) == 0 {
		resultErr = fmt.Errorf("no recordings found for ISRC: %s", isrc)
		return meta, resultErr
	}

	// Recordings[0] is the best-scoring search hit, not a guaranteed match.
	// Prefer the first hit actually credited to this artist and only fall
	// back to the top hit when none is.
	recording := mbResp.Recordings[0]
	for _, candidate := range mbResp.Recordings {
		if recordingMatchesArtist(candidate, artist) {
			recording = candidate
			break
		}
	}

	// Per-recording tags are sparse and disagree across an album — one track
	// comes back "rock" while its neighbours say "alternative rock", and some
	// recordings carry none at all. The release group is tagged far more
	// consistently, so it decides the genre and the recording is the
	// fallback. Cached per release group: one lookup per album, not per track.
	// Curated genres only, never free tags: the tag cloud carries chart
	// bookkeeping ("1-4 Wochen", "Offizielle Charts", "English") that is not
	// a genre. Album level first for consistency, then the recording's own.
	// Pick the release that is actually the album being downloaded. A popular
	// recording appears on dozens of releases and Releases[0] is arbitrary —
	// it resolved to a German chart compilation here, whose tags ("1-4
	// Wochen", "Offizielle Charts") then became the track's "genre".
	// Artist level last: most back-catalogue and live records carry no genre
	// of their own, and an artist's curated genres beat leaving the file bare.
	var tags []mbTag
	if rg := matchingReleaseGroupID(recording.Releases, album); rg != "" {
		tags = releaseGroupTags(client, rg)
	}
	if len(tags) == 0 {
		tags = recording.Genres
	}
	if len(tags) == 0 {
		tags = artistGenres(client, primaryArtistID(recording))
	}

	meta.Genre = formatGenreTags(tags, useSingleGenre)

	if meta.Genre == "" {
		musicBrainzNoGenre.Store(cacheKey, time.Now())
		resultErr = errNoMusicBrainzGenre
		return meta, resultErr
	}

	musicBrainzCache.Store(cacheKey, meta)

	return meta, nil
}
