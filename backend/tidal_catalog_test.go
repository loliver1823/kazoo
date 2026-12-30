package backend

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

type fakeTidalSong struct {
	id, title, artist, album, isrc, length string
	explicit                               bool
}

func fakeTidalDocument(search bool, songs []fakeTidalSong) string {
	list, refs, included := "", "", ""
	add := func(to *string, s string) {
		if *to != "" {
			*to += ","
		}
		*to += s
	}
	for _, s := range songs {
		add(&list, fmt.Sprintf(`{"id":%q,"type":"tracks","attributes":{"title":%q,"isrc":%q,"duration":%q,"explicit":%v},"relationships":{"artists":{"data":[{"id":"a%s","type":"artists"}]},"albums":{"data":[{"id":"b%s","type":"albums"}]}}}`, s.id, s.title, s.isrc, s.length, s.explicit, s.id, s.id))
		add(&refs, fmt.Sprintf(`{"id":%q,"type":"tracks"}`, s.id))
		add(&included, fmt.Sprintf(`{"id":"a%s","type":"artists","attributes":{"name":%q}},{"id":"b%s","type":"albums","attributes":{"title":%q}}`, s.id, s.artist, s.id, s.album))
	}
	if !search {
		return `{"data":[` + list + `],"included":[` + included + `]}`
	}
	for _, part := range []*string{&list, &included} {
		if *part != "" {
			*part += ","
		}
	}
	return `{"data":[{"id":"x","type":"searchResults","relationships":{"tracks":{"data":[` + refs + `]}}}],"included":[` + list + included + `{"id":"z","type":"albums"}]}`
}

func TestFindTidalTrack(t *testing.T) {
	home := t.TempDir()
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOME", home)
	dir, err := EnsureAppDir()
	if err != nil {
		t.Fatal(err)
	}
	find := func(isrc, title, artist, album string, sec int) (string, error) {
		return FindTidalTrackURL(context.Background(), isrc, title, artist, album, sec)
	}
	if _, err := find("X", "Song", "Band", "Album", 1); !errors.Is(err, ErrNoTidalKey) {
		t.Fatalf("without a key: %v", err)
	}

	var byCode, byName []fakeTidalSong
	signIns, status := 0, 200
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			signIns++
			fmt.Fprint(w, `{"access_token":"T","expires_in":14400}`)
			return
		}
		if r.Header.Get("Authorization") != "Bearer T" || r.URL.Query().Get("countryCode") != "AU" {
			t.Errorf("bad request: %s", r.URL)
		}
		w.WriteHeader(status)
		if r.URL.Path == "/tracks" {
			fmt.Fprint(w, fakeTidalDocument(false, byCode))
		} else {
			fmt.Fprint(w, fakeTidalDocument(true, byName))
		}
	}))
	defer srv.Close()
	auth, api := tidalAuthURL, tidalCatalogURL
	tidalAuthURL, tidalCatalogURL = srv.URL+"/token", srv.URL
	t.Cleanup(func() { tidalAuthURL, tidalCatalogURL, tidalToken = auth, api, "" })
	if err := os.WriteFile(filepath.Join(dir, tidalKeyFile), []byte(`{"client_id":"i","client_secret":"s","country":"AU"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	suckers := fakeTidalSong{"181607863", "Can You Count, Suckers?", "Me vs Hero", "Days That Shape Our Lives", "TCAFN2112182", "PT3M42S", true}
	other := suckers
	other.id, other.artist = "1", "Somebody Else"
	live := suckers
	live.id, live.title = "2", "Can You Count, Suckers? (Live)"
	long := suckers
	long.id, long.length = "3", "PT5M2S"

	// Another recording code than Spotify's: found by name.
	byName = []fakeTidalSong{other, live, long, suckers}
	if got, err := find("GB2B21100001", "Can You Count Suckers", "Me Vs Hero", "Days That Shape Our Lives", 222); err != nil || got != "https://tidal.com/track/181607863" {
		t.Fatalf("by name: %q, %v", got, err)
	}
	// Only look-alikes: better nothing than the wrong song.
	byName = []fakeTidalSong{other, live, long}
	if got, err := find("GB2B21100001", "Can You Count Suckers", "Me Vs Hero", "Days That Shape Our Lives", 222); !errors.Is(err, ErrNotOnTidal) {
		t.Fatalf("look-alikes: %q, %v", got, err)
	}
	// The code belongs to the clean edit; the explicit copy is taken.
	clean := fakeTidalSong{"10", "Song", "Band", "Album", "USAAA0000001", "PT3M0S", false}
	dirty := fakeTidalSong{"11", "Song", "Band", "Album", "USAAA0000002", "PT3M0S", true}
	byCode, byName = []fakeTidalSong{clean}, []fakeTidalSong{clean, dirty}
	if got, err := find("USAAA0000001", "Song", "Band", "Album", 180); err != nil || got != "https://tidal.com/track/11" {
		t.Fatalf("explicit copy: %q, %v", got, err)
	}
	if signIns != 1 {
		t.Fatalf("signed in %d times", signIns)
	}
	// An outage is not "not on Tidal".
	status = 503
	if _, err := find("USAAA0000001", "Song", "Band", "Album", 180); err == nil || errors.Is(err, ErrNotOnTidal) {
		t.Fatalf("outage: %v", err)
	}
}

func TestFailedSongsAreTriedAgain(t *testing.T) {
	resetVerificationState(t)
	f := newFakeZarz(t)
	f.bootstrapSession = true
	useFakeZarz(t, f)
	resetQueue(t, DownloadItem{ID: "x", SpotifyID: "sp", Status: StatusQueued}, DownloadItem{ID: "old", SpotifyID: "sp2", Status: StatusFailed})
	row := func() DownloadItem { return GetDownloadQueue().Queue[0] }

	FailDownloadItem("x", "not found")
	at := time.Unix(row().RetryAt, 0)
	if d := time.Until(at); d < 59*time.Minute || d > 61*time.Minute {
		t.Fatalf("first retry in %v", d)
	}
	// Nobody is asked to do a check for a retry.
	if n := RetryFailedDownloads(at.Add(time.Minute)); n != 0 {
		t.Fatal("tried again without a session")
	}
	if _, err := zarzSession.ensure(); err != nil {
		t.Fatal(err)
	}
	if n := RetryFailedDownloads(at.Add(-time.Minute)); n != 0 {
		t.Fatal("tried again too early")
	}
	for i := range failedRetryWaits {
		at = time.Unix(row().RetryAt, 0)
		if n := RetryFailedDownloads(at); n != 1 || row().Status != StatusQueued || row().Retries != i+1 {
			t.Fatalf("retry %d: %d, %+v", i+1, n, row())
		}
		FailDownloadItem("x", "not found")
	}
	if row().RetryAt != 0 || row().Status != StatusFailed {
		t.Fatalf("still trying: %+v", row())
	}
	if err := RequeueDownloadItems([]string{"x"}); err != nil || row().Retries != 0 {
		t.Fatalf("Retry button: %v, %+v", err, row())
	}
}
