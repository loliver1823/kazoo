package main

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"

	"kazoo/backend"
)

// taggedFLAC writes a FLAC header with tags, big enough to count as a song.
func taggedFLAC(t *testing.T, path string, tags ...string) {
	t.Helper()
	info := make([]byte, 34)
	copy(info, []byte{0x10, 0, 0x10, 0})
	copy(info[10:], []byte{0x0A, 0xC4, 0x42, 0xF0, 0, 0, 0x10, 0}) // 44.1 kHz, stereo, 16-bit
	comments := binary.LittleEndian.AppendUint32(nil, 0)
	comments = binary.LittleEndian.AppendUint32(comments, uint32(len(tags)))
	for _, tag := range tags {
		comments = append(binary.LittleEndian.AppendUint32(comments, uint32(len(tag))), tag...)
	}
	data := append([]byte("fLaC\x00\x00\x00\x22"), info...)
	data = append(data, 0x84, 0, byte(len(comments)>>8), byte(len(comments)))
	data = append(append(data, comments...), make([]byte, 101*1024)...)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

// Every album gets its own download, whatever other albums have. Only a song
// that is in the same album already, under whatever name, is left alone.
func TestASongOnAnotherAlbumIsStillDownloaded(t *testing.T) {
	a, asked := breakHarness(t, nil)
	if err := backend.InitLibraryDB(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(backend.CloseLibraryDB)
	music := a.loadRunnerSettings().downloadPath
	first := filepath.Join(music, "Band", "First", "19. Song.flac")
	taggedFLAC(t, first, "TITLE=Song", "ARTIST=Band", "ALBUMARTIST=Band", "ALBUM=First", "TRACKNUMBER=19", "ISRC=QZTEST000001")
	backend.ImportDownloadedFile(music, first)

	for _, c := range []struct {
		album string
		want  backend.DownloadStatus
		asked int
	}{{"Second", backend.StatusCompleted, 1}, {"First", backend.StatusSkipped, 1}} {
		backend.AddToQueueEx(backend.DownloadItem{ID: c.album, TrackName: "Song", ArtistName: "Band", AlbumArtist: "Band", AlbumName: c.album,
			AlbumID: c.album, ReleaseDate: "2004-01-01", TrackNo: 13, DiscNo: 1, TotalDiscs: 1, SpotifyID: "sp1", ISRC: "QZTEST000001"})
		runClaimed(t, a)
		if got := queueRow(t, c.album); got.Status != c.want || len(*asked) != c.asked {
			t.Fatalf("%s: %s (%s), sources asked %v", c.album, got.Status, got.ErrorMessage, *asked)
		}
	}
}
