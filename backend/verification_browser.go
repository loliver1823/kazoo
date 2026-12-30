package backend

// Run a download verification in a managed, hidden browser. The page's own
// Cloudflare Turnstile integration solves the check; Kazoo does not imitate
// mouse movements or use a third-party CAPTCHA solver. A visible browser
// remains available for challenges that need human interaction.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"sync"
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
	// No protocol logger: its messages carry the callback URL and its grant.
	client := cdp.New().Start(&rodWebSocket{conn: conn})
	browser := rod.New().NoDefaultDevice().Client(client).Context(ctx)
	if err := browser.Connect(); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return browser, nil
}

// The hidden check keeps running after this; the user is only asked as well.
// Every download waits for the check, so ask early.
var automaticVerificationFallbackDelay = 25 * time.Second

var (
	verificationBrowserLookPath = launcher.LookPath
	verificationBrowserNewPage  = newHeadlessVerificationPage
)

type headlessVerificationPage interface {
	Close() error
}

// checkStatusPage is a page that can say what the check shows under it.
type checkStatusPage interface {
	CheckStatus() string
}

// The page alone knows when the server refused a finished check.
var checkStatusPollInterval = 3 * time.Second

var checkRefusedPattern = regexp.MustCompile(`(?i)too many`)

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

func (p *managedVerificationPage) CheckStatus() string {
	result, err := p.page.Timeout(2 * time.Second).Eval(`() => (document.getElementById("status") || {}).textContent || ""`)
	if err != nil {
		return ""
	}
	return result.Value.Str()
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

// openVisibleVerificationBrowser uses a disposable Edge profile on Windows,
// so its fallback window never disturbs the user's everyday Chrome session.
// Only the process Kazoo starts is closed; unrelated Edge windows survive.
func openVisibleVerificationBrowser(target string) (func(), error) {
	if runtime.GOOS != "windows" {
		return nil, errors.New("isolated visible browser requires Windows")
	}
	profile, err := os.MkdirTemp("", "kazoo-visible-verification-*")
	if err != nil {
		return nil, err
	}
	browserPath, err := verificationBrowserPath()
	if err != nil {
		_ = os.RemoveAll(profile)
		return nil, err
	}
	port, err := freeVerificationPort()
	if err != nil {
		_ = os.RemoveAll(profile)
		return nil, err
	}
	process := exec.Command(browserPath,
		"--new-window",
		"--remote-debugging-address=127.0.0.1",
		fmt.Sprintf("--remote-debugging-port=%d", port),
		"--user-data-dir="+profile,
		"--no-first-run", "--no-default-browser-check", "--disable-sync",
		target,
	)
	if err := process.Start(); err != nil {
		_ = os.RemoveAll(profile)
		return nil, err
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			// Browser.Close gracefully closes its owned window; killing the
			// root process is the timeout/error fallback.
			client := &http.Client{Timeout: 3 * time.Second}
			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
			defer cancel()
			if controlURL, err := verificationControlURL(ctx, client, port); err == nil {
				if browser, err := connectVerificationBrowser(ctx, controlURL); err == nil {
					_ = browser.Close()
				}
			}
			_ = process.Process.Kill()
			_, _ = process.Process.Wait()
			_ = os.RemoveAll(profile)
		})
	}, nil
}

// OpenVisibleVerificationBrowser exposes the disposable fallback to the app.
// The returned closer is safe to call more than once.
func OpenVisibleVerificationBrowser(target string) (func(), error) {
	return openVisibleVerificationBrowser(target)
}

// activeVisibleVerification is process-wide because all signed-session
// backends share the same browser handlers.
var (
	activeVisibleVerification   sync.Map
	visibleVerificationLauncher = openVisibleVerificationBrowser
)

func installVisibleVerificationHandler(fallback func(string)) func(string) {
	if runtime.GOOS != "windows" {
		return fallback
	}
	return func(target string) {
		if old, ok := activeVisibleVerification.Swap(target, func() {}); ok {
			old.(func())()
		}
		closeBrowser, err := visibleVerificationLauncher(target)
		if err != nil {
			fallback(target)
			return
		}
		activeVisibleVerification.Store(target, closeBrowser)
		// Keep the application's logging/frontend notification and any
		// test fallback informed even though Edge opened successfully.
		fallback(target)
	}
}

// CloseVisibleVerificationBrowser closes the window associated with target.
// It is called after both successful and failed verification attempts.
func CloseVisibleVerificationBrowser(target string) {
	if value, ok := activeVisibleVerification.LoadAndDelete(target); ok {
		value.(func())()
	}
}

// BrowserVerificationTarget returns the URL that opened a visible fallback.
// The callback path includes it in the frontend verification event.
func BrowserVerificationTarget() string {
	target := ""
	activeVisibleVerification.Range(func(key, _ any) bool {
		target, _ = key.(string)
		return false
	})
	return target
}

// VerificationProcessID is included in diagnostics without exposing secrets.
func VerificationProcessID(process *exec.Cmd) string {
	if process == nil || process.Process == nil {
		return ""
	}
	return strconv.Itoa(process.Process.Pid)
}

// activeHiddenVerification holds the closers of running hidden browsers.
var activeHiddenVerification sync.Map

// CloseVerificationBrowsers closes every browser Kazoo started for a check.
// The app calls it on exit: Edge would otherwise outlive the process.
func CloseVerificationBrowsers() {
	for _, active := range []*sync.Map{&activeHiddenVerification, &activeVisibleVerification} {
		active.Range(func(key, _ any) bool {
			if value, ok := active.LoadAndDelete(key); ok {
				value.(func())()
			}
			return true
		})
	}
}

// openVerificationBrowser starts the automatic check immediately and opens
// the visible fallback once, only if the hidden check has not completed.
func openVerificationBrowser(target string, pending *pendingVerification, visible func(string)) {
	if visible == nil {
		return
	}
	// A check that ends while the window is still launching has already run
	// its close, so the window that appears afterwards is closed here.
	open := visible
	visible = func(target string) {
		open(target)
		select {
		case <-pending.done:
			CloseVisibleVerificationBrowser(target)
		default:
		}
	}
	if ChecksNeedAPerson.Load() {
		checkWanted.Store(false)
		visible(target)
		return
	}
	profile, err := os.MkdirTemp("", "kazoo-verification-*")
	if err != nil {
		Dbgf("verification browser profile: %v; using visible browser\n", err)
		visible(target)
		return
	}
	ctx, cancel := context.WithCancel(ActiveDownloadContext())
	newPage, fallbackDelay := verificationBrowserNewPage, automaticVerificationFallbackDelay
	if checkWanted.Swap(false) {
		fallbackDelay = 0
	}
	go func() {
		defer cancel()
		defer func() { _ = os.RemoveAll(profile) }()
		page, err := newPage(ctx, target, profile)
		if err != nil {
			Dbgf("automatic verification browser: %v; using visible browser\n", err)
			visible(target)
			return
		}
		closePage := sync.OnceFunc(func() {
			_ = page.Close()
			_ = os.RemoveAll(profile)
		})
		activeHiddenVerification.Store(profile, closePage)
		defer func() {
			activeHiddenVerification.Delete(profile)
			closePage()
		}()
		Dbgf("verification running in a hidden browser; no action needed unless a visible check opens\n")
		select {
		case <-pending.done:
			return
		case <-time.After(fallbackDelay):
			Dbgf("hidden verification is taking longer; opening a visible browser for manual completion\n")
			visible(target)
		case <-ctx.Done():
		}
		// Keep the page alive while the challenge finishes. Done wins if the
		// visible fallback and hidden page complete at the same time.
		status, readable := page.(checkStatusPage)
		ticker := time.NewTicker(checkStatusPollInterval)
		defer ticker.Stop()
		for {
			select {
			case <-pending.done:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
				if readable && checkRefusedPattern.MatchString(status.CheckStatus()) {
					pending.refuse(&checkRefusedError{wait: checkRefusedWait})
					readable = false
				}
			}
		}
	}()
}
