package backend

// Run a download verification in a managed, hidden browser. The page's own
// Cloudflare Turnstile integration solves the check; Kazoo does not imitate
// mouse movements or use a third-party CAPTCHA solver. A visible browser
// remains available for challenges that need human interaction.

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/cdp"
	"github.com/go-rod/rod/lib/launcher"
	"github.com/go-rod/rod/lib/proto"
	"github.com/gorilla/websocket"
)

// rodWebSocket uses the maintained Gorilla client instead of Rod's minimal
// built-in handshake. Chrome/Edge 159 closes Rod's original connection
// immediately on this Windows installation.
type rodWebSocket struct{ conn *websocket.Conn }

func (ws *rodWebSocket) Send(data []byte) error {
	return ws.conn.WriteMessage(websocket.TextMessage, data)
}

func (ws *rodWebSocket) Read() ([]byte, error) {
	messageType, data, err := ws.conn.ReadMessage()
	if err == nil && messageType != websocket.TextMessage && messageType != websocket.BinaryMessage {
		return nil, fmt.Errorf("unexpected DevTools WebSocket message type %d", messageType)
	}
	return data, err
}

func connectVerificationBrowser(ctx context.Context, controlURL string) (*rod.Browser, error) {
	conn, _, err := websocket.DefaultDialer.DialContext(ctx, controlURL, nil)
	if err != nil {
		return nil, err
	}
	client := cdp.New().Logger(log.New(os.Stderr, "devtools ", 0)).Start(&rodWebSocket{conn: conn})
	browser := rod.New().NoDefaultDevice().Client(client).Context(ctx)
	if err := browser.Connect(); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return browser, nil
}

// Cloudflare occasionally needs more than a minute in a fresh headless
// profile. Give the automatic path time to finish before showing a window.
var automaticVerificationFallbackDelay = 90 * time.Second

var (
	verificationBrowserLookPath = launcher.LookPath
	verificationBrowserNewPage  = newHeadlessVerificationPage
)

type headlessVerificationPage interface {
	Close() error
}

// verificationBrowserPath prefers an installed Chrome or Edge. Rod's pinned
// Chromium is a fallback for machines with neither, not a required install.
func verificationBrowserPath() (string, error) {
	if runtime.GOOS == "windows" {
		for _, path := range []string{
			filepath.Join(os.Getenv("ProgramFiles(x86)"), `Microsoft\Edge\Application\msedge.exe`),
			filepath.Join(os.Getenv("ProgramFiles"), `Microsoft\Edge\Application\msedge.exe`),
		} {
			if _, err := os.Stat(path); err == nil {
				return path, nil
			}
		}
	}
	path, found := verificationBrowserLookPath()
	if !found {
		return "", fmt.Errorf("could not find Chrome, Edge, or Chromium")
	}
	return path, nil
}

func newHeadlessVerificationPage(ctx context.Context, target, profile string) (headlessVerificationPage, error) {
	browserCtx, cancel := context.WithCancel(ctx)
	startupCtx, startupCancel := context.WithTimeout(browserCtx, 40*time.Second)
	defer startupCancel()
	profile, err := filepath.Abs(profile)
	if err != nil {
		cancel()
		return nil, err
	}
	if err := os.MkdirAll(profile, 0700); err != nil {
		cancel()
		return nil, err
	}
	browserPath, err := verificationBrowserPath()
	if err != nil {
		cancel()
		return nil, err
	}
	controlURL, process, err := launchVerificationProcess(startupCtx, browserPath, profile)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("start hidden verification browser: %w", err)
	}
	// Only process startup needs the 40-second deadline. Keeping Rod's client
	// on startupCtx would cancel its WebSocket as soon as this function
	// returned (and again when the deadline elapsed), closing the challenge.
	browser, err := connectVerificationBrowser(browserCtx, controlURL)
	if err != nil {
		_ = process.Process.Kill()
		_, _ = process.Process.Wait()
		cancel()
		return nil, fmt.Errorf("connect to hidden verification browser: %w", err)
	}
	page, err := browser.Page(proto.TargetCreateTarget{URL: target})
	if err != nil {
		// A browser can recycle its initial tab while the automation client
		// attaches. A fresh tab is enough; do not make the user solve again.
		page, err = browser.Page(proto.TargetCreateTarget{URL: target})
	}
	if err != nil {
		_ = browser.Close()
		_ = process.Process.Kill()
		_, _ = process.Process.Wait()
		cancel()
		return nil, fmt.Errorf("open hidden verification page: %w", err)
	}
	return &managedVerificationPage{browser: browser.Context(browserCtx), page: page.Context(browserCtx), process: process, cancel: cancel}, nil
}

type managedVerificationPage struct {
	browser *rod.Browser
	page    *rod.Page
	process *exec.Cmd
	cancel  context.CancelFunc
}

func (p *managedVerificationPage) Close() error {
	// Closing the browser also stops the launcher and removes its temporary
	// resources. The per-verification profile is removed separately.
	err := p.browser.Close()
	_ = p.process.Process.Kill()
	_, _ = p.process.Process.Wait()
	p.cancel()
	return err
}

// openVerificationBrowser starts the automatic check immediately and opens
// the visible fallback once, only if the hidden check has not completed.
func openVerificationBrowser(target string, pending *pendingVerification, visible func(string)) {
	if visible == nil {
		return
	}
	profile, err := os.MkdirTemp("", "kazoo-verification-*")
	if err != nil {
		Dbgf("verification browser profile: %v; using visible browser\n", err)
		visible(target)
		return
	}
	ctx, cancel := context.WithCancel(ActiveDownloadContext())
	go func() {
		defer cancel()
		defer func() { _ = os.RemoveAll(profile) }()
		page, err := verificationBrowserNewPage(ctx, target, profile)
		if err != nil {
			Dbgf("automatic verification browser: %v; using visible browser\n", err)
			visible(target)
			return
		}
		defer page.Close()
		Dbgf("verification running in a hidden browser; no action needed unless a visible check opens\n")
		select {
		case <-pending.done:
			return
		case <-time.After(automaticVerificationFallbackDelay):
			Dbgf("hidden verification is taking longer; opening a visible browser for manual completion\n")
			visible(target)
		case <-ctx.Done():
		}
		// Keep the page alive while the challenge finishes. Done wins if the
		// visible fallback and hidden page complete at the same time.
		select {
		case <-pending.done:
		case <-ctx.Done():
		}
	}()
}
