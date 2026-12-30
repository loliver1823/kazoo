package main

// AUD-030: quit/close behavior. The desktop quits through the Wails
// runtime; serve mode is stopped by its operator and shuts down gracefully;
// the browser is told the server stopped; nothing panics.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// App.Quit used to be panic("quit"). Outside a live Wails window — serve
// mode, or before startup — it must return quietly: calling runtime.Quit
// with a non-Wails context would log.Fatal the process.
func TestQuitDoesNotPanicOutsideDesktopWindow(t *testing.T) {
	for name, app := range map[string]*App{
		"serve mode":     {serveMode: true, ctx: context.Background()},
		"before startup": {},
	} {
		func() {
			defer func() {
				if p := recover(); p != nil {
					t.Errorf("%s: Quit panicked: %v", name, p)
				}
			}()
			app.Quit()
		}()
	}
}

// Stopping serve mode lets in-flight requests finish, sends every event
// socket "going away" (1001) so the browser can show that the server
// stopped, closes the listener, refuses new event clients, runs the
// shutdown hook exactly once, and returns nil.
func TestRunServeShutsDownGracefully(t *testing.T) {
	hermeticHome(t, "")
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := ln.Addr().String()
	result, err := (&App{serveMode: true}).buildServeHandler(addr)
	if err != nil {
		ln.Close()
		t.Fatalf("buildServeHandler: %v", err)
	}

	// A test-only slow route next to the production handler, to observe
	// that shutdown waits for in-flight work.
	slowStarted := make(chan struct{})
	mux := http.NewServeMux()
	mux.Handle("/", result.Handler)
	mux.HandleFunc("/test-slow", func(w http.ResponseWriter, r *http.Request) {
		close(slowStarted)
		time.Sleep(300 * time.Millisecond)
		io.WriteString(w, "finished")
	})
	srv := newServeHTTPServer(addr, mux)

	var shutdowns int32
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- runServe(ctx, srv, ln, result.hub, func(context.Context) { atomic.AddInt32(&shutdowns, 1) })
	}()
	t.Cleanup(func() { srv.Close() })

	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar, Timeout: 5 * time.Second}
	resp, err := client.Get("http://" + addr + "/auth?secret=" + result.LaunchSecret)
	if err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	resp.Body.Close()
	hdr := http.Header{}
	hdr.Set("Origin", "http://"+addr)
	for _, c := range jar.Cookies(mustParseURL("http://" + addr)) {
		hdr.Add("Cookie", c.String())
	}
	ws, _, err := websocket.DefaultDialer.Dial("ws://"+addr+"/events", hdr)
	if err != nil {
		t.Fatalf("dial /events: %v", err)
	}
	defer ws.Close()
	waitFor(t, 5*time.Second, func() bool { return result.hub.clientCount() == 1 }, "registered event client")

	slowBody := make(chan string, 1)
	go func() {
		resp, err := client.Get("http://" + addr + "/test-slow")
		if err != nil {
			slowBody <- "error: " + err.Error()
			return
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		slowBody <- string(b)
	}()
	<-slowStarted
	cancel() // what Ctrl+C / SIGTERM does in StartServe

	ws.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, _, err := ws.ReadMessage(); !websocket.IsCloseError(err, websocket.CloseGoingAway) {
		t.Fatalf("event socket: got %v, want close 1001 (going away)", err)
	}
	select {
	case body := <-slowBody:
		if body != "finished" {
			t.Fatalf("in-flight request: got %q, want it to finish", body)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("in-flight request never finished")
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("runServe: %v, want nil on a clean shutdown", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("runServe did not return after cancellation")
	}
	if n := atomic.LoadInt32(&shutdowns); n != 1 {
		t.Fatalf("shutdown hook ran %d times, want 1", n)
	}
	if result.hub.reserve() {
		t.Fatal("event hub accepts clients after shutdown")
	}
	if c, err := net.DialTimeout("tcp", addr, 3*time.Second); err == nil {
		c.Close()
		t.Fatal("listener still accepting after shutdown")
	}
}

// A listener failure is returned as-is and is not treated as a shutdown.
func TestRunServeReturnsListenerError(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	ln.Close()
	var shutdowns int32
	err = runServe(context.Background(), newServeHTTPServer(ln.Addr().String(), http.NotFoundHandler()),
		ln, newEventHub(defaultHubLimits()), func(context.Context) { atomic.AddInt32(&shutdowns, 1) })
	if err == nil || errors.Is(err, http.ErrServerClosed) {
		t.Fatalf("got %v, want the listener error", err)
	}
	if shutdowns != 0 {
		t.Fatal("shutdown hook ran after a listener failure")
	}
}

// The browser shim's Quit is no longer a silent no-op, and a "going away"
// close from the server stops reconnection and shows that the server
// stopped. (Behavior of the JS itself is not executed here.)
func TestShimQuitAndServerStopAreExplicit(t *testing.T) {
	if strings.Contains(wailsShimJS, "Quit: function () {}") {
		t.Fatal("shim Quit is a silent no-op")
	}
	for _, want := range []string{
		fmt.Sprintf("e.code === %d", websocket.CloseGoingAway),
		"showServerStopped()",
		"The Kazoo server has stopped.",
	} {
		if !strings.Contains(wailsShimJS, want) {
			t.Errorf("shim lacks %q", want)
		}
	}
}
