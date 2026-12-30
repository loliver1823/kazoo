package backend

import (
	"fmt"
	"sync"
	"testing"
)

// Closing the cache (on exit) while a song is looked up must not crash.
func TestISRCCacheSurvivesBeingClosedInUse(t *testing.T) {
	home := t.TempDir()
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOME", home)
	CloseISRCCacheDB()
	t.Cleanup(CloseISRCCacheDB)
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for i := range 4 {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
					_ = PutCachedISRC(fmt.Sprint("track", i), "USAAA0000001")
					_, _ = GetCachedISRC(fmt.Sprint("track", i))
				}
			}
		})
	}
	for range 150 {
		CloseISRCCacheDB()
	}
	close(stop)
	wg.Wait()
	if err := PutCachedISRC("last", "USAAA0000002"); err != nil {
		t.Fatal(err)
	}
	if got, err := GetCachedISRC("last"); err != nil || got != "USAAA0000002" {
		t.Fatalf("%q, %v", got, err)
	}
}
