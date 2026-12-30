package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"kazoo/backend"
)

// The frontend files a playlist's covers, lyrics and M3U; the queue runner
// files its audio. Both read this one table, so the rule cannot drift.
func TestPlaylistFolderRuleMatchesFrontend(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("frontend", "src", "lib", "__tests__", "playlist-folder-cases.json"))
	if err != nil {
		t.Fatal(err)
	}
	var cases struct {
		FolderName []struct {
			Name, Owner  string
			IncludeOwner bool
			Want         string
		}
		OwnFolder []struct {
			CreatePlaylistFolder bool
			FolderTemplate       string
			Playlist             string
			Want                 bool
		}
	}
	if err := json.Unmarshal(data, &cases); err != nil {
		t.Fatal(err)
	}
	if len(cases.FolderName) == 0 || len(cases.OwnFolder) == 0 {
		t.Fatal("shared case table is empty")
	}
	for _, c := range cases.FolderName {
		if got := playlistFolderName(c.Name, c.Owner, c.IncludeOwner); got != c.Want {
			t.Errorf("playlistFolderName(%q, %q, %v) = %q, want %q", c.Name, c.Owner, c.IncludeOwner, got, c.Want)
		}
	}
	for _, c := range cases.OwnFolder {
		if got := playlistGetsOwnFolder(c.CreatePlaylistFolder, c.FolderTemplate, c.Playlist); got != c.Want {
			t.Errorf("playlistGetsOwnFolder(%v, %q, %q) = %v, want %v", c.CreatePlaylistFolder, c.FolderTemplate, c.Playlist, got, c.Want)
		}
	}
}

func TestResolveItemOutputDirPlaylistPrecedence(t *testing.T) {
	root := filepath.Join("C:", "Music")
	playlistItem := func(applyFolder bool) backend.DownloadItem {
		return backend.DownloadItem{
			TrackName: "Song", AlbumName: "Album", AlbumArtist: "Band", ReleaseDate: "2020-05-01",
			TrackNo: 3, Position: 7, ApplyFolder: applyFolder,
			PlaylistName: "Road Trip", PlaylistOwner: "alice",
		}
	}
	cases := []struct {
		name        string
		tpl         string
		create      bool
		withOwner   bool
		item        backend.DownloadItem
		want        string
		wantTrackNo int
	}{
		{"single track, no template", "", true, false, playlistItem(false), filepath.Join(root, "Road Trip"), 7},
		{"bulk batch, no template", "", true, false, playlistItem(true), filepath.Join(root, "Road Trip"), 7},
		{"owner in folder name", "", true, true, playlistItem(true), filepath.Join(root, "Road Trip, alice"), 7},
		{"template places the playlist itself", "Playlists/{playlist}", true, false, playlistItem(true), filepath.Join(root, "Playlists", "Road Trip"), 3},
		{"template playlist token carries owner", "{playlist}/{artist}", true, true, playlistItem(true), filepath.Join(root, "Road Trip, alice", "Band"), 3},
		{"organizing template wins", "{album_artist}/[{year}] {album}", true, false, playlistItem(true), filepath.Join(root, "Band", "[2020] Album"), 3},
		{"non-organizing template nests in playlist", "[{year}]", true, false, playlistItem(true), filepath.Join(root, "Road Trip", "[2020]"), 3},
		{"playlist folder setting off", "", false, true, playlistItem(true), root, 7},
		{"album download unaffected", "", true, true, backend.DownloadItem{TrackName: "Song", AlbumName: "Album", ApplyFolder: true, Position: 2}, root, 2},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rs := runnerSettings{downloadPath: root, folderTemplate: c.tpl, createPlaylistFolder: c.create, playlistOwnerFolderName: c.withOwner}
			item := c.item
			got, track := resolveItemOutputDir(rs, &item, "Band", "Band")
			if got != c.want {
				t.Errorf("outputDir = %q, want %q", got, c.want)
			}
			if track != c.wantTrackNo {
				t.Errorf("track for template = %d, want %d", track, c.wantTrackNo)
			}
		})
	}
}

// captureSource records the request DownloadTrack hands to the source and
// stops there, so nothing is downloaded.
func captureSource(got *DownloadRequest) sourceDownloadFunc {
	return func(_ context.Context, req *DownloadRequest, _, _ string, _ <-chan string) (string, string, string, error) {
		*got = *req
		return "", "", "", errors.New("captured")
	}
}

func runClaimed(t *testing.T, a *App) {
	t.Helper()
	item, ctx, end, ok := backend.ClaimNextQueued()
	if !ok {
		t.Fatal("nothing queued")
	}
	a.processQueueItem(ctx, item)
	end()
}

// The playlist context reaches the download: the audio lands in the same
// folder the playlist's covers and lyrics use, the {playlist} and
// {creator} filename tokens are filled, and DownloadTrack adds no second
// playlist folder of its own.
func TestRunnerFilesPlaylistAudioWithItsContext(t *testing.T) {
	cases := []struct {
		filenameTpl, wantFile string
	}{
		{"{playlist} - {title}", "Road Trip, alice - Song.flac"},
		{"{creator} - {title}", "alice - Song.flac"},
	}
	for _, c := range cases {
		t.Run(c.filenameTpl, func(t *testing.T) {
			a, music := downloadHarness(t, map[string]any{
				"folderTemplate":          "",
				"filenameTemplate":        c.filenameTpl,
				"createPlaylistFolder":    true,
				"playlistOwnerFolderName": true,
			})
			var got DownloadRequest
			a.sourceDownloader = captureSource(&got)
			backend.AddToQueueEx(backend.DownloadItem{
				ID: "pl", TrackName: "Song", ArtistName: "Artist", Service: "qobuz", ISRC: "qobuz_7",
				PlaylistName: "Road Trip", PlaylistOwner: "alice",
			})
			runClaimed(t, a)

			wantDir := filepath.Join(music, "Road Trip, alice")
			if got.OutputDir != wantDir {
				t.Fatalf("OutputDir = %q, want %q", got.OutputDir, wantDir)
			}
			if got.PlaylistName != "Road Trip, alice" || got.PlaylistOwner != "alice" {
				t.Fatalf("playlist context = %q / %q", got.PlaylistName, got.PlaylistOwner)
			}
			name := backend.BuildExpectedFilename(got.TrackName, got.ArtistName, got.AlbumName, got.AlbumArtist, got.ReleaseDate, got.FilenameFormat, got.PlaylistName, got.PlaylistOwner, got.TrackNumber, got.Position, got.SpotifyDiscNumber, got.SpotifyTotalDiscs, got.UseAlbumTrackNumber, got.ISRC)
			if name != c.wantFile {
				t.Fatalf("filename = %q, want %q", name, c.wantFile)
			}
		})
	}
}

// Restart: the context is written to queue.json, survives a reload, and
// still decides the folder.
func TestPlaylistContextSurvivesQueueRestart(t *testing.T) {
	a, music := downloadHarness(t, map[string]any{"folderTemplate": "Playlists/{playlist}"})
	backend.AddToQueueEx(backend.DownloadItem{
		ID: "restart", TrackName: "Song", ArtistName: "Artist", Service: "qobuz", ISRC: "qobuz_9",
		PlaylistName: "Night Drive", PlaylistOwner: "bob", ApplyFolder: true,
	})
	if err := backend.FlushDownloadQueue(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(os.Getenv("USERPROFILE"), ".spindle", "queue.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"playlist_name":"Night Drive"`) || !strings.Contains(string(raw), `"playlist_owner":"bob"`) {
		t.Fatalf("queue.json lacks the playlist context: %s", raw)
	}

	// Simulate the restart: the in-memory queue is rebuilt from disk.
	if err := backend.LoadDownloadQueue(); err != nil {
		t.Fatal(err)
	}
	var got DownloadRequest
	a.sourceDownloader = captureSource(&got)
	runClaimed(t, a)
	if want := filepath.Join(music, "Playlists", "Night Drive"); got.OutputDir != want {
		t.Fatalf("after restart OutputDir = %q, want %q", got.OutputDir, want)
	}
}

// The "already downloaded?" check must look for the name the download
// would write, playlist tokens included.
func TestExistenceCheckUsesPlaylistTokens(t *testing.T) {
	a, music := downloadHarness(t, nil)
	dir := filepath.Join(music, "Road Trip")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "Road Trip - Song.flac"), make([]byte, 150*1024), 0o644); err != nil {
		t.Fatal(err)
	}
	res := a.CheckFilesExistence(dir, music, []CheckFileExistenceRequest{{
		TrackName: "Song", ArtistName: "Artist", FilenameFormat: "{playlist} - {title}",
		PlaylistName: "Road Trip", AudioFormat: "flac",
	}})
	if len(res) != 1 || !res[0].Exists {
		t.Fatalf("existing playlist-named file not found: %+v", res)
	}
}
