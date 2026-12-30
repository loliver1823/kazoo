package backend

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"kazoo/backend/internal/taglib"
)

// tinyFLAC writes a FLAC header followed by audio.
func tinyFLAC(t *testing.T, audio ...byte) string {
	t.Helper()
	info := make([]byte, 34)
	copy(info, []byte{0x10, 0, 0x10, 0})
	copy(info[10:], []byte{0x0A, 0xC4, 0x42, 0xF0, 0, 0, 0x10, 0}) // 44.1 kHz, stereo, 16-bit
	data := append([]byte("fLaC\x80\x00\x00\x22"), info...)
	path := filepath.Join(t.TempDir(), "song.flac")
	if err := os.WriteFile(path, append(data, audio...), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func genreOf(t *testing.T, path string) string {
	t.Helper()
	tags, err := taglib.ReadTags(path)
	if err != nil {
		t.Fatal(err)
	}
	return tagFirst(tags, taglib.Genre)
}

func quickGenreTimers(t *testing.T) {
	grace, waits := genreGrace, genreRetryWaits
	genreGrace, genreRetryWaits = 20*time.Millisecond, []time.Duration{time.Millisecond, time.Millisecond}
	t.Cleanup(func() { genreGrace, genreRetryWaits = grace, waits })
}

func TestGenreThatIsReadyGoesStraightIntoTheTags(t *testing.T) {
	quickGenreTimers(t)
	g := newGenreLookup(func() (string, error) { return "Rock", nil })
	<-g.done
	if got := g.forFile("a.flac"); got != "Rock" {
		t.Fatalf("got %q", got)
	}
	if _, late := lateGenres.Load("a.flac"); late {
		t.Fatal("the file is still waiting for a genre")
	}
	var none *genreLookup
	if none.forFile("b.flac") != "" {
		t.Fatal("a download without a lookup got a genre")
	}
}

func TestLateGenreIsAddedToTheFinishedFile(t *testing.T) {
	quickGenreTimers(t)
	path := tinyFLAC(t, 0xFF, 0xF8, 0, 0)
	answer := make(chan struct{})
	asked := 0
	g := newGenreLookup(func() (string, error) {
		asked++
		if asked == 1 {
			<-answer
			return "", errors.New("503")
		}
		return "Rock", nil
	})
	if got := g.forFile(path); got != "" {
		t.Fatalf("got %q before the answer", got)
	}
	close(answer)
	FinishDownloadGenre(path)
	if got := genreOf(t, path); got != "Rock" || asked != 2 {
		t.Fatalf("genre %q after asking %d times", got, asked)
	}
}

func TestLateGenreNeverReplacesOneOrFailsOnAMissingFile(t *testing.T) {
	quickGenreTimers(t)
	path := tinyFLAC(t, 0xFF, 0xF8, 0, 0)
	if err := taglib.WriteTags(path, map[string][]string{taglib.Genre: {"Jazz"}}, 0); err != nil {
		t.Fatal(err)
	}
	gone := filepath.Join(t.TempDir(), "gone.flac")
	for _, p := range []string{path, gone} {
		lateGenres.Store(p, newGenreLookup(func() (string, error) { return "Rock", nil }))
		FinishDownloadGenre(p)
	}
	if got := genreOf(t, path); got != "Jazz" {
		t.Fatalf("genre became %q", got)
	}
	if _, err := os.Stat(gone); err == nil {
		t.Fatal("a removed file came back")
	}
}

func TestEncryptedFLACIsRefused(t *testing.T) {
	if _, err := ValidateDownloadedTrackDuration(tinyFLAC(t, 0x00, 0x4C, 0xCE, 0x01), 0); err == nil {
		t.Error("audio that was never decrypted was accepted")
	}
	for _, sync := range []byte{0xF8, 0xF9} {
		if flacAudioUnreadable(tinyFLAC(t, 0xFF, sync, 0, 0)) {
			t.Errorf("good audio (%X) was refused", sync)
		}
	}
}
