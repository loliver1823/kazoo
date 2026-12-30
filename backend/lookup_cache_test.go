package backend

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestRecentLookupsShareOneRequest(t *testing.T) {
	r := newRecentLookups[string](time.Minute, 8)
	var asked atomic.Int32
	release := make(chan struct{})
	fetch := func() (string, bool, error) {
		asked.Add(1)
		<-release
		return "answer", true, nil
	}
	var wg sync.WaitGroup
	for range 5 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if got, err := r.get(context.Background(), "k", fetch); got != "answer" || err != nil {
				t.Errorf("got %q, %v", got, err)
			}
		}()
	}
	close(release)
	wg.Wait()
	if _, err := r.get(context.Background(), "k", fetch); err != nil || asked.Load() != 1 {
		t.Fatalf("asked %d times (%v), want once", asked.Load(), err)
	}
}

func TestRecentLookupsForgetFailuresAndIncompleteAnswers(t *testing.T) {
	r := newRecentLookups[int](time.Minute, 8)
	asked := 0
	answer := func(keep bool, err error) func() (int, bool, error) {
		return func() (int, bool, error) { asked++; return asked, keep, err }
	}
	r.get(context.Background(), "k", answer(true, errors.New("offline")))
	r.get(context.Background(), "k", answer(false, nil))
	if got, _ := r.get(context.Background(), "k", answer(true, nil)); got != 3 {
		t.Fatalf("got answer %d, want a third request", got)
	}
	if got, _ := r.get(context.Background(), "k", answer(true, nil)); got != 3 {
		t.Fatalf("got answer %d, want the remembered one", got)
	}
}

func TestRecentLookupsExpireAndStayBounded(t *testing.T) {
	r := newRecentLookups[int](time.Minute, 3)
	one := func() (int, bool, error) { return 1, true, nil }
	for _, k := range []string{"a", "b", "c", "d", "e"} {
		r.get(context.Background(), k, one)
	}
	if len(r.entries) != 3 || r.entries["e"] == nil {
		t.Fatalf("%d answers kept, want the 3 newest", len(r.entries))
	}
	r.entries["e"].at = time.Now().Add(-2 * time.Minute)
	if got, _ := r.get(context.Background(), "e", func() (int, bool, error) { return 2, true, nil }); got != 2 {
		t.Fatal("an old answer was used")
	}
}

func TestRecentLookupsStopWaitingWhenCancelled(t *testing.T) {
	r := newRecentLookups[int](time.Minute, 3)
	release := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	slow := func() (int, bool, error) { <-release; return 7, true, nil }
	if _, err := r.get(ctx, "k", slow); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want cancelled", err)
	}
	close(release)
	if got, err := r.get(context.Background(), "k", slow); got != 7 || err != nil {
		t.Fatalf("the shared request was lost: %d, %v", got, err)
	}
}
