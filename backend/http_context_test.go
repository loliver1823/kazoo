package backend

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// isolateHTTP redirects the home directory (the lookups read settings and
// open the ISRC cache there) and replaces both the transport behind
// context-bound clients and http.DefaultTransport, so nothing reaches the
// network: requests made through a bound client go to bound, anything else
// to unbound.
func isolateHTTP(t *testing.T, bound http.RoundTripper) *atomic.Int32 {
	t.Helper()
	isolateQueue(t)
	t.Cleanup(CloseISRCCacheDB) // release the temp-home database before removal
	var unbound atomic.Int32
	origBase, origDefault := contextHTTPBaseTransport, http.DefaultTransport
	contextHTTPBaseTransport = bound
	http.DefaultTransport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		unbound.Add(1)
		return nil, errors.New("test: request made without the operation's context: " + r.URL.Host)
	})
	t.Cleanup(func() { contextHTTPBaseTransport, http.DefaultTransport = origBase, origDefault })
	return &unbound
}

func TestContextHTTPClientStopsWithItsContext(t *testing.T) {
	var released atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/body" {
			w.WriteHeader(http.StatusOK)
			w.Write([]byte("partial"))
			w.(http.Flusher).Flush()
		}
		<-r.Context().Done()
		released.Add(1)
	}))
	t.Cleanup(srv.Close)

	// Stalled before headers.
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := NewContextHTTPClient(ctx, time.Minute).Get(srv.URL + "/headers"); !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want the context to end the request", err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("took %v", d)
	}

	// Stalled mid-body: the body read stops too.
	ctx2, cancel2 := context.WithCancel(context.Background())
	resp, err := NewContextHTTPClient(ctx2, time.Minute).Get(srv.URL + "/body")
	if err != nil {
		t.Fatal(err)
	}
	time.AfterFunc(50*time.Millisecond, cancel2)
	_, err = io.ReadAll(resp.Body)
	resp.Body.Close()
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("body read err = %v, want cancellation", err)
	}

	// Already cancelled: refused before any connection is made.
	if _, err := NewContextHTTPClient(ctx2, time.Minute).Get(srv.URL + "/never"); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want cancellation", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for released.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if released.Load() != 2 {
		t.Fatalf("server saw %d of 2 requests released", released.Load())
	}
}

// Every request of a track-availability check — the Spotify ISRC lookup,
// song.link, Songstats, Deezer and the signed Qobuz search — goes through
// the client bound to the operation's context; none falls back to an
// unbound client. Canned answers drive the check down every branch.
func TestTrackAvailabilityRequestsAllHonourTheContext(t *testing.T) {
	const songLinkPage = `<html><script id="__NEXT_DATA__" type="application/json">` +
		`{"props":{"pageProps":{"pageData":{"entityData":{"isrc":"USRC17607839"},` +
		`"sections":[{"links":[{"platform":"deezer","url":"https://www.deezer.com/track/3135556"}]}]}}}}` +
		`</script></html>`
	const qobuzSearch = `{"tracks":{"total":1,"items":[{"id":7,"album":{"id":"a1","title":"Album","url":"https://www.qobuz.com/album/a1"}}]}}`

	var mu sync.Mutex
	hosts := map[string]bool{}
	unbound := isolateHTTP(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		mu.Lock()
		hosts[r.URL.Host] = true
		mu.Unlock()
		status, body := http.StatusNotFound, ""
		switch {
		case r.URL.Host == "song.link":
			status, body = http.StatusOK, songLinkPage
		case strings.Contains(r.URL.Host, "qobuz"):
			status, body = http.StatusOK, qobuzSearch
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}, Request: r}, nil
	}))
	// Fresh signing credentials in memory: the shared credential refresh
	// (a process-wide cache, not part of this operation) is not exercised.
	qobuzCredentialsMu.Lock()
	origCreds := qobuzCachedCredentials
	qobuzCachedCredentials = &qobuzAPICredentials{AppID: "test", AppSecret: "secret", FetchedAtUnix: time.Now().Unix()}
	qobuzCredentialsMu.Unlock()
	t.Cleanup(func() {
		qobuzCredentialsMu.Lock()
		qobuzCachedCredentials = origCreds
		qobuzCredentialsMu.Unlock()
	})

	got, _ := NewSongLinkClientContext(context.Background()).CheckTrackAvailability("4uLU6hMCjMI75M1A2tKUQC")

	if n := unbound.Load(); n != 0 {
		t.Fatalf("%d request(s) bypassed the context-bound client", n)
	}
	if got == nil || !got.Deezer || !got.Qobuz {
		t.Fatalf("availability = %+v; the canned answers did not drive every branch", got)
	}
	mu.Lock()
	defer mu.Unlock()
	var seen []string
	for h := range hosts {
		seen = append(seen, h)
	}
	t.Logf("bound requests reached: %v", seen)
	if !hosts["song.link"] || !hosts["www.qobuz.com"] {
		t.Fatalf("expected song.link and Qobuz requests through the bound client, saw %v", seen)
	}
}

// And when that context ends, the check stops: stalled requests are
// released and the call returns at once instead of after per-request
// client timeouts.
func TestTrackAvailabilityStopsAtTheDeadline(t *testing.T) {
	var held atomic.Int32
	unbound := isolateHTTP(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		held.Add(1)
		defer held.Add(-1)
		<-r.Context().Done()
		return nil, r.Context().Err()
	}))

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	NewSongLinkClientContext(ctx).CheckTrackAvailability("4uLU6hMCjMI75M1A2tKUQC")
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("availability check ran %v past its deadline", d)
	}
	if held.Load() != 0 {
		t.Fatalf("%d request(s) still held after the check returned", held.Load())
	}
	if n := unbound.Load(); n != 0 {
		t.Fatalf("%d request(s) bypassed the context-bound client", n)
	}
}
