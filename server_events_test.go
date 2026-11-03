package main

// Event-hub (WebSocket) behavior tests: AUD-020 (slow clients must not block
// broadcasting). All tests use the production handler built by
// buildServeHandlerWithLimits on an ephemeral loopback listener with a
// hermetic home directory.

import (
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// eventsServer starts the production serve handler with the given hub limits
// and returns it together with an authenticated HTTP client.
func eventsServer(t *testing.T, limits hubLimits) (*serveResult, *httptest.Server, *http.Client) {
	t.Helper()
	hermeticHome(t, "")
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	app := &App{serveMode: true}
	result, err := app.buildServeHandlerWithLimits(l.Addr().String(), limits)
	if err != nil {
		l.Close()
		t.Fatalf("buildServeHandlerWithLimits: %v", err)
	}
	ts := httptest.NewUnstartedServer(result.Handler)
	ts.Listener.Close()
	ts.Listener = l
	ts.Start()
	t.Cleanup(ts.Close)
	return result, ts, bootstrap(t, ts, result.LaunchSecret)
}

// dialEvents opens /events with the session cookie and the exact origin.
func dialEvents(ts *httptest.Server, client *http.Client) (*websocket.Conn, *http.Response, error) {
	u := "ws" + strings.TrimPrefix(ts.URL, "http") + "/events"
	hdr := http.Header{}
	hdr.Set("Origin", ts.URL)
	for _, c := range client.Jar.Cookies(mustParseURL(ts.URL)) {
		hdr.Add("Cookie", c.String())
	}
	d := websocket.Dialer{HandshakeTimeout: 5 * time.Second}
	return d.Dial(u, hdr)
}

func mustDialEvents(t *testing.T, ts *httptest.Server, client *http.Client) *websocket.Conn {
	t.Helper()
	conn, resp, err := dialEvents(ts, client)
	if err != nil {
		status := 0
		if resp != nil {
			status = resp.StatusCode
		}
		t.Fatalf("dial /events: %v (HTTP %d)", err, status)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}

// waitFor polls cond until it is true or the timeout elapses.
func waitFor(t *testing.T, timeout time.Duration, cond func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out after %v waiting for: %s", timeout, what)
}

// readSeq decodes the sequence number carried as the first data element of
// a broadcast frame.
func readSeq(msg []byte) (int, error) {
	var frame struct {
		Name string            `json:"name"`
		Data []json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(msg, &frame); err != nil {
		return 0, err
	}
	if len(frame.Data) == 0 {
		return 0, errors.New("frame has no data")
	}
	var seq int
	err := json.Unmarshal(frame.Data[0], &seq)
	return seq, err
}

// ---------------------------------------------------------------------------
// AUD-020: one client cannot block event broadcasting
// ---------------------------------------------------------------------------

// A client that stops reading must not delay serveBroadcast (which is called
// from download workers and the library watcher) nor delivery to a healthy
// client, and it must eventually be disconnected as a slow consumer. With
// the pre-AUD-020 hub, broadcasting wrote to every socket while holding the
// hub mutex, so once the stalled socket's kernel buffers filled each
// broadcast blocked for the full 5 s write deadline.
func TestEventBroadcastNotBlockedBySlowClient(t *testing.T) {
	limits := defaultHubLimits()
	limits.sendQueue = 8 // overflow quickly once the stalled socket backs up
	result, ts, client := eventsServer(t, limits)
	if serveHub.Load() != result.hub {
		t.Fatal("serveBroadcast is not wired to the handler's hub")
	}

	healthy := mustDialEvents(t, ts, client)
	stalled := mustDialEvents(t, ts, client) // never read until the end
	waitFor(t, 5*time.Second, func() bool { return result.hub.clientCount() == 2 }, "two registered event clients")

	received := make(chan int, 1)
	go func() {
		defer close(received)
		for {
			_, msg, err := healthy.ReadMessage()
			if err != nil {
				return
			}
			seq, err := readSeq(msg)
			if err != nil {
				return
			}
			received <- seq
		}
	}()

	pad := strings.Repeat("x", 64*1024)
	var slowest time.Duration
	sent := 0
	for i := 0; i < 4000 && result.hub.clientCount() == 2; i++ {
		start := time.Now()
		serveBroadcast("test:seq", i, pad)
		if d := time.Since(start); d > slowest {
			slowest = d
		}
		sent++
		// Pace on the healthy client so it never falls behind: it must
		// receive every frame, in order, promptly.
		select {
		case got, ok := <-received:
			if !ok {
				t.Fatalf("healthy client was disconnected at frame %d", i)
			}
			if got != i {
				t.Fatalf("healthy client got frame %d, want %d", got, i)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("healthy client did not receive frame %d within 5s", i)
		}
	}
	if slowest > time.Second {
		t.Fatalf("a broadcast blocked for %v; broadcasting must never wait on a client", slowest)
	}
	waitFor(t, 10*time.Second, func() bool { return result.hub.clientCount() == 1 },
		"stalled client to be disconnected as a slow consumer")
	t.Logf("stalled client dropped after %d frames; slowest broadcast %v", sent, slowest)

	// The surviving client is the healthy one and still receives events.
	serveBroadcast("test:seq", sent, "after")
	select {
	case got, ok := <-received:
		if !ok || got != sent {
			t.Fatalf("healthy client after slow-consumer drop: got %d (open=%v), want %d", got, ok, sent)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("healthy client stopped receiving after the slow consumer was dropped")
	}

	// The stalled socket was really closed by the server: once its buffered
	// frames are drained the read fails with a non-timeout error.
	stalled.SetReadDeadline(time.Now().Add(15 * time.Second))
	for {
		if _, _, err := stalled.ReadMessage(); err != nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				t.Fatalf("stalled socket still open after being dropped: %v", err)
			}
			break
		}
	}
}

// Concurrent emitters must be safe: gorilla/websocket panics on concurrent
// writes to one connection, so this proves writes are serialized per
// connection now that the hub mutex no longer guards I/O.
func TestEventBroadcastConcurrentEmitters(t *testing.T) {
	result, ts, client := eventsServer(t, defaultHubLimits())
	conn := mustDialEvents(t, ts, client)
	waitFor(t, 5*time.Second, func() bool { return result.hub.clientCount() == 1 }, "registered event client")

	const emitters, perEmitter = 8, 25 // 200 frames, within the 256-frame queue
	done := make(chan struct{})
	for e := 0; e < emitters; e++ {
		go func(e int) {
			for i := 0; i < perEmitter; i++ {
				serveBroadcast("test:seq", e*perEmitter+i)
			}
			done <- struct{}{}
		}(e)
	}
	for e := 0; e < emitters; e++ {
		<-done
	}

	seen := make(map[int]bool)
	conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	for len(seen) < emitters*perEmitter {
		_, msg, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("after %d frames: %v", len(seen), err)
		}
		seq, err := readSeq(msg)
		if err != nil {
			t.Fatalf("bad frame: %v", err)
		}
		if seen[seq] {
			t.Fatalf("frame %d delivered twice", seq)
		}
		seen[seq] = true
	}
	if n := result.hub.clientCount(); n != 1 {
		t.Fatalf("client count = %d after concurrent broadcast, want 1", n)
	}
}
