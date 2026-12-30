package backend

// Finding a song in Tidal's own catalogue (developer.tidal.com).
//
// The link sites miss songs Tidal does have, mostly because the label sent
// Tidal other recording codes than Spotify, and some refuse a home server.
// This needs the owner's own developer key in tidal-api-credentials.json;
// without that file nothing here runs. It only finds songs.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const tidalKeyFile = "tidal-api-credentials.json"

var (
	// ErrNoTidalKey: this computer has no developer key.
	ErrNoTidalKey = errors.New("no Tidal developer key")
	// ErrNotOnTidal: Tidal was asked and does not have the song.
	ErrNotOnTidal = errors.New("not on Tidal")

	tidalAuthURL    = "https://auth.tidal.com/v1/oauth2/token"
	tidalCatalogURL = "https://openapi.tidal.com/v2"

	tidalTokenMu    sync.Mutex
	tidalToken      string
	tidalTokenKey   string // client ID the token belongs to
	tidalTokenUntil time.Time
)

type tidalKey struct {
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret"`
	// Country is the catalogue to search ("AU"); empty lets Tidal choose.
	Country string `json:"country,omitempty"`
}

func loadTidalKey() (tidalKey, error) {
	var key tidalKey
	dir, err := GetAppDir()
	if err != nil {
		return key, err
	}
	data, err := os.ReadFile(filepath.Join(dir, tidalKeyFile))
	if errors.Is(err, os.ErrNotExist) {
		return key, ErrNoTidalKey
	}
	if err != nil {
		return key, err
	}
	if err := json.Unmarshal(data, &key); err != nil {
		return key, fmt.Errorf("%s is not readable: %w", tidalKeyFile, err)
	}
	if key.ClientID == "" || key.ClientSecret == "" {
		return key, ErrNoTidalKey
	}
	return key, nil
}

func tidalAccessToken(client *http.Client, key tidalKey) (string, error) {
	tidalTokenMu.Lock()
	defer tidalTokenMu.Unlock()
	if tidalToken != "" && tidalTokenKey == key.ClientID && time.Now().Before(tidalTokenUntil) {
		return tidalToken, nil
	}
	req, err := http.NewRequest(http.MethodPost, tidalAuthURL, strings.NewReader("grant_type=client_credentials"))
	if err != nil {
		return "", err
	}
	req.SetBasicAuth(key.ClientID, key.ClientSecret)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	var answer struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := tidalJSON(client, req, &answer); err != nil {
		return "", fmt.Errorf("Tidal sign-in: %w", err)
	}
	if answer.AccessToken == "" {
		return "", errors.New("Tidal sign-in: no token in the answer")
	}
	tidalToken, tidalTokenKey = answer.AccessToken, key.ClientID
	tidalTokenUntil = time.Now().Add(time.Duration(answer.ExpiresIn)*time.Second - time.Minute)
	return tidalToken, nil
}

type tidalStatusError int

func (e tidalStatusError) Error() string { return fmt.Sprintf("Tidal returned status %d", int(e)) }

func tidalJSON(client *http.Client, req *http.Request, into any) error {
	req.Header.Set("User-Agent", "Kazoo")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return tidalStatusError(resp.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(into)
}

type tidalRef struct {
	ID   string `json:"id"`
	Type string `json:"type"`
}

type tidalRefs struct {
	Data []tidalRef `json:"data"`
}

type tidalResource struct {
	tidalRef
	Attributes struct {
		Title        string   `json:"title"`
		Version      string   `json:"version"`
		Name         string   `json:"name"`
		ISRC         string   `json:"isrc"`
		Duration     string   `json:"duration"`
		Explicit     bool     `json:"explicit"`
		Availability []string `json:"availability"`
	} `json:"attributes"`
	Relationships struct {
		Artists tidalRefs `json:"artists"`
		Albums  tidalRefs `json:"albums"`
		Tracks  tidalRefs `json:"tracks"`
	} `json:"relationships"`
}

type tidalDocument struct {
	Data     []tidalResource `json:"data"`
	Included []tidalResource `json:"included"`
}

var reISODuration = regexp.MustCompile(`^PT(?:(\d+)H)?(?:(\d+)M)?(?:(\d+)(?:\.\d+)?S)?$`)

func isoDurationSeconds(s string) int {
	m := reISODuration.FindStringSubmatch(s)
	if m == nil {
		return 0
	}
	h, _ := strconv.Atoi(m[1])
	mins, _ := strconv.Atoi(m[2])
	secs, _ := strconv.Atoi(m[3])
	return h*3600 + mins*60 + secs
}

// tracks returns the document's songs in the form the Qobuz matching rules
// (qobuz_match.go) work on. Those rules hold for any catalogue.
func (d *tidalDocument) tracks() []QobuzTrack {
	known := map[tidalRef]*tidalResource{}
	for i := range d.Included {
		known[d.Included[i].tidalRef] = &d.Included[i]
	}
	var found []*tidalResource
	for i := range d.Data {
		if d.Data[i].Type == "tracks" {
			found = append(found, &d.Data[i])
		}
		for _, ref := range d.Data[i].Relationships.Tracks.Data {
			if t := known[ref]; t != nil {
				found = append(found, t)
			}
		}
	}
	var out []QobuzTrack
	for _, t := range found {
		id, err := strconv.ParseInt(t.ID, 10, 64)
		if err != nil {
			continue
		}
		track := QobuzTrack{ID: id, Title: t.Attributes.Title, Version: t.Attributes.Version, ISRC: t.Attributes.ISRC,
			Duration: isoDurationSeconds(t.Attributes.Duration), ParentalWarning: t.Attributes.Explicit}
		var names []string
		for _, ref := range t.Relationships.Artists.Data {
			if a := known[ref]; a != nil {
				names = append(names, a.Attributes.Name)
			}
		}
		track.Performer.Name = strings.Join(names, ", ")
		for _, ref := range t.Relationships.Albums.Data {
			if a := known[ref]; a != nil {
				track.Album.Title = a.Attributes.Title
				break
			}
		}
		out = append(out, track)
	}
	return out
}

func tidalCatalogTracks(client *http.Client, key tidalKey, path string, query url.Values) ([]QobuzTrack, error) {
	token, err := tidalAccessToken(client, key)
	if err != nil {
		return nil, err
	}
	if key.Country != "" {
		query.Set("countryCode", key.Country)
	}
	req, err := http.NewRequest(http.MethodGet, tidalCatalogURL+path+"?"+query.Encode(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.api+json")
	var doc tidalDocument
	if err := tidalJSON(client, req, &doc); err != nil {
		if errors.Is(err, tidalStatusError(http.StatusUnauthorized)) {
			tidalTokenMu.Lock()
			tidalToken = ""
			tidalTokenMu.Unlock()
		}
		return nil, err
	}
	return doc.tracks(), nil
}

// FindTidalTrackURL looks the song up in Tidal's catalogue: by recording code
// first, then by name, where title, artist, version and length must all agree.
// An explicit copy goes before a clean one.
func FindTidalTrackURL(ctx context.Context, isrc, title, artist, album string, durationSec int) (string, error) {
	key, err := loadTidalKey()
	if err != nil {
		return "", err
	}
	client := NewContextHTTPClient(ctx, 20*time.Second)
	var track *QobuzTrack
	if isrc = normalizeISRC(isrc); isrc != "" {
		items, err := tidalCatalogTracks(client, key, "/tracks", url.Values{"filter[isrc]": {isrc}, "include": {"artists,albums"}})
		if err != nil {
			return "", err
		}
		track = pickQobuzISRCMatch(items, isrc, title, artist, album)
	}
	if track == nil || !track.ParentalWarning {
		items, err := tidalCatalogTracks(client, key, "/searchResults", url.Values{
			"filter[query]": {title + " " + strings.SplitN(artist, ";", 2)[0]},
			"include":       {"tracks,tracks.artists,tracks.albums"},
		})
		switch {
		case err != nil && track == nil:
			return "", err
		case err != nil:
			Dbgf("Tidal search failed: %v\n", err)
		case track != nil:
			if twin := pickUncensoredTwin(*track, items); twin != nil {
				track = twin
			}
		default:
			track = pickQobuzTextMatch(items, title, artist, album, durationSec)
			if track != nil {
				if twin := pickUncensoredTwin(*track, items); twin != nil {
					track = twin
				}
			}
		}
	}
	if track == nil {
		return "", ErrNotOnTidal
	}
	Dbgf("Found in Tidal's catalogue: %d\n", track.ID)
	return fmt.Sprintf("https://tidal.com/track/%d", track.ID), nil
}
