package main

import (
	"testing"

	"kazoo/backend"
)

// "10. Radio Silence.flac" of one band is not the song another one has at the
// same place on an album.
func TestSameFileNameIsNotTheSameSong(t *testing.T) {
	file := backend.ExistingFileRow{Path: "10. Radio Silence.flac", Artist: "Sum 41", AlbumArtist: "Sum 41", Album: "Heaven x Hell"}
	for _, c := range []struct {
		name, album string
		artists     []string
		file        backend.ExistingFileRow
		want        bool
	}{
		{"another band", "The Last of Us: Season 1", []string{"Gustavo Santaolalla; Juan Luqui", "Gustavo Santaolalla; David Fleming"}, file, false},
		{"another band, album of the same name", "Heaven x Hell", []string{"Someone Else"}, file, false},
		{"another album by the band", "Live", []string{"Sum 41"}, file, false},
		{"the song itself", "Heaven x Hell", []string{"Sum 41"}, file, true},
		{"one artist of several, other punctuation", "Dogs Eating Dogs", []string{"blink-182; Yelawolf"},
			backend.ExistingFileRow{Artist: "blink\u2010182", Album: "Dogs Eating Dogs"}, true},
		{"artists joined by commas", "Season 1", []string{"Gustavo Santaolalla; Juan Luqui"},
			backend.ExistingFileRow{Artist: "Gustavo Santaolalla, Juan Luqui", Album: "Season 1"}, true},
		{"a file without tags", "Heaven x Hell", []string{"Sum 41"}, backend.ExistingFileRow{}, true},
	} {
		if got := c.file.SameRelease(c.album, c.artists...); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}
