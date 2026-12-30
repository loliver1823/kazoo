package main

import (
	"slices"
	"sync"
	"testing"

	"kazoo/backend"
)

// Each upcoming song is prepared once, and the current one never waits behind
// the songs after it.
func TestUpcomingSongsArePreparedOnce(t *testing.T) {
	p := newDownloadPreparer()
	var mu sync.Mutex
	ran := map[string]int{}
	var wg sync.WaitGroup
	var genres []string
	run := func(item backend.DownloadItem) func() {
		mu.Lock()
		ran[item.ID]++
		mu.Unlock()
		return func() {
			genres = append(genres, item.ID) // one at a time, so no lock
			wg.Done()
		}
	}
	items := func(ids ...string) (out []backend.DownloadItem) {
		for _, id := range ids {
			out = append(out, backend.DownloadItem{ID: id})
		}
		return out
	}
	wg.Add(5)
	p.prepare(items("a", "b", "c", "d"), run)
	p.prepare(items("b", "c", "d", "e"), run)
	wg.Wait()
	for _, id := range []string{"a", "b", "c", "d", "e"} {
		if ran[id] != 1 {
			t.Errorf("%s prepared %d times", id, ran[id])
		}
	}
	if !slices.Equal(genres, []string{"a", "b", "c", "d", "e"}) {
		t.Errorf("genres looked up in the order %v", genres)
	}
	if p.started["a"] || !p.started["e"] {
		t.Errorf("remembered %v, want only the songs still waiting", p.started)
	}

	// With both slots taken by slow songs, a new current song still starts.
	p = newDownloadPreparer()
	release, now := make(chan struct{}), make(chan struct{})
	p.prepare(items("x", "slow1", "slow2"), func(item backend.DownloadItem) func() {
		if item.ID != "x" {
			<-release
		}
		return nil
	})
	p.prepare(items("now", "slow1", "slow2"), func(backend.DownloadItem) func() { close(now); return nil })
	<-now
	close(release)
}

func TestPeekQueuedSkipsClaimedSongs(t *testing.T) {
	downloadHarness(t, nil)
	for _, id := range []string{"1", "2", "3"} {
		backend.AddToQueueEx(backend.DownloadItem{ID: id, TrackName: id, SpotifyID: "peek" + id})
	}
	_, _, end, ok := backend.ClaimNextQueued()
	if !ok {
		t.Fatal("nothing claimed")
	}
	defer end()
	if next := backend.PeekQueued(5); len(next) != 2 || next[0].ID != "2" || next[1].ID != "3" {
		t.Fatalf("next = %v", next)
	}
	if next := backend.PeekQueued(1); len(next) != 1 {
		t.Fatalf("%d songs, want 1", len(next))
	}
}
