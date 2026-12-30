package backend

import (
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type linkSites func(*http.Request) (int, string)

func (f linkSites) RoundTrip(r *http.Request) (*http.Response, error) {
	status, body := f(r)
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}, Request: r}, nil
}

// song.link knows only the Amazon link and Songstats refuses this computer:
// the message must say so, and a saved link must be used.
func TestSavedLinkIsUsedWhenTheSitesHaveNone(t *testing.T) {
	home := t.TempDir()
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOME", home)
	CloseISRCCacheDB()
	t.Cleanup(CloseISRCCacheDB)
	const track = "7IqtFIDGlD3b2zDrQMwp7j"
	if _, err := EnsureAppDir(); err != nil {
		t.Fatal(err)
	}
	if err := PutCachedISRC(track, "GB2B21100001"); err != nil {
		t.Fatal(err)
	}
	client := NewSongLinkClient()
	client.client.Transport = linkSites(func(r *http.Request) (int, string) {
		switch r.URL.Host {
		case "song.link":
			return 200, `<script id="__NEXT_DATA__" type="application/json">{"props":{"pageProps":{"pageData":{"sections":[{"links":[{"platform":"amazonMusic","url":"https://music.amazon.com/albums/B0073Y82EC?trackAsin=B0073Y82L0"}]}]}}}}</script>`
		case "songstats.com":
			return 403, "blocked"
		}
		return 404, ""
	})

	urls, err := client.GetAllURLsFromSpotify(track, "")
	if err != nil || urls.TidalURL != "" || urls.AmazonURL == "" {
		t.Fatalf("urls = %+v, err = %v", urls, err)
	}
	if !strings.Contains(urls.Problems, "Songstats returned status 403") {
		t.Fatalf("problems = %q", urls.Problems)
	}

	const link = "https://tidal.com/track/181607863"
	saved := `{"` + track + `":{"tidal_url":"` + link + `"}}`
	if err := os.WriteFile(filepath.Join(home, ".spindle", savedLinksFile), []byte(saved), 0o600); err != nil {
		t.Fatal(err)
	}
	urls, err = client.GetAllURLsFromSpotify(track, "")
	if err != nil || urls.TidalURL != link || urls.AmazonURL == "" {
		t.Fatalf("urls = %+v, err = %v", urls, err)
	}
}
