package backend

import (
	"errors"
	"os"
	"strings"
	"sync"
	"time"

	"kazoo/backend/internal/taglib"
)

// The genre of a download comes from MusicBrainz, which takes one request a
// second and is often overloaded. A song never waits for it: when the answer
// is not in by the time the file is tagged, the file is finished without a
// genre and FinishDownloadGenre adds it afterwards.

// genreGrace is how long a downloaded file waits for its genre.
var genreGrace = 500 * time.Millisecond

// genreRetryWaits are the pauses before asking again after a failed lookup.
var genreRetryWaits = []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute}

type genreLookup struct {
	ask   func() (string, error)
	done  chan struct{}
	genre string
	err   error
}

// lateGenres holds the lookups of files tagged without their genre, by path.
var lateGenres sync.Map

// startGenreLookup asks for the genre of a download in the background. It
// returns nil when there is nothing to ask.
func startGenreLookup(isrc, title, artist, album string, useSingleGenre, embedGenre bool) *genreLookup {
	if !embedGenre || strings.TrimSpace(isrc) == "" {
		return nil
	}
	return newGenreLookup(func() (string, error) {
		if ShouldSkipMusicBrainzMetadataFetch() {
			return "", errors.New("MusicBrainz is offline")
		}
		meta, err := FetchMusicBrainzMetadata(isrc, title, artist, album, useSingleGenre, true)
		return meta.Genre, err
	})
}

func newGenreLookup(ask func() (string, error)) *genreLookup {
	g := &genreLookup{ask: ask, done: make(chan struct{})}
	go func() {
		g.genre, g.err = ask()
		close(g.done)
	}()
	return g
}

// forFile returns the genre to tag path with. An empty answer means there is
// none, or that FinishDownloadGenre will add it.
func (g *genreLookup) forFile(path string) string {
	if g == nil {
		return ""
	}
	select {
	case <-g.done:
		if g.err == nil || errors.Is(g.err, errNoMusicBrainzGenre) {
			return g.genre
		}
	case <-time.After(genreGrace):
	}
	Dbgf("Genre is not in yet, it is added later: %s\n", path)
	lateGenres.Store(path, g)
	return ""
}

// FinishDownloadGenre adds the genre to a downloaded file that was finished
// without it. It returns at once when there is nothing to add, and otherwise
// blocks until the genre is in or could not be found.
func FinishDownloadGenre(path string) {
	v, ok := lateGenres.LoadAndDelete(path)
	if !ok {
		return
	}
	g := v.(*genreLookup)
	<-g.done
	genre, err := g.genre, g.err
	for _, wait := range genreRetryWaits {
		if err == nil || errors.Is(err, errNoMusicBrainzGenre) {
			break
		}
		time.Sleep(wait)
		genre, err = g.ask()
	}
	if err != nil || genre == "" {
		Dbgf("No genre for %s: %v\n", path, err)
		return
	}
	// The file may have been removed or edited while the genre was looked up.
	if _, err := os.Stat(path); err != nil {
		return
	}
	if tags, err := taglib.ReadTags(path); err != nil || tagFirst(tags, taglib.Genre) != "" {
		return
	}
	if err := writeGenreTag(path, genre); err != nil {
		Dbgf("Could not add the genre to %s: %v\n", path, err)
	}
}
