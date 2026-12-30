package backend

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeHeadlessVerificationPage struct {
	mu       sync.Mutex
	closed   bool
	closeErr error
}

func (p *fakeHeadlessVerificationPage) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed = true
	return p.closeErr
}

func (p *fakeHeadlessVerificationPage) isClosed() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.closed
}

func TestVerificationBrowserFallsBackOnlyWhenNeeded(t *testing.T) {
	oldDelay := automaticVerificationFallbackDelay
	automaticVerificationFallbackDelay = 500 * time.Millisecond
	oldLookPath, oldNewPage := verificationBrowserLookPath, verificationBrowserNewPage
	t.Cleanup(func() {
		automaticVerificationFallbackDelay = oldDelay
		verificationBrowserLookPath, verificationBrowserNewPage = oldLookPath, oldNewPage
	})

	for _, test := range []struct {
		name       string
		launchErr  error
		finishSoon bool
		wantOpen   int
	}{
		{name: "automatic check completes", finishSoon: true, wantOpen: 0},
		{name: "browser unavailable", launchErr: fmt.Errorf("no browser"), wantOpen: 1},
		{name: "manual challenge needs a window", wantOpen: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			page := &fakeHeadlessVerificationPage{}
			verificationBrowserNewPage = func(_ context.Context, target, profile string) (headlessVerificationPage, error) {
				if target != "https://verify.example.test/check" {
					t.Errorf("target = %q", target)
				}
				if strings.TrimSpace(profile) == "" {
					t.Error("empty temporary browser profile")
				}
				return page, test.launchErr
			}
			pending := &pendingVerification{done: make(chan struct{})}
			opened := make(chan string, 2)
			openVerificationBrowser("https://verify.example.test/check", pending, func(target string) { opened <- target })
			if test.finishSoon {
				close(pending.done)
			} else if test.launchErr == nil {
				select {
				case target := <-opened:
					if target != "https://verify.example.test/check" {
						t.Errorf("visible target = %q", target)
					}
				case <-time.After(2 * time.Second):
					t.Fatal("manual fallback deadline did not open a visible browser")
				}
				close(pending.done)
			} else {
				select {
				case target := <-opened:
					if target != "https://verify.example.test/check" {
						t.Errorf("visible target = %q", target)
					}
				case <-time.After(2 * time.Second):
					t.Fatal("missing browser did not open the visible fallback")
				}
			}

			deadline := time.After(5 * time.Second)
			for !page.isClosed() && test.launchErr == nil {
				select {
				case <-deadline:
					t.Fatal("hidden browser was not closed")
				case <-time.After(10 * time.Millisecond):
				}
			}
			select {
			case target := <-opened:
				if test.wantOpen == 0 {
					t.Fatalf("visible browser opened unnecessarily: %q", target)
				} else {
					t.Fatalf("visible browser opened twice: %q", target)
				}
			case <-time.After(100 * time.Millisecond):
			}
		})
	}
}

// A check that ends while its window is still launching must not leave the
// window behind, and exiting the app closes a hidden browser still at work.
func TestVerificationBrowsersNeverOutliveTheCheck(t *testing.T) {
	oldNewPage := verificationBrowserNewPage
	t.Cleanup(func() { verificationBrowserNewPage = oldNewPage })
	const target = "https://verify.example.test/late"

	verificationBrowserNewPage = func(context.Context, string, string) (headlessVerificationPage, error) {
		return nil, fmt.Errorf("no browser")
	}
	pending := &pendingVerification{done: make(chan struct{})}
	closed := make(chan struct{})
	openVerificationBrowser(target, pending, func(target string) {
		close(pending.done)
		CloseVisibleVerificationBrowser(target) // the check's own cleanup, too early
		activeVisibleVerification.Store(target, func() { close(closed) })
	})
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("the late window was left open")
	}

	page := &fakeHeadlessVerificationPage{}
	verificationBrowserNewPage = func(context.Context, string, string) (headlessVerificationPage, error) {
		return page, nil
	}
	hidden := &pendingVerification{done: make(chan struct{})}
	defer close(hidden.done)
	openVerificationBrowser(target, hidden, func(string) {})
	waitUntil(t, "the hidden browser to close on exit", func() bool {
		CloseVerificationBrowsers()
		return page.isClosed()
	})
}

func TestVerificationBrowserUsesTemporaryProfile(t *testing.T) {
	if os.Getenv("KAZOO_LIVE_BROWSER_TEST") != "1" {
		t.Skip("set KAZOO_LIVE_BROWSER_TEST=1 for the installed-browser smoke test")
	}
	if _, err := verificationBrowserPath(); err != nil {
		t.Skip(err)
	}
	oldLookPath := verificationBrowserLookPath
	if os.Getenv("KAZOO_TEST_EDGE") == "1" {
		verificationBrowserLookPath = func() (string, bool) {
			return `C:\Program Files (x86)\Microsoft\Edge\Application\msedge.exe`, true
		}
	}
	t.Cleanup(func() { verificationBrowserLookPath = oldLookPath })
	page, err := newHeadlessVerificationPage(context.Background(), "about:blank", filepath.Join(t.TempDir(), "profile"))
	if err != nil {
		t.Fatal(err)
	}
	if err := page.Close(); err != nil {
		t.Fatal(err)
	}
}

// A local HTTP challenge proves that the real headless browser executes the
// page and delivers the callback grant without the separate page poller.
func TestLiveHeadlessVerificationCallback(t *testing.T) {
	if os.Getenv("KAZOO_LIVE_BROWSER_TEST") != "1" {
		t.Skip("set KAZOO_LIVE_BROWSER_TEST=1 for the installed-browser smoke test")
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	grants, stop := serveSessionGrantCallback(listener, "state-test")
	defer stop()
	challenge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = fmt.Fprintf(w, `<!doctype html><meta http-equiv="refresh" content="0;url=http://%s/session-grant?state=state-test&grant=headless-grant">`, listener.Addr())
	}))
	defer challenge.Close()

	pending := &pendingVerification{done: make(chan struct{})}
	opened := make(chan string, 1)
	openVerificationBrowser(challenge.URL, pending, func(target string) { opened <- target })
	select {
	case grant := <-grants:
		if grant != "headless-grant" {
			t.Fatalf("grant = %q", grant)
		}
	case <-time.After(45 * time.Second):
		t.Fatal("hidden browser did not deliver the grant")
	}
	close(pending.done)
	select {
	case target := <-opened:
		t.Errorf("visible fallback opened after completion: %q", target)
	case <-time.After(250 * time.Millisecond):
	}
}
