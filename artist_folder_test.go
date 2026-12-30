package main

import (
	"reflect"
	"testing"
)

// AUD-011: folders belong to the primary artist, and only ";" separates
// artists — a comma-named band keeps its whole name as its folder.
func TestFolderTemplateKeepsCommaNamedPrimaryArtist(t *testing.T) {
	got := renderFolderTemplate("{album_artist}/[{year}] {album}", map[string]string{
		"album_artist": "Chunk! No, Captain Chunk!; We The Kings",
		"year":         "2013",
		"album":        "Pardon My French",
	})
	want := []string{"Chunk! No, Captain Chunk!", "[2013] Pardon My French"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("folders = %q, want %q", got, want)
	}
	for _, name := range []string{"Simon & Garfunkel", "Earth, Wind & Fire"} {
		if got := firstArtist(name); got != name {
			t.Errorf("firstArtist(%q) = %q, want it whole", name, got)
		}
	}
}
