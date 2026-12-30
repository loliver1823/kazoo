package backend

import (
	"sync"
	"testing"
)

// Songs that finish together all land in the history, whichever opens it.
func TestHistoryOpensOnceForSongsThatFinishTogether(t *testing.T) {
	CloseHistoryDB()
	t.Setenv("USERPROFILE", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	t.Cleanup(CloseHistoryDB)

	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if err := AddHistoryItem(HistoryItem{Title: "Song"}, "Kazoo"); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if items, err := GetHistoryItems("Kazoo"); err != nil || len(items) != 8 {
		t.Fatalf("%d songs in the history (%v), want 8", len(items), err)
	}
}
