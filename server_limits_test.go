package main

// AUD-021: HTTP and WebSocket resource limits. Slow-client and
// oversized-input tests run against the production handler and the
// production http.Server factory on ephemeral loopback listeners.

import (
	"bufio"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/cookiejar"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// startLimitedServer serves the production handler through
// newServeHTTPServer. mutate may shorten a timeout so slow-client behavior
// is observable in milliseconds; the production values themselves are
// asserted by TestServeHTTPServerLimitsConfigured. Returns the bound
// address and a valid "name=value" session cookie.
func startLimitedServer(t *testing.T, mutate func(*http.Server)) (string, string) {
	t.Helper()
	hermeticHome(t, "")
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := l.Addr().String()
	result, err := (&App{serveMode: true}).buildServeHandler(addr)
	if err != nil {
		l.Close()
		t.Fatalf("buildServeHandler: %v", err)
	}
	srv := newServeHTTPServer(addr, result.Handler)
	if mutate != nil {
		mutate(srv)
	}
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() { srv.Close() })

	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar, Timeout: 5 * time.Second}
	resp, err := client.Get("http://" + addr + "/auth?secret=" + result.LaunchSecret)
	if err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	resp.Body.Close()
	cookies := jar.Cookies(mustParseURL("http://" + addr))
	if len(cookies) != 1 {
		t.Fatalf("bootstrap: got %d cookies, want 1", len(cookies))
	}
	return addr, cookies[0].String()
}

func dialRaw(t *testing.T, addr string) net.Conn {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}

func isTimeout(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// ---------------------------------------------------------------------------
// HTTP server limits
// ---------------------------------------------------------------------------

func TestServeHTTPServerLimitsConfigured(t *testing.T) {
	srv := newServeHTTPServer("127.0.0.1:0", http.NotFoundHandler())
	checks := []struct {
		name      string
		got, want time.Duration
	}{
		{"ReadHeaderTimeout", srv.ReadHeaderTimeout, httpReadHeaderTimeout},
		{"ReadTimeout", srv.ReadTimeout, httpReadTimeout},
		{"WriteTimeout", srv.WriteTimeout, httpWriteTimeout},
		{"IdleTimeout", srv.IdleTimeout, httpIdleTimeout},
	}
	for _, c := range checks {
		if c.got <= 0 || c.got != c.want {
			t.Errorf("%s = %v, want %v (> 0)", c.name, c.got, c.want)
		}
	}
	if srv.ReadHeaderTimeout > srv.ReadTimeout {
		t.Errorf("ReadHeaderTimeout %v exceeds ReadTimeout %v", srv.ReadHeaderTimeout, srv.ReadTimeout)
	}
	if srv.MaxHeaderBytes <= 0 || srv.MaxHeaderBytes != httpMaxHeaderBytes || srv.MaxHeaderBytes >= http.DefaultMaxHeaderBytes {
		t.Errorf("MaxHeaderBytes = %d, want %d (below net/http's 1 MiB default)", srv.MaxHeaderBytes, httpMaxHeaderBytes)
	}

	l := defaultHubLimits()
	if l.sendQueue <= 0 || l.writeWait <= 0 || l.maxClients <= 0 {
		t.Errorf("hub limits must be positive: %+v", l)
	}
	if l.pingPeriod <= 0 || l.pingPeriod >= l.pongWait {
		t.Errorf("pingPeriod %v must be positive and shorter than pongWait %v", l.pingPeriod, l.pongWait)
	}
}

// A client that never finishes its request headers (slowloris) is
// disconnected once ReadHeaderTimeout elapses.
func TestSlowHeaderClientDisconnected(t *testing.T) {
	const timeout = 300 * time.Millisecond
	addr, _ := startLimitedServer(t, func(s *http.Server) { s.ReadHeaderTimeout = timeout })
	conn := dialRaw(t, addr)

	start := time.Now()
	fmt.Fprintf(conn, "GET / HTTP/1.1\r\nHost: %s\r\nX-Slow: ", addr) // never terminated
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	buf := make([]byte, 64)
	n, err := conn.Read(buf)
	elapsed := time.Since(start)
	if err == nil && !strings.HasPrefix(string(buf[:n]), "HTTP/1.1 408") {
		t.Fatalf("unexpected response to an unfinished header: %q", buf[:n])
	}
	if isTimeout(err) {
		t.Fatalf("server held a slow-header connection open for %v", elapsed)
	}
	if elapsed < timeout-50*time.Millisecond {
		t.Fatalf("connection closed after %v, before the %v header timeout", elapsed, timeout)
	}
}

// An authenticated request whose body trickles in slower than ReadTimeout
// is cut off with 400 — not left open, and not misreported as 413.
func TestSlowBodyClientRejected(t *testing.T) {
	const timeout = 300 * time.Millisecond
	addr, cookie := startLimitedServer(t, func(s *http.Server) { s.ReadTimeout = timeout })
	conn := dialRaw(t, addr)

	start := time.Now()
	fmt.Fprintf(conn, "POST /api/GetAppVersion HTTP/1.1\r\nHost: %s\r\nCookie: %s\r\n"+
		"Content-Type: application/json\r\nContent-Length: 100\r\n\r\n[", addr, cookie)
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("reading response: %v (after %v)", err, time.Since(start))
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("slow body: got %d, want 400", resp.StatusCode)
	}
	if elapsed := time.Since(start); elapsed < timeout-50*time.Millisecond {
		t.Fatalf("rejected after %v, before the %v read timeout", elapsed, timeout)
	}
}

// Oversized request headers are refused with 431 before routing; the
// net/http default (1 MiB) would have accepted this request.
func TestOversizedHeaderRejected(t *testing.T) {
	addr, _ := startLimitedServer(t, nil)
	conn := dialRaw(t, addr)

	big := strings.Repeat("a", httpMaxHeaderBytes+16<<10)
	go fmt.Fprintf(conn, "GET / HTTP/1.1\r\nHost: %s\r\nX-Big: %s\r\n\r\n", addr, big)
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("reading response: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusRequestHeaderFieldsTooLarge {
		t.Fatalf("oversized header: got %d, want 431", resp.StatusCode)
	}
}

// ---------------------------------------------------------------------------
// WebSocket limits
// ---------------------------------------------------------------------------

// An inbound frame above the read limit closes the socket with 1009
// (message too big) and frees its slot.
func TestEventSocketOversizedMessageClosed(t *testing.T) {
	result, ts, client := eventsServer(t, defaultHubLimits())
	conn := mustDialEvents(t, ts, client)
	waitFor(t, 5*time.Second, func() bool { return result.hub.clientCount() == 1 }, "registered event client")

	if err := conn.WriteMessage(websocket.TextMessage, []byte(strings.Repeat("x", 2*wsReadLimit))); err != nil {
		t.Fatalf("write: %v", err)
	}
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, _, err := conn.ReadMessage()
	if !websocket.IsCloseError(err, websocket.CloseMessageTooBig) {
		t.Fatalf("oversized frame: got %v, want close 1009", err)
	}
	waitFor(t, 5*time.Second, func() bool { return result.hub.clientCount() == 0 }, "oversized-frame client removed")
}

// A peer that stops answering pings (sleeping laptop, socket held open
// without reading) is dropped after pongWait; a live peer is kept.
func TestEventSocketUnresponsivePeerDropped(t *testing.T) {
	limits := defaultHubLimits()
	limits.pongWait = 400 * time.Millisecond
	limits.pingPeriod = 100 * time.Millisecond
	result, ts, client := eventsServer(t, limits)

	silent := mustDialEvents(t, ts, client) // never reads, so never pongs
	_ = silent
	live := mustDialEvents(t, ts, client)
	got := make(chan int, 4)
	go func() {
		for {
			_, msg, err := live.ReadMessage() // answers pings while reading
			if err != nil {
				close(got)
				return
			}
			if seq, err := readSeq(msg); err == nil {
				got <- seq
			}
		}
	}()

	waitFor(t, 5*time.Second, func() bool { return result.hub.clientCount() == 1 }, "silent peer dropped after missing pongs")
	time.Sleep(4 * limits.pongWait) // the live peer must survive several pong windows
	if n := result.hub.clientCount(); n != 1 {
		t.Fatalf("client count = %d, want the live peer only", n)
	}
	serveBroadcast("test:seq", 7)
	select {
	case seq, ok := <-got:
		if !ok || seq != 7 {
			t.Fatalf("live peer: got %d (open=%v), want 7", seq, ok)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("live peer stopped receiving events")
	}
}

// Concurrent event sockets are capped; refused handshakes (over the cap or
// cross-origin) do not leak slots, and a closed socket frees its slot.
func TestEventSocketConnectionCap(t *testing.T) {
	limits := defaultHubLimits()
	limits.maxClients = 2
	result, ts, client := eventsServer(t, limits)

	// Cross-origin handshakes are refused after a slot is reserved; the
	// reservation must be returned each time.
	for i := 0; i < 5; i++ {
		u := "ws" + strings.TrimPrefix(ts.URL, "http") + "/events"
		hdr := http.Header{}
		hdr.Set("Origin", "http://evil.example.com")
		for _, c := range client.Jar.Cookies(mustParseURL(ts.URL)) {
			hdr.Add("Cookie", c.String())
		}
		if conn, _, err := websocket.DefaultDialer.Dial(u, hdr); err == nil {
			conn.Close()
			t.Fatal("cross-origin event socket accepted")
		}
	}

	first := mustDialEvents(t, ts, client)
	mustDialEvents(t, ts, client)
	waitFor(t, 5*time.Second, func() bool { return result.hub.clientCount() == 2 }, "two registered clients")

	conn, resp, err := dialEvents(ts, client)
	if err == nil {
		conn.Close()
		t.Fatal("third event socket accepted over a cap of 2")
	}
	if resp == nil || resp.StatusCode != http.StatusServiceUnavailable {
		status := 0
		if resp != nil {
			status = resp.StatusCode
		}
		t.Fatalf("over-cap handshake: got HTTP %d, want 503", status)
	}

	first.Close()
	waitFor(t, 5*time.Second, func() bool { return result.hub.clientCount() == 1 }, "closed client removed")
	mustDialEvents(t, ts, client) // the freed slot is reusable
}
