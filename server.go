package main

// Headless server mode: exposes a strict allowlist of App methods over HTTP +
// a WebSocket event stream, and serves the frontend with a shim that
// impersonates the Wails bridge.
//
// AUD-001 security model:
//   - A per-launch cryptographic secret bootstraps an HttpOnly session cookie.
//   - Every route — API, WebSocket, media, static — requires the cookie.
//   - Only methods in the explicit allowlist are callable; reflection is gone.
//   - Host and Origin are validated against loopback on every route.
//   - POST + application/json only on API; exact arity, strict JSON decoding.
//   - Handler panics are recovered and logged safely.
//   - The HTTP server has read-header, read, write, and idle timeouts and a
//     header size cap; API bodies are capped (AUD-021).
//   - Event sockets are capped in number, inbound frame size, and liveness
//     (ping/pong), and each has a bounded outbound queue so one slow client
//     cannot block broadcasting (AUD-020/AUD-021).
//   - File-read, updater, process-control, and filesystem-mutation methods
//     are excluded from the allowlist entirely.
//   - Methods that accept raw filesystem paths are removed; only library IDs
//     and configured roots are accepted.

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"mime"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"kazoo/backend"

	"github.com/gorilla/websocket"
)

// ---------------------------------------------------------------------------
// Launch secret + session cookie
// ---------------------------------------------------------------------------

const sessionCookieName = "kazoo_session"

// generateSecret produces a 32-byte (256-bit) hex-encoded random secret.
// If crypto/rand fails, the process exits rather than running unauthenticated.
func generateSecret() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		log.Fatalf("FATAL: cannot generate launch secret: %v", err)
	}
	return hex.EncodeToString(b)
}

// ---------------------------------------------------------------------------
// Event hub (WebSocket broadcast to all connected frontends)
// ---------------------------------------------------------------------------
//
// AUD-020: one slow or stalled browser must never delay delivery to the other
// clients or block the goroutine that emits the event (download workers, the
// library watcher, ...). Each connection owns a bounded outbound queue and a
// single writer goroutine — the only goroutine that writes data frames to
// that connection — which applies a write deadline to every frame.
// Broadcasting snapshots the client set under the hub mutex, releases it,
// and then enqueues without blocking. A client whose queue is full is a slow
// consumer and is disconnected; the browser shim reconnects automatically.

const (
	// wsSendQueueSize is how many frames may wait for one client before it
	// is treated as a slow consumer and disconnected.
	wsSendQueueSize = 256
	// wsWriteWait bounds every individual frame write.
	wsWriteWait = 5 * time.Second
	// AUD-021: a peer that answers no ping within wsPongWait is dead (sleep,
	// network loss, a socket held open without reading) and is dropped.
	// Browsers answer pings automatically.
	wsPongWait   = 60 * time.Second
	wsPingPeriod = 50 * time.Second // must be shorter than wsPongWait
	// wsMaxClients caps concurrent event sockets (one per open tab).
	wsMaxClients = 16
	// wsReadLimit caps inbound frames; the shim never sends any.
	wsReadLimit = 4096
)

// hubLimits holds the event hub's tunables. Production uses
// defaultHubLimits; tests shrink them to exercise slow-client paths quickly.
type hubLimits struct {
	sendQueue  int
	writeWait  time.Duration
	pongWait   time.Duration
	pingPeriod time.Duration
	maxClients int
}

func defaultHubLimits() hubLimits {
	return hubLimits{
		sendQueue:  wsSendQueueSize,
		writeWait:  wsWriteWait,
		pongWait:   wsPongWait,
		pingPeriod: wsPingPeriod,
		maxClients: wsMaxClients,
	}
}

type eventHub struct {
	limits hubLimits

	mu       sync.Mutex
	clients  map[*wsClient]struct{}
	reserved int  // slots claimed by handshakes in progress
	closed   bool // set by closeAll at shutdown; no new clients
}

// wsClient is one connected event socket.
type wsClient struct {
	hub  *eventHub
	conn *websocket.Conn
	// device is the paired device on a home server; 0 for a browser tab.
	device int64
	send chan []byte   // bounded outbound queue, drained only by writeLoop
	done chan struct{} // closed exactly once, by close()
	once sync.Once
}

func newEventHub(limits hubLimits) *eventHub {
	return &eventHub{limits: limits, clients: map[*wsClient]struct{}{}}
}

// serveHub is the hub of the most recently built serve handler. It is read
// by App.emit from arbitrary goroutines, so it is an atomic pointer.
var serveHub atomic.Pointer[eventHub]

func serveBroadcast(name string, data ...interface{}) {
	hub := serveHub.Load()
	if hub == nil {
		return
	}
	payload, err := json.Marshal(map[string]interface{}{"name": name, "data": data})
	if err != nil {
		return
	}
	hub.broadcast(payload)
}

// broadcast enqueues payload for every client without blocking. The hub
// mutex is held only while copying the client set, never during I/O.
func (h *eventHub) broadcast(payload []byte) {
	h.deliver(payload, func(*wsClient) bool { return true })
}

// sendTo delivers an event to one device only: the answer to something that
// device asked for, which would be wrong on anyone else's screen.
func (h *eventHub) sendTo(device int64, name string, data ...interface{}) {
	payload, err := json.Marshal(map[string]interface{}{"name": name, "data": data})
	if err != nil {
		return
	}
	h.deliver(payload, func(c *wsClient) bool { return c.device == device })
}

// closeDevice disconnects a device that is no longer allowed in.
func (h *eventHub) closeDevice(device int64) {
	h.mu.Lock()
	var gone []*wsClient
	for c := range h.clients {
		if c.device == device {
			gone = append(gone, c)
		}
	}
	h.mu.Unlock()
	for _, c := range gone {
		c.close()
	}
}

func (h *eventHub) deliver(payload []byte, to func(*wsClient) bool) {
	h.mu.Lock()
	snapshot := make([]*wsClient, 0, len(h.clients))
	for c := range h.clients {
		if to(c) {
			snapshot = append(snapshot, c)
		}
	}
	h.mu.Unlock()

	for _, c := range snapshot {
		select {
		case c.send <- payload:
		case <-c.done:
			// Already disconnecting; nothing to deliver.
		default:
			backend.Dbgf("serve: disconnecting slow event client (queue of %d full)\n", cap(c.send))
			c.close()
		}
	}
}

// reserve claims a connection slot before the WebSocket handshake so the
// client cap holds under concurrent handshakes. A successful reservation is
// consumed by register or returned with release.
func (h *eventHub) reserve() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed || len(h.clients)+h.reserved >= h.limits.maxClients {
		return false
	}
	h.reserved++
	return true
}

func (h *eventHub) release() {
	h.mu.Lock()
	h.reserved--
	h.mu.Unlock()
}

// register turns a reservation into a connected client and starts its
// writer and reader goroutines.
func (h *eventHub) register(conn *websocket.Conn) *wsClient {
	return h.registerDevice(conn, 0)
}

func (h *eventHub) registerDevice(conn *websocket.Conn, device int64) *wsClient {
	c := &wsClient{
		hub:    h,
		conn:   conn,
		device: device,
		send:   make(chan []byte, h.limits.sendQueue),
		done:   make(chan struct{}),
	}
	h.mu.Lock()
	h.reserved--
	if h.closed {
		// The server began shutting down during this handshake.
		h.mu.Unlock()
		_ = conn.WriteControl(websocket.CloseMessage,
			websocket.FormatCloseMessage(websocket.CloseGoingAway, "server stopped"),
			time.Now().Add(time.Second))
		conn.Close()
		return nil
	}
	h.clients[c] = struct{}{}
	h.mu.Unlock()
	go c.writeLoop()
	go c.readLoop()
	return c
}

func (h *eventHub) remove(c *wsClient) {
	h.mu.Lock()
	delete(h.clients, c)
	h.mu.Unlock()
}

// closeAll is called when serve mode shuts down (net/http's Shutdown does
// not track hijacked connections). It refuses new clients and sends every
// connected one a "going away" close frame, which tells the browser shim
// the server stopped on purpose, then disconnects it.
func (h *eventHub) closeAll() {
	h.mu.Lock()
	h.closed = true
	snapshot := make([]*wsClient, 0, len(h.clients))
	for c := range h.clients {
		snapshot = append(snapshot, c)
	}
	h.mu.Unlock()

	msg := websocket.FormatCloseMessage(websocket.CloseGoingAway, "server stopped")
	deadline := time.Now().Add(time.Second) // one shared bound for all clients
	for _, c := range snapshot {
		_ = c.conn.WriteControl(websocket.CloseMessage, msg, deadline)
		c.close()
	}
}

// clientCount reports the number of registered event sockets.
func (h *eventHub) clientCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.clients)
}

// close disconnects the client. Safe to call from any goroutine, any number
// of times. Closing the connection unblocks a writer stuck in a write and
// the reader stuck in a read.
func (c *wsClient) close() {
	c.once.Do(func() {
		close(c.done)
		c.conn.Close()
		c.hub.remove(c)
	})
}

// writeLoop is the only goroutine that writes data frames and pings to the
// connection, so writes are serialized per connection without a shared lock.
func (c *wsClient) writeLoop() {
	ping := time.NewTicker(c.hub.limits.pingPeriod)
	defer ping.Stop()
	defer c.close()
	for {
		select {
		case msg := <-c.send:
			c.conn.SetWriteDeadline(time.Now().Add(c.hub.limits.writeWait))
			if err := c.conn.WriteMessage(websocket.TextMessage, msg); err != nil {
				return
			}
		case <-ping.C:
			if err := c.conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(c.hub.limits.writeWait)); err != nil {
				return
			}
		case <-c.done:
			return
		}
	}
}

// readLoop discards inbound frames (the shim sends none), enforces the
// inbound frame size limit, and drops peers that stop answering pings.
func (c *wsClient) readLoop() {
	defer c.close()
	pongWait := c.hub.limits.pongWait
	c.conn.SetReadLimit(wsReadLimit)
	c.conn.SetReadDeadline(time.Now().Add(pongWait))
	c.conn.SetPongHandler(func(string) error {
		return c.conn.SetReadDeadline(time.Now().Add(pongWait))
	})
	for {
		if _, _, err := c.conn.ReadMessage(); err != nil {
			return
		}
	}
}

// ---------------------------------------------------------------------------
// Host / Origin validation
// ---------------------------------------------------------------------------

func isLoopbackHost(host string) bool {
	h := host
	// Try SplitHostPort first. It fails on bare IPs (no port), which is
	// fine — we fall through to parse them as-is. It also fails on
	// malformed strings like ":::bad", which we reject.
	if strings.Contains(h, ":") {
		parsed, _, err := net.SplitHostPort(host)
		if err == nil {
			h = parsed
		}
		// If SplitHostPort fails, h might be a bare IPv6 like "::1".
		// Try to parse it directly below.
	}
	h = strings.ToLower(strings.TrimSpace(h))
	if h == "" {
		return false // empty host → reject (`:8899` binds all interfaces)
	}
	// Strip brackets for IPv6 comparison.
	stripped := strings.Trim(h, "[]")
	switch stripped {
	case "127.0.0.1", "localhost":
		return true
	}
	if ip := net.ParseIP(stripped); ip != nil {
		return ip.IsLoopback()
	}
	return false
}

// validateOrigin checks that the Origin header, when present, matches the
// bound server authority exactly (scheme + host + port). Cookies are not
// port-scoped, so a page served from another localhost port would send the
// session cookie; comparing the full authority prevents that.
func validateOrigin(r *http.Request, boundAuthority string) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true // same-origin or non-browser
	}
	// Parse origin: scheme://host[:port]
	o := origin
	scheme := "http"
	if idx := strings.Index(o, "://"); idx >= 0 {
		scheme = strings.ToLower(o[:idx])
		o = o[idx+3:]
	}
	// Only HTTP from our exact authority is accepted.
	if scheme != "http" {
		return false
	}
	// o is now host[:port]. Must match boundAuthority exactly (case-folded).
	return strings.EqualFold(o, boundAuthority)
}

// ---------------------------------------------------------------------------
// Limits and timeouts
// ---------------------------------------------------------------------------

const maxRequestBody = 16 * 1024 * 1024

const (
	httpReadHeaderTimeout = 10 * time.Second
	httpReadTimeout       = 60 * time.Second
	httpWriteTimeout      = 5 * time.Minute
	httpIdleTimeout       = 120 * time.Second
	// httpMaxHeaderBytes caps request line + headers (net/http's default is
	// 1 MiB). The browser sends one session cookie; 64 KiB is ample.
	httpMaxHeaderBytes = 64 << 10
)

// newServeHTTPServer returns the serve-mode http.Server with every resource
// limit applied. StartServe and the slow-client tests share it.
func newServeHTTPServer(authority string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              authority,
		Handler:           handler,
		ReadHeaderTimeout: httpReadHeaderTimeout,
		ReadTimeout:       httpReadTimeout,
		WriteTimeout:      httpWriteTimeout,
		IdleTimeout:       httpIdleTimeout,
		MaxHeaderBytes:    httpMaxHeaderBytes,
	}
}

// ---------------------------------------------------------------------------
// Global middleware: Host validation + cookie authentication
// ---------------------------------------------------------------------------

// serveConfig carries the immutable state shared across all serve-mode handlers.
// Passing this instead of individual arguments means the middleware, API, and
// WebSocket handlers all validate against the same authority.
type serveConfig struct {
	sessionToken   string // cookie value
	boundAuthority string // e.g. "127.0.0.1:8899"
}

// ---------------------------------------------------------------------------
// Server-authoritative roots
// ---------------------------------------------------------------------------
//
// In serve mode, the set of trusted filesystem roots is determined at server
// startup and cannot be expanded by the browser client. A caller-supplied
// path (e.g. a new library folder, a download OutputDir, or a settings
// downloadPath) is only accepted if it is already contained by one of these
// roots. This prevents a compromised or hostile frontend from manufacturing
// trusted roots through SaveSettings → EnsureLibraryFolder.
//
// Roots are:
//   1. The application data directory (~/.spindle).
//   2. Every library folder that was registered at launch time.
//   3. The downloadPath that was configured at launch time.
//   4. The default music path (~/Music or KAZOO_DEFAULT_MUSIC_DIR),
//      supporting installs where HOME/.spindle and the music
//      directory are separate paths.
//
// In desktop mode (Wails), all paths are accepted — the user controls
// the filesystem via native dialogs.

// buildAuthorityRoots captures the current library folders, download path,
// and default music path as the immutable authority set for serve mode.
// Returns a defensively copied slice. Each caller gets its own copy —
// constructing a second handler does not mutate the first handler's roots.
func buildAuthorityRoots() []string {
	var roots []string
	// App data dir is always trusted.
	if appDir, err := backend.GetAppDir(); err == nil {
		roots = append(roots, backend.ResolveForContainment(appDir))
	}
	// Current library folders.
	if folders, err := backend.GetLibraryFolders(); err == nil {
		for _, f := range folders {
			roots = append(roots, backend.ResolveForContainment(f.Path))
		}
	}
	// Current download path from settings.
	if cfg, err := backend.LoadConfigSettings(); err == nil && cfg != nil {
		if dp, ok := cfg["downloadPath"].(string); ok && strings.TrimSpace(dp) != "" {
			roots = append(roots, backend.ResolveForContainment(dp))
		}
	}
	// Default music path — supports clean installs where no downloadPath
	// is configured yet.
	if defMusic := backend.GetDefaultMusicPath(); defMusic != "" && filepath.IsAbs(defMusic) {
		roots = append(roots, backend.ResolveForContainment(defMusic))
	}
	return roots
}

// pathValidator creates a validation function bound to a frozen copy of the
// given roots. The returned function is safe for concurrent use and cannot
// be affected by later calls to buildAuthorityRoots.
type pathValidatorFunc func(string) error

func pathValidator(roots []string) pathValidatorFunc {
	frozen := make([]string, len(roots))
	copy(frozen, roots)
	return func(path string) error {
		p := strings.TrimSpace(path)
		if p == "" || p == "." || !filepath.IsAbs(p) {
			return &argError{"path must be an absolute path"}
		}
		resolved := backend.ResolveForContainment(p)
		for _, root := range frozen {
			if backend.IsContainedIn(root, resolved) {
				return nil
			}
		}
		return &argError{"path is outside server-authoritative roots"}
	}
}

// validateRelativePath rejects RelativePath values that are absolute or contain
// traversal components (".."). The RelativePath is expected to be a simple
// subdirectory relative to the validated outputDir.
func validateRelativePath(rel string) error {
	if rel == "" {
		return nil
	}
	if filepath.IsAbs(rel) {
		return &argError{"relative_path must not be absolute"}
	}
	cleaned := filepath.Clean(rel)
	if cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
		return &argError{"relative_path must not escape the output directory"}
	}
	return nil
}

func authMiddleware(cfg serveConfig, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Panic recovery on every route.
		defer func() {
			if p := recover(); p != nil {
				backend.Dbgf("serve panic on %s: %v\n", r.URL.Path, p)
				http.Error(w, "internal error", http.StatusInternalServerError)
			}
		}()

		// Host must match the bound authority exactly. Checking only
		// "is loopback" allows DNS rebinding; comparing the full
		// host:port prevents it and matches what Origin validation does.
		if !strings.EqualFold(r.Host, cfg.boundAuthority) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}

		// The /auth endpoint is the only unauthenticated route: it
		// exchanges the one-time launch secret for a session cookie.
		if r.URL.Path == "/auth" {
			return // handled separately before this middleware
		}

		// Every other route requires the session cookie.
		cookie, err := r.Cookie(sessionCookieName)
		if err != nil || subtle.ConstantTimeCompare([]byte(cookie.Value), []byte(cfg.sessionToken)) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}

		next.ServeHTTP(w, r)
	})
}

// ---------------------------------------------------------------------------
// API allowlist
// ---------------------------------------------------------------------------

type apiHandler func(rawArgs []json.RawMessage) (interface{}, error)

func (a *App) buildAPIAllowlist(validatePath pathValidatorFunc) map[string]apiHandler {
	// The allowlist IS the security boundary. Every method the frontend
	// legitimately calls is here with its exact argument types.
	//
	// EXCLUDED (security):
	//   ApplyUpdate, CheckForUpdate — replacing the running binary stays with the desktop app
	//   Quit, StartServe — process control
	//   ReadTextFile, ReadFileAsBase64, ReadImageAsBase64 — arbitrary file read
	//   OpenFolder, OpenConfigFolder — process launch
	//   RenameFileTo, RenameFilesByMetadata — arbitrary rename
	//   ListDirectoryFiles, ListAudioFilesInDir — arbitrary directory listing
	//   GetFileSizes — arbitrary stat
	//   CreateM3U8File, CreateLogFile — arbitrary file creation
	//   SaveSpectrumImage — arbitrary file write
	//   DownloadFFmpeg, InstallFFmpegWithBrew — binary installation
	//   GetConfigPath, GetFontsPath, GetBrewPath — path disclosure
	//   SelectAudioFiles, SelectLyricsFiles, SelectLyricsFolder, SelectImageVideo — native dialogs
	//
	// EXCLUDED (raw filesystem paths from caller):
	//   ReadFileMetadata, DecodeAudioForAnalysis — accept arbitrary paths
	//   GetImageInfo — accepts arbitrary path
	//   ConvertAudio, ResampleAudio — accept arbitrary input/output paths
	//
	// DISABLED (serve mode not supported):
	//   SelectFolder, SelectFile — native dialogs; return error in serve mode
	//
	// NON-FILESYSTEM path-bearing fields (no containment needed):
	//   RemoveLibraryFolder(path string) — deletes a row from library_folders
	//     in SQLite by exact path match. It cannot expand the serve-mode trust
	//     boundary because authoritative roots are immutable per handler.
	//   SkipDownloadItem(itemID, filePath string) — sets the status of a
	//     download queue item; the filePath is stored in queue state but is not
	//     used for filesystem access in this call path.
	//
	// Adding a method here is a security decision. Review before adding.

	return map[string]apiHandler{
		// ── SEARCH / STREAMING ──────────────────────────────────────────
		"SearchSpotify": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 SpotifySearchRequest
			if err := strictUnmarshal(args, &a0); err != nil {
				return nil, err
			}
			return a.SearchSpotify(a0)
		}),
		"SearchSpotifyByType": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 SpotifySearchByTypeRequest
			if err := strictUnmarshal(args, &a0); err != nil {
				return nil, err
			}
			return a.SearchSpotifyByType(a0)
		}),
		"GetSpotifyMetadata": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 SpotifyMetadataRequest
			if err := strictUnmarshal(args, &a0); err != nil {
				return nil, err
			}
			return a.GetSpotifyMetadata(a0)
		}),
		"GetStreamingURLs": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0, a1 string
			if err := strictUnmarshal(args, &a0, &a1); err != nil {
				return nil, err
			}
			return a.GetStreamingURLs(a0, a1)
		}),
		"SearchQobuzArtists": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := strictUnmarshal(args, &a0); err != nil {
				return nil, err
			}
			return a.SearchQobuzArtists(a0)
		}),
		"SearchQobuzTracks": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := strictUnmarshal(args, &a0); err != nil {
				return nil, err
			}
			return a.SearchQobuzTracks(a0)
		}),
		"GetQobuzArtistDiscography": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := strictUnmarshal(args, &a0); err != nil {
				return nil, err
			}
			return a.GetQobuzArtistDiscography(a0)
		}),
		"CheckTrackAvailability": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := strictUnmarshal(args, &a0); err != nil {
				return nil, err
			}
			return a.CheckTrackAvailability(a0)
		}),
		"GetTrackISRC": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := strictUnmarshal(args, &a0); err != nil {
				return nil, err
			}
			return a.GetTrackISRC(a0), nil
		}),
		"GetPreviewURL": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := strictUnmarshal(args, &a0); err != nil {
				return nil, err
			}
			return a.GetPreviewURL(a0)
		}),
		"GetBestTrackQuality": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := strictUnmarshal(args, &a0); err != nil {
				return nil, err
			}
			return a.GetBestTrackQuality(a0)
		}),
		"GetBestTrackQualities": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 []backend.QualityRequest
			if err := strictUnmarshal(args, &a0); err != nil {
				return nil, err
			}
			return a.GetBestTrackQualities(a0)
		}),
		"GetBestAlbumQualitiesByID": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 []string
			if err := strictUnmarshal(args, &a0); err != nil {
				return nil, err
			}
			return a.GetBestAlbumQualitiesByID(a0)
		}),
		"MaterializeAlbumRef": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			var a1 int64
			if err := strictUnmarshal(args, &a0, &a1); err != nil {
				return nil, err
			}
			return a.MaterializeAlbumRef(a0, a1)
		}),

		// ── DOWNLOAD QUEUE ──────────────────────────────────────────────
		"DownloadTrack": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 DownloadRequest
			if err := strictUnmarshal(args, &a0); err != nil {
				return nil, err
			}
			// OutputDir must be an absolute path under an authoritative root.
			// Empty or "." is replaced with the configured download path.
			a0.OutputDir = resolveServeOutputDir(a0.OutputDir, a.serveDownloadPath())
			if err := validatePath(a0.OutputDir); err != nil {
				return nil, err
			}
			// Validate the FINAL effective path after sanitization — the same
			// transform DownloadTrack applies (it adds no folders itself).
			effectiveDir := backend.SanitizeFolderPath(a0.OutputDir)
			if err := validatePath(effectiveDir); err != nil {
				return nil, err
			}
			return a.DownloadTrack(a0)
		}),
		"EnqueueDownload": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 backend.DownloadItem
			if err := strictUnmarshal(args, &a0); err != nil {
				return nil, err
			}
			return a.EnqueueDownload(a0), nil
		}),
		"AddToDownloadQueue": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0, a1, a2, a3 string
			if err := strictUnmarshal(args, &a0, &a1, &a2, &a3); err != nil {
				return nil, err
			}
			return a.AddToDownloadQueue(a0, a1, a2, a3), nil
		}),
		"GetDownloadProgress": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			if err := strictArity(args, 0); err != nil {
				return nil, err
			}
			return a.GetDownloadProgress(), nil
		}),
		"GetDownloadQueue": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			if err := strictArity(args, 0); err != nil {
				return nil, err
			}
			return a.GetDownloadQueue(), nil
		}),
		"GetDownloadQueueChanges": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var known string
			if err := strictUnmarshal(args, &known); err != nil {
				return nil, err
			}
			return a.GetDownloadQueueChanges(known), nil
		}),
		"GetDownloadQueueCounts": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			if err := strictArity(args, 0); err != nil {
				return nil, err
			}
			return a.GetDownloadQueueCounts(), nil
		}),
		"ClearCompletedDownloads": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			if err := strictArity(args, 0); err != nil {
				return nil, err
			}
			return nil, a.ClearCompletedDownloads()
		}),
		"ClearAllDownloads": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			if err := strictArity(args, 0); err != nil {
				return nil, err
			}
			return nil, a.ClearAllDownloads()
		}),
		"SetQueuePaused": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 bool
			if err := strictUnmarshal(args, &a0); err != nil {
				return nil, err
			}
			a.SetQueuePaused(a0)
			return nil, nil
		}),
		"RemoveDownloadItems": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 []string
			if err := strictUnmarshal(args, &a0); err != nil {
				return nil, err
			}
			return nil, a.RemoveDownloadItems(a0)
		}),
		"RequeueDownloadItems": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 []string
			if err := strictUnmarshal(args, &a0); err != nil {
				return nil, err
			}
			return nil, a.RequeueDownloadItems(a0)
		}),
		"GetQueueItemStatus": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := strictUnmarshal(args, &a0); err != nil {
				return nil, err
			}
			return a.GetQueueItemStatus(a0), nil
		}),
		"MarkDownloadItemFailed": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0, a1 string
			if err := strictUnmarshal(args, &a0, &a1); err != nil {
				return nil, err
			}
			a.MarkDownloadItemFailed(a0, a1)
			return nil, nil
		}),
		"CancelAllQueuedItems": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			if err := strictArity(args, 0); err != nil {
				return nil, err
			}
			a.CancelAllQueuedItems()
			return nil, nil
		}),
		"ForceStopDownloads": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			if err := strictArity(args, 0); err != nil {
				return nil, err
			}
			a.ForceStopDownloads()
			return nil, nil
		}),
		"ExportFailedDownloads": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			if err := strictArity(args, 0); err != nil {
				return nil, err
			}
			return a.ExportFailedDownloads()
		}),
		"SkipDownloadItem": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0, a1 string
			if err := strictUnmarshal(args, &a0, &a1); err != nil {
				return nil, err
			}
			a.SkipDownloadItem(a0, a1)
			return nil, nil
		}),
		"GetPendingVerification": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			if err := strictArity(args, 0); err != nil {
				return nil, err
			}
			return a.GetPendingVerification(), nil
		}),
		"StartVerification": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			if err := strictArity(args, 0); err != nil {
				return nil, err
			}
			a.StartVerification()
			return nil, nil
		}),
		// A pasted verification grant only ever goes to the verification
		// server's exchange endpoint; it touches no file or process.
		"SubmitVerificationGrant": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := strictUnmarshal(args, &a0); err != nil {
				return nil, err
			}
			return nil, a.SubmitVerificationGrant(a0)
		}),
		"CheckFilesExistence": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0, a1 string
			var a2 []CheckFileExistenceRequest
			if err := strictUnmarshal(args, &a0, &a1, &a2); err != nil {
				return nil, err
			}
			// Validate both directory inputs.
			if a0 != "" {
				if err := validatePath(a0); err != nil {
					return nil, err
				}
			}
			if a1 != "" {
				if err := validatePath(a1); err != nil {
					return nil, err
				}
			}
			// Validate every track's RelativePath — reject absolute paths,
			// traversal escaping outputDir, and symlink-resolved escapes.
			for i, t := range a2 {
				if err := validateRelativePath(t.RelativePath); err != nil {
					return nil, &argError{fmt.Sprintf("tracks[%d].relative_path: %s", i, err.Error())}
				}
				// Nonempty RelativePath with empty outputDir would join to
				// a relative path — reject before os.Stat can resolve it.
				if t.RelativePath != "" && a0 == "" {
					return nil, &argError{fmt.Sprintf("tracks[%d].relative_path: output_dir is required when relative_path is set", i)}
				}
				// Validate the final joined directory through the per-handler
				// validator. This catches symlinks/junctions beneath outputDir
				// that resolve outside the authoritative roots.
				if t.RelativePath != "" && a0 != "" {
					joined := filepath.Join(a0, t.RelativePath)
					if err := validatePath(joined); err != nil {
						return nil, &argError{fmt.Sprintf("tracks[%d].relative_path: effective path %s", i, err.Error())}
					}
				}
			}
			return a.CheckFilesExistence(a0, a1, a2), nil
		}),

		// ── LIBRARY (SQLite catalog — no raw filesystem paths) ──────────
		"ScanLibraryFolder": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := strictUnmarshal(args, &a0); err != nil {
				return nil, err
			}
			if err := validatePath(a0); err != nil {
				return nil, err
			}
			return a.ScanLibraryFolder(a0)
		}),
		"EnsureLibraryFolder": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := strictUnmarshal(args, &a0); err != nil {
				return nil, err
			}
			if err := validatePath(a0); err != nil {
				return nil, err
			}
			return a.EnsureLibraryFolder(a0)
		}),
		"RescanLibrary": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			if err := strictArity(args, 0); err != nil {
				return nil, err
			}
			return a.RescanLibrary()
		}),
		"RescanLibraryQuiet": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			if err := strictArity(args, 0); err != nil {
				return nil, err
			}
			return a.RescanLibraryQuiet()
		}),
		"GetLibraryTracks": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 backend.LibraryQuery
			if err := strictUnmarshal(args, &a0); err != nil {
				return nil, err
			}
			return a.GetLibraryTracks(a0)
		}),
		"GetLibraryTracksByIDs": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 []int64
			if err := strictUnmarshal(args, &a0); err != nil {
				return nil, err
			}
			return a.GetLibraryTracksByIDs(a0)
		}),
		"GetLibraryFacets": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			var a1 bool
			if err := strictUnmarshal(args, &a0, &a1); err != nil {
				return nil, err
			}
			return a.GetLibraryFacets(a0, a1)
		}),
		"GetLibraryStats": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 bool
			if err := strictUnmarshal(args, &a0); err != nil {
				return nil, err
			}
			return a.GetLibraryStats(a0)
		}),
		"GetSavedTrackIDs": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			if err := strictArity(args, 0); err != nil {
				return nil, err
			}
			return a.GetSavedTrackIDs()
		}),
		"SetTracksSaved": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 []int64
			var a1 bool
			if err := strictUnmarshal(args, &a0, &a1); err != nil {
				return nil, err
			}
			return nil, a.SetTracksSaved(a0, a1)
		}),
		"SetLibraryRating": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 int64
			var a1 int
			if err := strictUnmarshal(args, &a0, &a1); err != nil {
				return nil, err
			}
			return nil, a.SetLibraryRating(a0, a1)
		}),
		"RemoveMissingLibraryTracks": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			if err := strictArity(args, 0); err != nil {
				return nil, err
			}
			return a.RemoveMissingLibraryTracks()
		}),
		"GetLibraryAlbums": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0, a1 string
			var a2, a3 bool
			if err := strictUnmarshal(args, &a0, &a1, &a2, &a3); err != nil {
				return nil, err
			}
			return a.GetLibraryAlbums(a0, a1, a2, a3)
		}),
		"GetAlbumTracks": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := strictUnmarshal(args, &a0); err != nil {
				return nil, err
			}
			return a.GetAlbumTracks(a0)
		}),
		"GetLibraryArtistsList": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0, a1 string
			var a2, a3 bool
			if err := strictUnmarshal(args, &a0, &a1, &a2, &a3); err != nil {
				return nil, err
			}
			return a.GetLibraryArtistsList(a0, a1, a2, a3)
		}),
		"GetLibraryAlbumArtists": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0, a1 string
			var a2, a3 bool
			if err := strictUnmarshal(args, &a0, &a1, &a2, &a3); err != nil {
				return nil, err
			}
			return a.GetLibraryAlbumArtists(a0, a1, a2, a3)
		}),
		"GetArtistReleases": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0, a1 string
			var a2 bool
			if err := strictUnmarshal(args, &a0, &a1, &a2); err != nil {
				return nil, err
			}
			return a.GetArtistReleases(a0, a1, a2)
		}),
		"GetArtistAlbums": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := strictUnmarshal(args, &a0); err != nil {
				return nil, err
			}
			return a.GetArtistAlbums(a0)
		}),
		"GetLibraryFolders": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			if err := strictArity(args, 0); err != nil {
				return nil, err
			}
			return a.GetLibraryFolders()
		}),
		"RemoveLibraryFolder": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := strictUnmarshal(args, &a0); err != nil {
				return nil, err
			}
			return a.RemoveLibraryFolder(a0)
		}),
		"DeleteLibraryTracks": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 []int64
			if err := strictUnmarshal(args, &a0); err != nil {
				return nil, err
			}
			return a.DeleteLibraryTracks(a0)
		}),
		"DeleteAlbumRefs": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := strictUnmarshal(args, &a0); err != nil {
				return nil, err
			}
			return nil, a.DeleteAlbumRefs(a0)
		}),
		"RefreshTrackMetadata": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 []int64
			if err := strictUnmarshal(args, &a0); err != nil {
				return nil, err
			}
			return a.RefreshTrackMetadata(a0)
		}),
		"GetTrackDetails": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 int64
			if err := strictUnmarshal(args, &a0); err != nil {
				return nil, err
			}
			return a.GetTrackDetails(a0)
		}),
		"FindLibraryArtistName": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := strictUnmarshal(args, &a0); err != nil {
				return nil, err
			}
			return a.FindLibraryArtistName(a0)
		}),
		"FindLibraryAlbum": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0, a1 string
			if err := strictUnmarshal(args, &a0, &a1); err != nil {
				return nil, err
			}
			return a.FindLibraryAlbum(a0, a1)
		}),
		"TrackIDsForAlbums": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 []string
			if err := strictUnmarshal(args, &a0); err != nil {
				return nil, err
			}
			return a.TrackIDsForAlbums(a0)
		}),
		"TrackIDsForArtists": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 []string
			if err := strictUnmarshal(args, &a0); err != nil {
				return nil, err
			}
			return a.TrackIDsForArtists(a0)
		}),

		// ── METADATA (by library ID, not raw path) ──────────────────────
		"GetEmbeddedCover": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			// Accepts a library path — validated by the library DB lookup.
			var a0 string
			if err := strictUnmarshal(args, &a0); err != nil {
				return nil, err
			}
			if err := validatePath(a0); err != nil {
				return nil, err
			}
			return a.GetEmbeddedCover(a0)
		}),
		"GetTrackCredits": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := strictUnmarshal(args, &a0); err != nil {
				return nil, err
			}
			if err := validatePath(a0); err != nil {
				return nil, err
			}
			return a.GetTrackCredits(a0)
		}),
		"GetEditableMetadata": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := strictUnmarshal(args, &a0); err != nil {
				return nil, err
			}
			if err := validatePath(a0); err != nil {
				return nil, err
			}
			return a.GetEditableMetadata(a0)
		}),
		"WriteTrackMetadata": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 backend.TrackMeta
			if err := strictUnmarshal(args, &a0); err != nil {
				return nil, err
			}
			if err := validatePath(a0.Path); err != nil {
				return nil, err
			}
			return nil, a.WriteTrackMetadata(a0)
		}),
		"WriteBulkTrackMetadata": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 []int64
			var a1 backend.BulkMeta
			if err := strictUnmarshal(args, &a0, &a1); err != nil {
				return nil, err
			}
			return a.WriteBulkTrackMetadata(a0, a1)
		}),
		"GetCommonMetadata": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 []int64
			if err := strictUnmarshal(args, &a0); err != nil {
				return nil, err
			}
			return a.GetCommonMetadata(a0)
		}),
		"EmbedCoverFromSource": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 []int64
			var a1 string
			if err := strictUnmarshal(args, &a0, &a1); err != nil {
				return nil, err
			}
			// If source is a local path (not a URL), validate containment.
			if a1 != "" && !strings.HasPrefix(a1, "http://") && !strings.HasPrefix(a1, "https://") {
				if err := validatePath(a1); err != nil {
					return nil, err
				}
			}
			return a.EmbedCoverFromSource(a0, a1)
		}),
		"PreviewRenameFiles": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 []string
			var a1 string
			if err := strictUnmarshal(args, &a0, &a1); err != nil {
				return nil, err
			}
			for _, p := range a0 {
				if err := validatePath(p); err != nil {
					return nil, err
				}
			}
			return a.PreviewRenameFiles(a0, a1), nil
		}),
		"ReadEmbeddedLyrics": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := strictUnmarshal(args, &a0); err != nil {
				return nil, err
			}
			if err := validatePath(a0); err != nil {
				return nil, err
			}
			return a.ReadEmbeddedLyrics(a0)
		}),
		"ExtractLyricsToLRC": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			var a1 bool
			if err := strictUnmarshal(args, &a0, &a1); err != nil {
				return nil, err
			}
			if err := validatePath(a0); err != nil {
				return nil, err
			}
			return a.ExtractLyricsToLRC(a0, a1)
		}),
		"GetFlacInfoBatch": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 []string
			if err := strictUnmarshal(args, &a0); err != nil {
				return nil, err
			}
			// AUD-027: each path costs an ffprobe process; cap the batch.
			if len(a0) > backend.MaxAudioBatchInputs {
				return nil, &argError{fmt.Sprintf("too many paths (%d); the maximum is %d", len(a0), backend.MaxAudioBatchInputs)}
			}
			for _, p := range a0 {
				if err := validatePath(p); err != nil {
					return nil, err
				}
			}
			return a.GetFlacInfoBatch(a0), nil
		}),

		// ── ARTIST ──────────────────────────────────────────────────────
		"GetArtistMeta": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := strictUnmarshal(args, &a0); err != nil {
				return nil, err
			}
			return a.GetArtistMeta(a0)
		}),
		"WriteArtistMetadata": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0, a1, a2 string
			var a3 []string
			if err := strictUnmarshal(args, &a0, &a1, &a2, &a3); err != nil {
				return nil, err
			}
			return a.WriteArtistMetadata(a0, a1, a2, a3)
		}),
		"GetArtistImage": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := strictUnmarshal(args, &a0); err != nil {
				return nil, err
			}
			return a.GetArtistImage(a0)
		}),
		"SetArtistImage": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0, a1 string
			if err := strictUnmarshal(args, &a0, &a1); err != nil {
				return nil, err
			}
			// If source is a local path (not a URL), validate containment.
			if a1 != "" && !strings.HasPrefix(a1, "http://") && !strings.HasPrefix(a1, "https://") {
				if err := validatePath(a1); err != nil {
					return nil, err
				}
			}
			return nil, a.SetArtistImage(a0, a1)
		}),
		"GetArtistBanner": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := strictUnmarshal(args, &a0); err != nil {
				return nil, err
			}
			return a.GetArtistBanner(a0)
		}),
		"SetArtistBanner": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0, a1 string
			if err := strictUnmarshal(args, &a0, &a1); err != nil {
				return nil, err
			}
			// If source is a local path (not a URL), validate containment.
			if a1 != "" && !strings.HasPrefix(a1, "http://") && !strings.HasPrefix(a1, "https://") {
				if err := validatePath(a1); err != nil {
					return nil, err
				}
			}
			return nil, a.SetArtistBanner(a0, a1)
		}),
		"SetArtistBio": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0, a1 string
			if err := strictUnmarshal(args, &a0, &a1); err != nil {
				return nil, err
			}
			return nil, a.SetArtistBio(a0, a1)
		}),
		"PurgeArtistArt": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := strictUnmarshal(args, &a0); err != nil {
				return nil, err
			}
			a.PurgeArtistArt(a0)
			return nil, nil
		}),
		"EnrichLibraryArtist": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := strictUnmarshal(args, &a0); err != nil {
				return nil, err
			}
			return a.EnrichLibraryArtist(a0)
		}),
		"SetArtistSpotifyMatch": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0, a1 string
			if err := strictUnmarshal(args, &a0, &a1); err != nil {
				return nil, err
			}
			return a.SetArtistSpotifyMatch(a0, a1)
		}),
		"SetArtistMatch": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0, a1, a2 string
			if err := strictUnmarshal(args, &a0, &a1, &a2); err != nil {
				return nil, err
			}
			return a.SetArtistMatch(a0, a1, a2)
		}),
		"SearchArtistMatchCandidates": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := strictUnmarshal(args, &a0); err != nil {
				return nil, err
			}
			return a.SearchArtistMatchCandidates(a0)
		}),
		"GetArtistArtCandidates": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := strictUnmarshal(args, &a0); err != nil {
				return nil, err
			}
			return a.GetArtistArtCandidates(a0)
		}),
		"GetAlbumArtCandidates": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0, a1 string
			if err := strictUnmarshal(args, &a0, &a1); err != nil {
				return nil, err
			}
			return a.GetAlbumArtCandidates(a0, a1)
		}),
		"RefreshArtistMetadata": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := strictUnmarshal(args, &a0); err != nil {
				return nil, err
			}
			return a.RefreshArtistMetadata(a0)
		}),
		"LockArtistFields": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			var a1 []string
			if err := strictUnmarshal(args, &a0, &a1); err != nil {
				return nil, err
			}
			return nil, a.LockArtistFields(a0, a1)
		}),
		"UnlockArtistFields": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := strictUnmarshal(args, &a0); err != nil {
				return nil, err
			}
			return nil, a.UnlockArtistFields(a0)
		}),
		"GetArtistLocks": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := strictUnmarshal(args, &a0); err != nil {
				return nil, err
			}
			return a.GetArtistLocks(a0)
		}),
		"ListArtistsNeedingEnrichment": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			if err := strictArity(args, 0); err != nil {
				return nil, err
			}
			return a.ListArtistsNeedingEnrichment()
		}),
		"GetArtistTopTracks": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := strictUnmarshal(args, &a0); err != nil {
				return nil, err
			}
			return a.GetArtistTopTracks(a0)
		}),
		"GetArtistCatalog": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			var a1 bool
			if err := strictUnmarshal(args, &a0, &a1); err != nil {
				return nil, err
			}
			return a.GetArtistCatalog(a0, a1)
		}),
		"LinkOnlineArtist": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0, a1 string
			if err := strictUnmarshal(args, &a0, &a1); err != nil {
				return nil, err
			}
			return a.LinkOnlineArtist(a0, a1)
		}),
		"MatchOnline": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 backend.OnlineMatchRequest
			if err := strictUnmarshal(args, &a0); err != nil {
				return nil, err
			}
			return a.MatchOnline(a0)
		}),

		// ── PLAYLISTS ───────────────────────────────────────────────────
		"CreatePlaylist": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := strictUnmarshal(args, &a0); err != nil {
				return nil, err
			}
			return a.CreatePlaylist(a0)
		}),
		"GetPlaylists": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			if err := strictArity(args, 0); err != nil {
				return nil, err
			}
			return a.GetPlaylists()
		}),
		"RenamePlaylist": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 int64
			var a1 string
			if err := strictUnmarshal(args, &a0, &a1); err != nil {
				return nil, err
			}
			return nil, a.RenamePlaylist(a0, a1)
		}),
		"DeletePlaylist": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 int64
			if err := strictUnmarshal(args, &a0); err != nil {
				return nil, err
			}
			return nil, a.DeletePlaylist(a0)
		}),
		"AddTracksToPlaylist": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 int64
			var a1 []int64
			if err := strictUnmarshal(args, &a0, &a1); err != nil {
				return nil, err
			}
			return a.AddTracksToPlaylist(a0, a1)
		}),
		"RemoveTrackFromPlaylist": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0, a1 int64
			if err := strictUnmarshal(args, &a0, &a1); err != nil {
				return nil, err
			}
			return nil, a.RemoveTrackFromPlaylist(a0, a1)
		}),
		"GetPlaylistTracks": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 int64
			if err := strictUnmarshal(args, &a0); err != nil {
				return nil, err
			}
			return a.GetPlaylistTracks(a0)
		}),

		// ── SPOTIFY SYNC ────────────────────────────────────────────────
		"MatchSpotifyPlaylist": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := strictUnmarshal(args, &a0); err != nil {
				return nil, err
			}
			return a.MatchSpotifyPlaylist(a0)
		}),
		"SyncSpotifyPlaylist": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := strictUnmarshal(args, &a0); err != nil {
				return nil, err
			}
			return a.SyncSpotifyPlaylist(a0)
		}),
		"OpenSpotifyPlaylist": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := strictUnmarshal(args, &a0); err != nil {
				return nil, err
			}
			return a.OpenSpotifyPlaylist(a0)
		}),
		"SetPlaylistSynced": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 int64
			var a1 bool
			if err := strictUnmarshal(args, &a0, &a1); err != nil {
				return nil, err
			}
			return nil, a.SetPlaylistSynced(a0, a1)
		}),
		"ListSyncedPlaylists": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			if err := strictArity(args, 0); err != nil {
				return nil, err
			}
			return a.ListSyncedPlaylists()
		}),
		"GetSyncedPlaylistDetail": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 int64
			if err := strictUnmarshal(args, &a0); err != nil {
				return nil, err
			}
			return a.GetSyncedPlaylistDetail(a0)
		}),
		"ResyncSyncedPlaylist": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 int64
			if err := strictUnmarshal(args, &a0); err != nil {
				return nil, err
			}
			return a.ResyncSyncedPlaylist(a0)
		}),
		"RemoveSyncedPlaylist": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 int64
			if err := strictUnmarshal(args, &a0); err != nil {
				return nil, err
			}
			return nil, a.RemoveSyncedPlaylist(a0)
		}),
		"SetTrackMatch": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			var a1 int64
			if err := strictUnmarshal(args, &a0, &a1); err != nil {
				return nil, err
			}
			return nil, a.SetTrackMatch(a0, a1)
		}),
		"SearchSpotifyProfiles": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := strictUnmarshal(args, &a0); err != nil {
				return nil, err
			}
			return a.SearchSpotifyProfiles(a0)
		}),
		"GetUserPlaylists": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := strictUnmarshal(args, &a0); err != nil {
				return nil, err
			}
			return a.GetUserPlaylists(a0)
		}),
		"GetArtistSpotifyPlaylists": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := strictUnmarshal(args, &a0); err != nil {
				return nil, err
			}
			return a.GetArtistSpotifyPlaylists(a0)
		}),

		// ── LYRICS / COVERS ─────────────────────────────────────────────
		"DownloadLyrics": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 LyricsDownloadRequest
			if err := strictUnmarshal(args, &a0); err != nil {
				return nil, err
			}
			a0.OutputDir = resolveServeOutputDir(a0.OutputDir, a.serveDownloadPath())
			if err := validatePath(a0.OutputDir); err != nil {
				return nil, err
			}
			return a.DownloadLyrics(a0)
		}),
		"DownloadLyricsForFile": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0, a1, a2, a3, a4 string
			if err := strictUnmarshal(args, &a0, &a1, &a2, &a3, &a4); err != nil {
				return nil, err
			}
			if err := validatePath(a0); err != nil {
				return nil, err
			}
			return a.DownloadLyricsForFile(a0, a1, a2, a3, a4)
		}),
		"DownloadCover": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 CoverDownloadRequest
			if err := strictUnmarshal(args, &a0); err != nil {
				return nil, err
			}
			a0.OutputDir = resolveServeOutputDir(a0.OutputDir, a.serveDownloadPath())
			if err := validatePath(a0.OutputDir); err != nil {
				return nil, err
			}
			return a.DownloadCover(a0)
		}),
		"DownloadHeader": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 HeaderDownloadRequest
			if err := strictUnmarshal(args, &a0); err != nil {
				return nil, err
			}
			a0.OutputDir = resolveServeOutputDir(a0.OutputDir, a.serveDownloadPath())
			if err := validatePath(a0.OutputDir); err != nil {
				return nil, err
			}
			return a.DownloadHeader(a0)
		}),
		"DownloadGalleryImage": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 GalleryImageDownloadRequest
			if err := strictUnmarshal(args, &a0); err != nil {
				return nil, err
			}
			a0.OutputDir = resolveServeOutputDir(a0.OutputDir, a.serveDownloadPath())
			if err := validatePath(a0.OutputDir); err != nil {
				return nil, err
			}
			return a.DownloadGalleryImage(a0)
		}),
		"DownloadAvatar": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 AvatarDownloadRequest
			if err := strictUnmarshal(args, &a0); err != nil {
				return nil, err
			}
			a0.OutputDir = resolveServeOutputDir(a0.OutputDir, a.serveDownloadPath())
			if err := validatePath(a0.OutputDir); err != nil {
				return nil, err
			}
			return a.DownloadAvatar(a0)
		}),
		"SaveLyrics": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0, a1 string
			if err := strictUnmarshal(args, &a0, &a1); err != nil {
				return nil, err
			}
			if err := validatePath(a0); err != nil {
				return nil, err
			}
			return a.SaveLyrics(a0, a1)
		}),
		// ScanLyricsFolder removed: accepts arbitrary directory paths.

		// ── HISTORY ─────────────────────────────────────────────────────
		"GetDownloadHistory": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			if err := strictArity(args, 0); err != nil {
				return nil, err
			}
			return a.GetDownloadHistory()
		}),
		"ClearDownloadHistory": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			if err := strictArity(args, 0); err != nil {
				return nil, err
			}
			return nil, a.ClearDownloadHistory()
		}),
		"DeleteDownloadHistoryItem": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := strictUnmarshal(args, &a0); err != nil {
				return nil, err
			}
			return nil, a.DeleteDownloadHistoryItem(a0)
		}),
		"GetFetchHistory": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			if err := strictArity(args, 0); err != nil {
				return nil, err
			}
			return a.GetFetchHistory()
		}),
		"AddFetchHistory": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 backend.FetchHistoryItem
			if err := strictUnmarshal(args, &a0); err != nil {
				return nil, err
			}
			return nil, a.AddFetchHistory(a0)
		}),
		"ClearFetchHistory": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			if err := strictArity(args, 0); err != nil {
				return nil, err
			}
			return nil, a.ClearFetchHistory()
		}),
		"DeleteFetchHistoryItem": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := strictUnmarshal(args, &a0); err != nil {
				return nil, err
			}
			return nil, a.DeleteFetchHistoryItem(a0)
		}),
		"ClearFetchHistoryByType": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := strictUnmarshal(args, &a0); err != nil {
				return nil, err
			}
			return nil, a.ClearFetchHistoryByType(a0)
		}),
		"GetRecentFetches": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			if err := strictArity(args, 0); err != nil {
				return nil, err
			}
			return a.GetRecentFetches()
		}),
		"SaveRecentFetches": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := strictUnmarshal(args, &a0); err != nil {
				return nil, err
			}
			return nil, a.SaveRecentFetches(a0)
		}),

		// ── SETTINGS ────────────────────────────────────────────────────
		"SaveSettings": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 map[string]interface{}
			if err := strictUnmarshal(args, &a0); err != nil {
				return nil, err
			}
			// In serve mode, validate path-bearing settings fields against
			// authoritative roots. A caller cannot establish an arbitrary
			// downloadPath to manufacture a new trusted root.
			if dp, ok := a0["downloadPath"].(string); ok && strings.TrimSpace(dp) != "" {
				if err := validatePath(dp); err != nil {
					return nil, &argError{"downloadPath: " + err.Error()}
				}
			}
			return nil, a.SaveSettings(a0)
		}),
		"LoadSettings": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			if err := strictArity(args, 0); err != nil {
				return nil, err
			}
			return a.LoadSettings()
		}),
		"SaveFonts": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 []map[string]interface{}
			if err := strictUnmarshal(args, &a0); err != nil {
				return nil, err
			}
			return nil, a.SaveFonts(a0)
		}),
		"LoadFonts": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			if err := strictArity(args, 0); err != nil {
				return nil, err
			}
			return a.LoadFonts()
		}),
		"GetDefaults": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			if err := strictArity(args, 0); err != nil {
				return nil, err
			}
			return a.GetDefaults(), nil
		}),

		// ── STATUS ──────────────────────────────────────────────────────
		"GetAppVersion": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			if err := strictArity(args, 0); err != nil {
				return nil, err
			}
			return a.GetAppVersion(), nil
		}),
		"GetCurrentIPInfo": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			if err := strictArity(args, 0); err != nil {
				return nil, err
			}
			return a.GetCurrentIPInfo()
		}),
		"CheckAPIStatus": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0, a1 string
			if err := strictUnmarshal(args, &a0, &a1); err != nil {
				return nil, err
			}
			return a.CheckAPIStatus(a0, a1), nil
		}),
		"CheckAPIStatusReport": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0, a1 string
			if err := strictUnmarshal(args, &a0, &a1); err != nil {
				return nil, err
			}
			return a.CheckAPIStatusReport(a0, a1), nil
		}),
		"FetchKazooStatusPayload": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := strictUnmarshal(args, &a0); err != nil {
				return nil, err
			}
			return a.FetchKazooStatusPayload(a0)
		}),
		"CheckCustomTidalAPI": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := strictUnmarshal(args, &a0); err != nil {
				return nil, err
			}
			return a.CheckCustomTidalAPI(a0), nil
		}),
		"CheckCustomQobuzAPI": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := strictUnmarshal(args, &a0); err != nil {
				return nil, err
			}
			return a.CheckCustomQobuzAPI(a0), nil
		}),
		"LogStatusConsole": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0, a1 string
			if err := strictUnmarshal(args, &a0, &a1); err != nil {
				return nil, err
			}
			a.LogStatusConsole(a0, a1)
			return nil, nil
		}),
		"IsFFmpegInstalled": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			if err := strictArity(args, 0); err != nil {
				return nil, err
			}
			return a.IsFFmpegInstalled()
		}),
		"IsFFprobeInstalled": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			if err := strictArity(args, 0); err != nil {
				return nil, err
			}
			return a.IsFFprobeInstalled()
		}),
		"CheckFFmpegInstalled": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			if err := strictArity(args, 0); err != nil {
				return nil, err
			}
			return a.CheckFFmpegInstalled()
		}),
		"IsBrewFFmpegInstalled": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			if err := strictArity(args, 0); err != nil {
				return nil, err
			}
			return a.IsBrewFFmpegInstalled()
		}),

		// ── AUDIO (by library track ID) ─────────────────────────────────
		"GetTrackWaveform": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 int64
			if err := strictUnmarshal(args, &a0); err != nil {
				return nil, err
			}
			return a.GetTrackWaveform(a0)
		}),
		"GetTrackAudioInfo": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 int64
			if err := strictUnmarshal(args, &a0); err != nil {
				return nil, err
			}
			return a.GetTrackAudioInfo(a0)
		}),

		// ── GENRE ───────────────────────────────────────────────────────
		"AuditLibraryGenres": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			if err := strictArity(args, 0); err != nil {
				return nil, err
			}
			return a.AuditLibraryGenres()
		}),
		"ReconcileLibraryGenres": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			if err := strictArity(args, 0); err != nil {
				return nil, err
			}
			return a.ReconcileLibraryGenres()
		}),
		"RepairLibraryGenres": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := strictUnmarshal(args, &a0); err != nil {
				return nil, err
			}
			return a.RepairLibraryGenres(a0)
		}),

		// ── DISABLED IN SERVE MODE ──────────────────────────────────────
		// These return deliberate errors rather than 404 so the UI can show
		// "not supported in browser mode" instead of a generic failure.
		"SelectFolder": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			if err := strictArity(args, 0); err != nil {
				return nil, err
			}
			return "", fmt.Errorf("folder selection is not available in browser mode")
		}),
		"SelectFile": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			if err := strictArity(args, 0); err != nil {
				return nil, err
			}
			return "", fmt.Errorf("file selection is not available in browser mode")
		}),
		"CheckForUpdate": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			if err := strictArity(args, 0); err != nil {
				return nil, err
			}
			return nil, fmt.Errorf("updates are disabled in browser mode; install them from the desktop app")
		}),
		"ApplyUpdate": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			if err := strictArity(args, 0); err != nil {
				return nil, err
			}
			return nil, fmt.Errorf("updates are disabled in browser mode; install them from the desktop app")
		}),
		"DownloadFFmpeg": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			if err := strictArity(args, 0); err != nil {
				return nil, err
			}
			return nil, fmt.Errorf("FFmpeg installation is disabled in browser mode; install it from the desktop app")
		}),
		"OrganizeLibraryFolders": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			if err := strictArity(args, 0); err != nil {
				return nil, err
			}
			return a.OrganizeLibraryFolders()
		}),
		"PreviewLibraryOrganize": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			var a0 int
			if err := strictUnmarshal(args, &a0); err != nil {
				return nil, err
			}
			return a.PreviewLibraryOrganize(a0)
		}),

		// ── SERVE-MODE CAPABILITY QUERY ─────────────────────────────────
		// The frontend queries this to gate controls/pages that are
		// unavailable in serve mode.
		"GetServeCapabilities": apiWrap(func(args []json.RawMessage) (interface{}, error) {
			if err := strictArity(args, 0); err != nil {
				return nil, err
			}
			return serveCapabilities, nil
		}),
	}
}

// serveCapabilities is the static map of features the serve-mode frontend
// should enable or disable. The frontend reads this once on load and hides
// controls for anything marked false.
var serveCapabilities = map[string]bool{
	"selfUpdate":     false, // AUD-002: no signed manifests
	"ffmpegInstall":  false, // AUD-002: no pinned hashes
	"nativeDialogs":  false, // no OS file/folder pickers
	"folderOpen":     false, // no shell open
	"audioConvert":   false, // accepts raw paths
	"audioResample":  false, // accepts raw paths
	"audioAnalysis":  false, // accepts raw paths
	"fileRename":     false, // accepts raw paths
	"m3uExport":      false, // accepts raw paths
	"logExport":      false, // accepts raw paths
	"spectrumSave":   false, // accepts raw paths
	"lyricsFolder":   false, // scans arbitrary dirs
	"imageSelection": false, // native dialog
}

// apiWrap is a pass-through that exists only to make the allowlist map
// entries syntactically uniform.
func apiWrap(fn apiHandler) apiHandler { return fn }

// resolveServeOutputDir resolves an empty or "." output directory to the
// configured download path. An explicit non-empty, non-"." input is returned
// unchanged. Used by DownloadTrack and all other download handlers.
func resolveServeOutputDir(input, configuredPath string) string {
	if input == "" || input == "." {
		return configuredPath
	}
	return input
}

// serveDownloadPath returns the configured download path from settings.
// Used as a safe default when a request omits OutputDir.
func (a *App) serveDownloadPath() string {
	if m, err := a.LoadSettings(); err == nil && m != nil {
		if dp, ok := m["downloadPath"].(string); ok && strings.TrimSpace(dp) != "" {
			return dp
		}
	}
	return ""
}

// ---------------------------------------------------------------------------
// Strict argument decoding
// ---------------------------------------------------------------------------

// strictUnmarshal deserializes a JSON array into exactly the given targets.
// Exact arity is required: too few or too many array elements are errors.
// Each element is decoded with DisallowUnknownFields so extra object keys
// are rejected rather than silently ignored.
// strictArity checks that a zero-arg call was actually called with zero args.
func strictArity(args []json.RawMessage, expected int) error {
	if len(args) != expected {
		return &argError{fmt.Sprintf("expected %d argument(s), got %d", expected, len(args))}
	}
	return nil
}

func strictUnmarshal(args []json.RawMessage, targets ...interface{}) error {
	if len(args) != len(targets) {
		return &argError{fmt.Sprintf("expected %d argument(s), got %d", len(targets), len(args))}
	}
	for i, target := range targets {
		dec := json.NewDecoder(strings.NewReader(string(args[i])))
		dec.DisallowUnknownFields()
		if err := dec.Decode(target); err != nil {
			return &argError{fmt.Sprintf("arg %d: %v", i, err)}
		}
		// Reject trailing data after the value.
		if dec.More() {
			return &argError{fmt.Sprintf("arg %d: trailing data after value", i)}
		}
	}
	return nil
}

// argError distinguishes caller-input errors (400) from internal errors (500).
type argError struct{ msg string }

func (e *argError) Error() string { return e.msg }

// ---------------------------------------------------------------------------
// API request handler
// ---------------------------------------------------------------------------

func (a *App) serveAPI(allowlist map[string]apiHandler, cfg serveConfig) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// Origin must match bound authority exactly.
		if r.Method == http.MethodPost && !validateOrigin(r, cfg.boundAuthority) {
			http.Error(w, "forbidden origin", http.StatusForbidden)
			return
		}
		serveAPICall(w, r, allowlist)
	}
}

// serveAPICall runs one POST /api/<Method> call against an allowlist. The
// caller has already authenticated the request and checked its origin.
func serveAPICall(w http.ResponseWriter, r *http.Request, allowlist map[string]apiHandler) {
	// POST only.
	if r.Method != http.MethodPost {
		http.Error(w, "POST required", http.StatusMethodNotAllowed)
		return
	}

	// Content-Type: exact media type check via mime.ParseMediaType.
	ct := r.Header.Get("Content-Type")
	mediaType, _, _ := mime.ParseMediaType(ct)
	if mediaType != "application/json" {
		http.Error(w, "Content-Type must be application/json", http.StatusUnsupportedMediaType)
		return
	}

	// Method allowlist.
	name := strings.TrimPrefix(r.URL.Path, "/api/")
	handler, ok := allowlist[name]
	if !ok {
		http.Error(w, fmt.Sprintf("unknown method %q", name), http.StatusNotFound)
		return
	}

	// Body limit.
	body := http.MaxBytesReader(w, r.Body, maxRequestBody)
	defer body.Close()
	raw, err := io.ReadAll(body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			http.Error(w, "request too large", http.StatusRequestEntityTooLarge)
		} else {
			// Truncated or too-slow body (ReadTimeout).
			http.Error(w, "failed to read request body", http.StatusBadRequest)
		}
		return
	}

	var rawArgs []json.RawMessage
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &rawArgs); err != nil {
			http.Error(w, "bad arguments: "+err.Error(), http.StatusBadRequest)
			return
		}
	}

	result, err := handler(rawArgs)
	if err != nil {
		if _, isArg := err.(*argError); isArg {
			http.Error(w, err.Error(), http.StatusBadRequest)
		} else {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(result)
}

// ---------------------------------------------------------------------------
// WebSocket events handler
// ---------------------------------------------------------------------------

func (a *App) serveEvents(cfg serveConfig, hub *eventHub) http.HandlerFunc {
	upgrader := websocket.Upgrader{
		CheckOrigin: func(r *http.Request) bool {
			return validateOrigin(r, cfg.boundAuthority)
		},
	}

	return func(w http.ResponseWriter, r *http.Request) {
		// AUD-021: cap concurrent event sockets before upgrading.
		if !hub.reserve() {
			http.Error(w, "too many event connections", http.StatusServiceUnavailable)
			return
		}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			hub.release()
			return
		}
		hub.register(conn)
	}
}

// ---------------------------------------------------------------------------
// StartServe
// ---------------------------------------------------------------------------

// serveResult is returned by buildServeHandler so StartServe and tests can
// access the launch secret and handler without reimplementing construction.
type serveResult struct {
	Handler      http.Handler
	LaunchSecret string
	Authority    string
	hub          *eventHub
}

// buildServeHandler constructs the complete serve-mode HTTP handler with all
// authentication, routing, and security middleware. Both StartServe and
// integration tests use this — there is no test-only reimplementation.
func (a *App) buildServeHandler(authority string) (*serveResult, error) {
	return a.buildServeHandlerWithLimits(authority, defaultHubLimits())
}

// buildServeHandlerWithLimits is buildServeHandler with explicit event-hub
// limits. Production always passes defaultHubLimits(); tests shrink the
// limits so slow-client behavior can be exercised in milliseconds.
func (a *App) buildServeHandlerWithLimits(authority string, limits hubLimits) (*serveResult, error) {
	sessionToken := generateSecret()
	launchSecret := generateSecret()
	hub := newEventHub(limits)
	serveHub.Store(hub)

	// Capture the current library folders, download path, and default music
	// path as the immutable set of trusted roots for serve mode. Each handler
	// gets its own frozen copy — constructing a second handler never changes
	// the first handler's policy.
	roots := buildAuthorityRoots()
	validate := pathValidator(roots)

	allowlist := a.buildAPIAllowlist(validate)

	dist, err := fs.Sub(assets, "frontend/dist")
	if err != nil {
		return nil, err
	}
	indexHTML, err := fs.ReadFile(dist, "index.html")
	if err != nil {
		return nil, err
	}
	patched := strings.Replace(string(indexHTML), "<head>", `<head><script src="/wails-shim.js"></script>`, 1)

	cfg := serveConfig{
		sessionToken:   sessionToken,
		boundAuthority: authority,
	}

	// Inner mux: all routes behind authentication.
	inner := http.NewServeMux()
	inner.HandleFunc("/api/", a.serveAPI(allowlist, cfg))
	inner.HandleFunc("/events", a.serveEvents(cfg, hub))
	inner.HandleFunc("/wails-shim.js", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/javascript")
		w.Header().Set("Cache-Control", "no-store")
		w.Write([]byte(wailsShimJS))
	})
	media := backend.MediaHTTPHandler()
	inner.Handle("/media/", media)
	// Wrap /cover to validate the path query parameter against the
	// per-handler immutable roots rather than the live DB state.
	inner.HandleFunc("/cover", func(w http.ResponseWriter, r *http.Request) {
		if path := r.URL.Query().Get("path"); path != "" {
			if err := validate(path); err != nil {
				http.Error(w, "path is outside the library", http.StatusForbidden)
				return
			}
		}
		media.ServeHTTP(w, r)
	})
	inner.Handle("/artistart", media)
	fileServer := http.FileServer(http.FS(dist))
	inner.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" || r.URL.Path == "/index.html" {
			w.Header().Set("Content-Type", "text/html")
			w.Header().Set("Cache-Control", "no-store")
			w.Write([]byte(patched))
			return
		}
		fileServer.ServeHTTP(w, r)
	})

	// Outer mux: /auth is the only unauthenticated route.
	outer := http.NewServeMux()

	// One-time bootstrap: exchange the launch secret for a session cookie.
	secretUsed := false
	var secretMu sync.Mutex
	outer.HandleFunc("/auth", func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if p := recover(); p != nil {
				backend.Dbgf("serve /auth panic: %v\n", p)
				http.Error(w, "internal error", http.StatusInternalServerError)
			}
		}()
		if !strings.EqualFold(r.Host, authority) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		secret := r.URL.Query().Get("secret")
		if secret == "" {
			http.Error(w, "secret required", http.StatusBadRequest)
			return
		}
		secretMu.Lock()
		used := secretUsed
		if subtle.ConstantTimeCompare([]byte(secret), []byte(launchSecret)) == 1 && !used {
			secretUsed = true
		}
		secretMu.Unlock()
		if used || subtle.ConstantTimeCompare([]byte(secret), []byte(launchSecret)) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		http.SetCookie(w, &http.Cookie{
			Name:     sessionCookieName,
			Value:    sessionToken,
			Path:     "/",
			HttpOnly: true,
			SameSite: http.SameSiteStrictMode,
		})
		http.Redirect(w, r, "/", http.StatusSeeOther)
	})

	outer.Handle("/", authMiddleware(cfg, inner))

	return &serveResult{
		Handler:      outer,
		LaunchSecret: launchSecret,
		Authority:    authority,
		hub:          hub,
	}, nil
}

// StartServe blocks, serving the full app on addr.
func (a *App) StartServe(addr string) error {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("invalid bind address %q: %w", addr, err)
	}
	if host == "" {
		return fmt.Errorf("empty host in %q binds all interfaces; specify 127.0.0.1 or [::1]", addr)
	}
	if !isLoopbackHost(host) {
		return fmt.Errorf("serve mode only binds to loopback addresses; got %q", addr)
	}

	authority := net.JoinHostPort(host, port)
	result, err := a.buildServeHandler(authority)
	if err != nil {
		return err
	}

	server := newServeHTTPServer(authority, result.Handler)
	ln, err := net.Listen("tcp", authority)
	if err != nil {
		return err
	}

	backend.Dbgf("serve mode listening on %s\n", addr)
	// The launch secret appears on exactly one structured line; the serving
	// line must never contain it.
	for _, line := range serveStatusLines(result.LaunchSecret, authority) {
		fmt.Println(line)
	}

	// AUD-030: serve mode is stopped by its operator, never by a browser.
	// Ctrl+C (os.Interrupt) and SIGTERM — which Windows also delivers when
	// the console window is closed or the session ends — shut down
	// gracefully.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return runServe(ctx, server, ln, result.hub, a.shutdown)
}

// serveShutdownTimeout bounds how long in-flight requests may run once
// serve mode is stopping. Windows allows about 5 s after a console close.
const serveShutdownTimeout = 4 * time.Second

// runServe serves on ln until ctx is cancelled, then shuts down gracefully:
// it stops accepting connections, tells every event socket the server is
// going away (the browser shows that the server stopped), waits up to
// serveShutdownTimeout for in-flight requests, and finally runs onShutdown
// (app.shutdown, which closes the databases — the serve-mode counterpart of
// Wails' OnShutdown). A clean shutdown returns nil.
func runServe(ctx context.Context, srv *http.Server, ln net.Listener, hub *eventHub, onShutdown func(context.Context)) error {
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(ln) }()

	select {
	case err := <-serveErr:
		return err // the listener failed; nothing was shut down
	case <-ctx.Done():
	}

	backend.Dbgf("serve mode: shutting down\n")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), serveShutdownTimeout)
	defer cancel()
	hub.closeAll()
	err := srv.Shutdown(shutdownCtx)
	if err != nil {
		// In-flight requests outlived the grace period; cut them off.
		srv.Close()
	}
	if serr := <-serveErr; serr != nil && !errors.Is(serr, http.ErrServerClosed) && err == nil {
		err = serr
	}
	if onShutdown != nil {
		onShutdown(shutdownCtx)
	}
	return err
}

// ---------------------------------------------------------------------------
// Wails shim — no secrets; the cookie authenticates automatically
// ---------------------------------------------------------------------------

// serveStatusLines returns the lines printed to stdout at startup. The
// secret line is first; no other line may contain the secret. Factored out
// so tests can assert this without capturing stdout.
func serveStatusLines(secret, authority string) []string {
	return []string{
		"KAZOO_SECRET=" + secret,
		"Kazoo serving on http://" + authority,
	}
}

const wailsShimJS = `(function () {
  // Signal to the frontend that this is serve mode, not the Wails desktop.
  window.__kazoo_serve_mode = true;

  var call = function (m, args) {
    return fetch('/api/' + m, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      credentials: 'same-origin',
      body: JSON.stringify(args),
    }).then(function (r) {
      return r.text().then(function (t) {
        if (!r.ok) throw new Error(t || (m + ' failed: HTTP ' + r.status));
        return t ? JSON.parse(t) : null;
      });
    });
  };
  var appProxy = new Proxy({}, {
    get: function (_, m) {
      if (typeof m !== 'string') return undefined;
      return function () { return call(m, Array.prototype.slice.call(arguments)); };
    },
  });
  window.go = { main: { App: appProxy } };

  var listeners = {};
  window.runtime = {
    EventsOn: function (name, cb) {
      (listeners[name] = listeners[name] || []).push(cb);
      return function () {
        listeners[name] = (listeners[name] || []).filter(function (f) { return f !== cb; });
      };
    },
    EventsOnMultiple: function (name, cb, maxCallbacks) {
      var remaining = typeof maxCallbacks === 'number' ? maxCallbacks : -1;
      var off = window.runtime.EventsOn(name, function () {
        if (remaining === 0) { off(); return; }
        if (remaining > 0 && --remaining === 0) {
          var args = arguments; off(); cb.apply(null, args); return;
        }
        cb.apply(null, arguments);
      });
      return off;
    },
    EventsOnce: function (name, cb) {
      var off = window.runtime.EventsOn(name, function () { off(); cb.apply(null, arguments); });
      return off;
    },
    EventsOff: function (name) { delete listeners[name]; },
    EventsEmit: function () {},
    WindowMinimise: function () {},
    WindowToggleMaximise: function () {},
    WindowSetTitle: function () {},
    WindowFullscreen: function () {},
    WindowUnfullscreen: function () {},
    // Browser mode has no app window to close, and a browser must never
    // control the server process (AUD-030). The UI hides window controls in
    // this mode; a stray call only explains itself.
    Quit: function () {
      console.info('Kazoo: quitting is not available in browser mode. Close this tab; stop the server where it was started (Ctrl+C).');
    },
    BrowserOpenURL: function (u) {
        var w = window.open(u, '_blank');
        if (!w) { window.location.href = u; }
    },
    ClipboardSetText: function (t) { if (navigator.clipboard) navigator.clipboard.writeText(t); return Promise.resolve(true); },
    ClipboardGetText: function () { return navigator.clipboard ? navigator.clipboard.readText() : Promise.resolve(''); },
    Environment: function () { return Promise.resolve({ platform: 'server', arch: '', buildType: 'production' }); },
    LogPrint: function () {}, LogTrace: function () {}, LogDebug: function () {},
    LogInfo: function () {}, LogWarning: function () {}, LogError: function () {}, LogFatal: function () {},
  };

  // The server closes event sockets with 1001 (going away) when its
  // operator stops it. This tab's session cannot survive a restart (each
  // launch issues a new link), so stop reconnecting and say so instead of
  // failing silently.
  function showServerStopped() {
    if (document.getElementById('kazoo-server-stopped')) return;
    var el = document.createElement('div');
    el.id = 'kazoo-server-stopped';
    el.setAttribute('role', 'alert');
    el.style.cssText = 'position:fixed;inset:0;z-index:2147483647;display:flex;align-items:center;' +
      'justify-content:center;padding:16px;background:rgba(0,0,0,.88);color:#f5f5f5;' +
      'font:14px/1.5 system-ui,sans-serif;text-align:center';
    el.textContent = 'The Kazoo server has stopped. Start it again and open the new link it prints.';
    (document.body || document.documentElement).appendChild(el);
  }

  function connect() {
    var proto = location.protocol === 'https:' ? 'wss://' : 'ws://';
    var ws = new WebSocket(proto + location.host + '/events');
    ws.onmessage = function (e) {
      try {
        var msg = JSON.parse(e.data);
        (listeners[msg.name] || []).slice().forEach(function (cb) {
          cb.apply(null, msg.data || []);
        });
      } catch (err) { /* ignore malformed frames */ }
    };
    ws.onclose = function (e) {
      if (e && e.code === 1001) { showServerStopped(); return; }
      setTimeout(connect, 1500);
    };
  }
  connect();
})();
`
