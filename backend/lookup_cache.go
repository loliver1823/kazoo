package backend

import (
	"context"
	"sync"
	"time"
)

// recentLookups remembers the answers of one kind of network lookup for a
// while, and lets callers that need the same answer at the same time share one
// request. One download needs the same song's details in several places, and
// the queue looks up the songs that come next ahead of their turn, so without
// this the same question went out again and again.
//
// Failures are never remembered.
type recentLookups[T any] struct {
	keepFor time.Duration
	max     int

	mu      sync.Mutex
	entries map[string]*recentLookup[T]
}

type recentLookup[T any] struct {
	done  chan struct{}
	at    time.Time // when it finished; zero while running
	value T
	err   error
}

func newRecentLookups[T any](keepFor time.Duration, max int) *recentLookups[T] {
	return &recentLookups[T]{keepFor: keepFor, max: max, entries: map[string]*recentLookup[T]{}}
}

// get returns the remembered answer for key, or runs fetch for it. fetch
// reports whether its answer is worth remembering. It keeps running when ctx
// ends, because others may be waiting for the same answer; only this caller
// stops waiting.
func (r *recentLookups[T]) get(ctx context.Context, key string, fetch func() (value T, keep bool, err error)) (T, error) {
	r.mu.Lock()
	e := r.entries[key]
	if e != nil && !e.at.IsZero() && time.Since(e.at) > r.keepFor {
		e = nil
	}
	if e == nil {
		e = &recentLookup[T]{done: make(chan struct{})}
		r.makeRoomLocked()
		r.entries[key] = e
		go func() {
			keep := false
			defer func() {
				r.mu.Lock()
				e.at = time.Now()
				if !keep && r.entries[key] == e {
					delete(r.entries, key)
				}
				r.mu.Unlock()
				close(e.done)
			}()
			e.value, keep, e.err = fetch()
			keep = keep && e.err == nil
		}()
	}
	r.mu.Unlock()

	select {
	case <-e.done:
		return e.value, e.err
	case <-ctx.Done():
		var none T
		return none, ctx.Err()
	}
}

// makeRoomLocked drops the oldest finished answer once the limit is reached.
func (r *recentLookups[T]) makeRoomLocked() {
	if len(r.entries) < r.max {
		return
	}
	oldest := ""
	for key, e := range r.entries {
		if !e.at.IsZero() && (oldest == "" || e.at.Before(r.entries[oldest].at)) {
			oldest = key
		}
	}
	if oldest != "" {
		delete(r.entries, oldest)
	}
}
