package main

import (
	"os"
	"path/filepath"
	"testing"

	"kazoo/backend"
)

// AUD-025: the existence check a fresh download runs must find a copy that
// was materialized into the album, even with {date} in the template.
// Before the fix the copy was named "2013 - …" while the check looked for
// "2013-03-19 - …", so the track was downloaded again next to its copy.
func TestFreshDownloadExistenceCheckFindsTheMaterializedCopy(t *testing.T) {
	hermeticHome(t, "")
	albumDir := t.TempDir()
	src := backend.LibraryTrack{Title: "Hide Out", Artist: "Chunk! No, Captain Chunk!", Path: "elsewhere/Hide Out.flac"}
	ref := &backend.AlbumRef{
		Album: "Pardon My French", AlbumArtist: "Chunk! No, Captain Chunk!",
		Year: 2013, ReleaseDate: "2013-03-19", TrackNo: 4, DiscNo: 1,
	}
	for _, tpl := range []string{"{date} - {title}", "{disc}-{track}. {title}", "[{year}] {track} {title}"} {
		name := backend.MaterializedFilename(src, ref, tpl, false, 1)
		path := filepath.Join(albumDir, name)
		// The check only trusts files over 100 KiB (no partial downloads).
		if err := os.WriteFile(path, make([]byte, 101*1024), 0o644); err != nil {
			t.Fatal(err)
		}
		res := NewApp().CheckFilesExistence(albumDir, "", []CheckFileExistenceRequest{{
			TrackName:           "Hide Out",
			ArtistName:          "Chunk! No, Captain Chunk!",
			AlbumName:           "Pardon My French",
			AlbumArtist:         "Chunk! No, Captain Chunk!",
			ReleaseDate:         "2013-03-19",
			TrackNumber:         4,
			DiscNumber:          1,
			TotalDiscs:          1,
			Position:            4,
			UseAlbumTrackNumber: true,
			FilenameFormat:      tpl,
			AudioFormat:         "flac",
		}})
		if len(res) != 1 || !res[0].Exists || filepath.Base(res[0].FilePath) != name {
			t.Errorf("template %q: copy %q not found by the existence check: %+v", tpl, name, res)
		}
		os.Remove(path)
	}
}

// The fallback folder for a materialized copy (album with no files yet) is
// the folder a fresh download into the album would use, {date} included.
func TestMaterializeFallbackFolderMatchesAFreshDownload(t *testing.T) {
	ref := &backend.AlbumRef{
		Album: "Pardon My French", AlbumArtist: "Chunk! No, Captain Chunk!",
		Year: 2013, ReleaseDate: "2013-03-19", TrackNo: 4, DiscNo: 1,
	}
	rs := runnerSettings{downloadPath: filepath.Join("root", "Music"), folderTemplate: "{album_artist}/{date} {album}"}
	copyItem := albumRefDownloadItem(ref)
	copyDir, _ := resolveItemOutputDir(rs, &copyItem, ref.AlbumArtist, ref.AlbumArtist)
	fresh := backend.DownloadItem{
		AlbumName: ref.Album, AlbumArtist: ref.AlbumArtist, ArtistName: ref.AlbumArtist,
		ReleaseDate: "2013-03-19", TrackNo: 4, DiscNo: 1, ApplyFolder: true,
	}
	freshDir, _ := resolveItemOutputDir(rs, &fresh, ref.AlbumArtist, ref.AlbumArtist)
	if copyDir != freshDir {
		t.Fatalf("materialize folder %q, fresh download folder %q", copyDir, freshDir)
	}
	if want := filepath.Join("root", "Music", "Chunk! No, Captain Chunk!", "2013-03-19 Pardon My French"); copyDir != want {
		t.Fatalf("folder = %q, want %q", copyDir, want)
	}
}
