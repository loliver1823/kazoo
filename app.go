package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"

	"path/filepath"

	"net/http"
	"os/exec"
	goruntime "runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"kazoo/backend"

	"github.com/wailsapp/wails/v2/pkg/runtime"
)

type App struct {
	ctx context.Context
	// serveMode: running headless behind the HTTP bridge (browser) instead
	// of a Wails window — no native dialogs, events go via WebSocket.
	serveMode bool

	// person owns the playlists this App works on. It is LocalPerson except
	// in the per-device Apps of a home server (home_server.go).
	person backend.PersonID

	// reply sends an event only to the device this App serves, and root is
	// the App it was made from. Both are nil except on a home server.
	reply func(name string, data ...interface{})
	root  *App

	// home is the home library this desktop app is connected to, or nil.
	home atomic.Pointer[homeClient]
	// homeKnown closes once startup has set home. Only the desktop window,
	// which loads while startup runs, needs it.
	homeKnown chan struct{}

	// Test seams for DownloadTrack; nil in production. sourceDownloader
	// replaces the network sources, stageHook observes post-transfer stages.
	sourceDownloader sourceDownloadFunc
	stageHook        func(itemID, stage string)

	// libraryWork tracks the library jobs started in the background (scans,
	// watcher refreshes, imports and history entries of fresh downloads), so a
	// test can let them finish before it closes the databases under them.
	libraryWork sync.WaitGroup
}

// libraryJob runs fn on its own goroutine, tracked by libraryWork.
func (a *App) libraryJob(fn func()) {
	if a.root != nil {
		a.root.libraryJob(fn)
		return
	}
	a.libraryWork.Add(1)
	go func() {
		defer a.libraryWork.Done()
		fn()
	}()
}

// downloadStage reports that DownloadTrack reached a post-transfer stage
// ("transferred", "validated", "finalizing") for item itemID.
func (a *App) downloadStage(itemID, stage string) {
	if a.stageHook != nil {
		a.stageHook(itemID, stage)
	}
}

// emit sends a frontend event through whichever bridge is live: the Wails
// runtime in desktop mode, the WebSocket hub in serve mode.
func (a *App) emit(name string, data ...interface{}) {
	// While connected to a home library the window shows that library, so
	// news about this PC's own (its folder watcher still runs) would mislead.
	if a.home.Load() == nil || strings.HasPrefix(name, "ffmpeg:") {
		a.emitWindow(name, data...)
	}
	serveBroadcast(name, data...)
}

func (a *App) emitWindow(name string, data ...interface{}) {
	if !a.serveMode && a.ctx != nil {
		runtime.EventsEmit(a.ctx, name, data...)
	}
}

// emitReply sends an event that answers the current call. On a home server
// only the device that asked gets it; everywhere else it is a normal event.
func (a *App) emitReply(name string, data ...interface{}) {
	if a.reply != nil {
		a.reply(name, data...)
		return
	}
	a.emit(name, data...)
}

type CurrentIPInfo struct {
	IP          string `json:"ip"`
	Country     string `json:"country"`
	CountryCode string `json:"country_code,omitempty"`
	Source      string `json:"source,omitempty"`
}

type APIStatusTargetResult struct {
	Target  string `json:"target"`
	Label   string `json:"label"`
	Online  bool   `json:"online"`
	Message string `json:"message,omitempty"`
}

type APIStatusReport struct {
	Type       string                  `json:"type"`
	Online     bool                    `json:"online"`
	RequireAll bool                    `json:"require_all"`
	Details    []APIStatusTargetResult `json:"details"`
}

// checkOperationTimeout bounds the status and availability checks. A
// variable so tests can exercise the timeout path quickly.
var checkOperationTimeout = 10 * time.Second

const kazooNextStatusURL = "https://gist.githubusercontent.com/afkarxyz/6e57cd362cbd67f889e3a91a76254a5e/raw"
const kazooCurrentStatusURL = "https://gist.githubusercontent.com/afkarxyz/7e392bc94ec2faaf74ef7d80025636eb/raw"
const kazooStatusPayloadMaxBytes = 128 * 1024

func NewApp() *App {
	return &App{}
}

func (a *App) LogStatusConsole(level string, message string) {
	normalizedLevel := strings.ToLower(strings.TrimSpace(level))
	if normalizedLevel == "" {
		normalizedLevel = "info"
	}

	line := fmt.Sprintf("[%s] [%s] %s\n", time.Now().Format("15:04:05"), normalizedLevel, strings.TrimSpace(message))
	switch normalizedLevel {
	case "error":
		_, _ = fmt.Fprint(os.Stderr, line)
	default:
		fmt.Print(line)
	}
}

type timedResult[T any] struct {
	value T
	err   error
}

// timeoutUnwindGrace is how long a timed-out runWithTimeout waits for its
// cancelled work to unwind before returning anyway.
var timeoutUnwindGrace = 2 * time.Second

// runWithTimeout runs fn with a context that is cancelled at the deadline.
// fn must pass ctx to its HTTP requests and subprocesses: on timeout the
// work is cancelled, not abandoned, and the call returns once it has
// unwound (bounded by timeoutUnwindGrace), so repeated timeouts cannot pile
// up goroutines, connections or processes.
func runWithTimeout[T any](timeout time.Duration, fn func(ctx context.Context) (T, error)) (T, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	resultCh := make(chan timedResult[T], 1)

	go func() {
		value, err := fn(ctx)
		resultCh <- timedResult[T]{value: value, err: err}
	}()

	select {
	case result := <-resultCh:
		return result.value, result.err
	case <-ctx.Done():
		grace := time.NewTimer(timeoutUnwindGrace)
		defer grace.Stop()
		select {
		case <-resultCh:
		case <-grace.C:
		}
		var zero T
		return zero, fmt.Errorf("operation timed out after %s", timeout)
	}
}

func containsLRCLIBResults(body []byte) bool {
	trimmedBody := strings.TrimSpace(string(body))
	if trimmedBody == "" {
		return false
	}

	var searchResults []map[string]interface{}
	if err := json.Unmarshal(body, &searchResults); err == nil {
		return len(searchResults) > 0
	}

	var exactResult map[string]interface{}
	if err := json.Unmarshal(body, &exactResult); err == nil {
		return len(exactResult) > 0
	}

	return false
}

func containsMusicBrainzResults(body []byte) bool {
	trimmedBody := strings.TrimSpace(string(body))
	if trimmedBody == "" {
		return false
	}

	var payload struct {
		Count      int               `json:"count"`
		Recordings []json.RawMessage `json:"recordings"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return false
	}

	return payload.Count > 0 || len(payload.Recordings) > 0
}

func previewResponseBody(body []byte, maxLen int) string {
	preview := strings.TrimSpace(string(body))
	if maxLen > 0 && len(preview) > maxLen {
		return preview[:maxLen] + "..."
	}
	return preview
}

func fetchCurrentIPInfo() (CurrentIPInfo, error) {
	type ipwhoisResponse struct {
		Success     bool   `json:"success"`
		IP          string `json:"ip"`
		Country     string `json:"country"`
		CountryCode string `json:"country_code"`
		Message     string `json:"message"`
	}
	type ipapiResponse struct {
		IP          string `json:"ip"`
		Country     string `json:"country_name"`
		CountryCode string `json:"country_code"`
		Error       bool   `json:"error"`
		Reason      string `json:"reason"`
	}

	client := &http.Client{Timeout: 8 * time.Second}
	tryFetch := func(source, reqURL string, parse func(body []byte) (CurrentIPInfo, error)) (CurrentIPInfo, error) {
		req, err := http.NewRequest(http.MethodGet, reqURL, nil)
		if err != nil {
			return CurrentIPInfo{}, err
		}
		req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/146.0.0.0 Safari/537.36")
		req.Header.Set("Accept", "application/json")

		resp, err := client.Do(req)
		if err != nil {
			return CurrentIPInfo{}, err
		}
		defer resp.Body.Close()

		body, err := io.ReadAll(resp.Body)
		if err != nil {
			return CurrentIPInfo{}, err
		}
		if resp.StatusCode != http.StatusOK {
			return CurrentIPInfo{}, fmt.Errorf("%s returned status %d: %s", source, resp.StatusCode, previewResponseBody(body, 200))
		}

		info, err := parse(body)
		if err != nil {
			return CurrentIPInfo{}, err
		}
		info.Source = source
		return info, nil
	}

	info, err := tryFetch("ipwho.is", "https://ipwho.is/", func(body []byte) (CurrentIPInfo, error) {
		var payload ipwhoisResponse
		if err := json.Unmarshal(body, &payload); err != nil {
			return CurrentIPInfo{}, err
		}
		if !payload.Success {
			return CurrentIPInfo{}, fmt.Errorf("ipwho.is lookup failed: %s", strings.TrimSpace(payload.Message))
		}
		if strings.TrimSpace(payload.IP) == "" || strings.TrimSpace(payload.Country) == "" {
			return CurrentIPInfo{}, fmt.Errorf("ipwho.is returned incomplete IP data")
		}
		return CurrentIPInfo{
			IP:          strings.TrimSpace(payload.IP),
			Country:     strings.TrimSpace(payload.Country),
			CountryCode: strings.TrimSpace(payload.CountryCode),
		}, nil
	})
	if err == nil {
		return info, nil
	}
	firstErr := err

	info, err = tryFetch("ipapi.co", "https://ipapi.co/json/", func(body []byte) (CurrentIPInfo, error) {
		var payload ipapiResponse
		if err := json.Unmarshal(body, &payload); err != nil {
			return CurrentIPInfo{}, err
		}
		if payload.Error {
			return CurrentIPInfo{}, fmt.Errorf("ipapi.co lookup failed: %s", strings.TrimSpace(payload.Reason))
		}
		if strings.TrimSpace(payload.IP) == "" || strings.TrimSpace(payload.Country) == "" {
			return CurrentIPInfo{}, fmt.Errorf("ipapi.co returned incomplete IP data")
		}
		return CurrentIPInfo{
			IP:          strings.TrimSpace(payload.IP),
			Country:     strings.TrimSpace(payload.Country),
			CountryCode: strings.TrimSpace(payload.CountryCode),
		}, nil
	})
	if err == nil {
		return info, nil
	}

	return CurrentIPInfo{}, fmt.Errorf("failed to detect public IP: %v; fallback failed: %v", firstErr, err)
}

func (a *App) GetCurrentIPInfo() (string, error) {
	info, err := fetchCurrentIPInfo()
	if err != nil {
		return "", err
	}

	payload, err := json.Marshal(info)
	if err != nil {
		return "", err
	}

	return string(payload), nil
}

func (a *App) startup(ctx context.Context) {
	a.ctx = ctx
	if !a.serveMode {
		a.startHome() // first: the window waits for it
	}

	// Community downloads need a one-time browser verification (v7.2.0
	// protocol). Desktop opens the system browser directly; serve mode
	// additionally gets an event so the frontend can open it.
	backend.SetCommunityVerificationHandlers(
		func(target string) {
			// On Windows the backend owns an isolated Edge fallback, so this
			// callback notifies the UI without opening a second browser.
			if goruntime.GOOS != "windows" && !backend.ChecksNeedAPerson.Load() {
				if !a.serveMode && a.ctx != nil {
					runtime.BrowserOpenURL(a.ctx, target)
				} else {
					openSystemBrowser(target)
				}
			}
			a.emit("community:verify", target)
		},
		func() {
			if !a.serveMode && a.ctx != nil {
				runtime.WindowShow(a.ctx)
				runtime.WindowUnminimise(a.ctx)
			}
			a.emit("community:verified")
		},
	)
	backend.SetCommunityVerificationFailedHandler(func(message string) {
		a.emit("community:verify-failed", message)
	})

	if err := backend.InitHistoryDB("Spindle"); err != nil {
		backend.Dbgf("Failed to init history DB: %v\n", err)
	}
	if err := backend.InitISRCCacheDB(); err != nil {
		backend.Dbgf("Failed to init ISRC cache DB: %v\n", err)
	}
	if err := backend.InitLibraryDB(); err != nil {
		backend.Dbgf("Failed to init library DB: %v\n", err)
	}
	// The download queue survives restarts; mid-download items come back as
	// queued. The backend runner then picks them up automatically — downloads
	// no longer depend on the frontend staying open on any particular page.
	backend.LoadServiceLimits()
	if err := backend.LoadDownloadQueue(); err != nil {
		backend.Dbgf("Failed to restore download queue: %v\n", err)
	}
	go a.runDownloadQueue()
	// Real-time library watching: OS file events → targeted scans → UI event.
	if err := backend.StartLibraryWatcher(func(ch backend.WatchChange) {
		a.emit("library:changed", ch)
	}); err != nil {
		backend.Dbgf("Failed to start library watcher: %v\n", err)
	}
	if err := backend.CleanupLegacyTidalPublicAPIState(); err != nil {
		backend.Dbgf("Failed to clean legacy Tidal API cache: %v\n", err)
	}
	if err := backend.SanitizePersistedConfigSettings(); err != nil {
		backend.Dbgf("Failed to sanitize persisted config settings: %v\n", err)
	}
}

func (a *App) shutdown(ctx context.Context) {
	backend.CloseVerificationBrowsers()
	// Persist the final queue state; background saves are asynchronous.
	if err := backend.FlushDownloadQueue(); err != nil {
		backend.Dbgf("Failed to save download queue on exit: %v\n", err)
	}
	backend.CloseHistoryDB()
	backend.CloseISRCCacheDB()
}

// openSystemBrowser opens a URL in the default browser without the Wails
// runtime — used in serve mode.
func openSystemBrowser(target string) {
	switch goruntime.GOOS {
	case "windows":
		_ = exec.Command("rundll32", "url.dll,FileProtocolHandler", target).Start()
	case "darwin":
		_ = exec.Command("open", target).Start()
	default:
		_ = exec.Command("xdg-open", target).Start()
	}
}

// EnqueueDownload adds a metadata-rich item to the download queue; the
// backend runner downloads it. Returns the queue item ID.
func (a *App) EnqueueDownload(item backend.DownloadItem) string {
	item.People = nil // set here only, never by the caller
	if a.person != backend.LocalPerson {
		item.People = []backend.PersonID{a.person}
	}
	return backend.AddToQueueEx(item)
}

// PurgeArtistArt drops an artist's cached art/bio/Spotify match — called
// after the artist's tracks are deleted so nothing of them lingers.
func (a *App) PurgeArtistArt(name string) {
	backend.PurgeArtistArt(name)
}

// albumRefDownloadItem is the queue item a fresh download into the ref's
// album would carry, for deriving its folder. A download has the full
// release date, so {date} in a folder template needs it too, not a year.
func albumRefDownloadItem(ref *backend.AlbumRef) backend.DownloadItem {
	return backend.DownloadItem{
		AlbumName: ref.Album, AlbumArtist: ref.AlbumArtist,
		ReleaseDate: ref.ReleaseDateOrYear(), TrackNo: ref.TrackNo, ApplyFolder: true,
	}
}

// MaterializeAlbumRef turns a linked (borrowed) album track into a real
// file: the recording is already on disk under another album, so it's
// copied into this album's folder and retagged — nothing is re-downloaded.
func (a *App) MaterializeAlbumRef(albumID string, trackID int64) (string, error) {
	rs := a.loadRunnerSettings()
	ref, err := backend.GetAlbumRef(albumID, trackID)
	if err != nil {
		return "", err
	}
	// Fallback folder for albums with no real files yet — derived exactly
	// like the queue runner would for a download into this album.
	item := albumRefDownloadItem(ref)
	fallbackDir, _ := resolveItemOutputDir(rs, &item, ref.AlbumArtist, ref.AlbumArtist)
	path, err := backend.MaterializeAlbumRef(albumID, trackID, fallbackDir, rs.downloadPath, rs.filenameTemplate, rs.trackNumber)
	if err != nil {
		return "", err
	}
	a.emit("library:changed", map[string]any{"kind": "albumref"})
	return path, nil
}

// SubmitVerificationGrant finishes a download verification from the link the
// verification page shows when it cannot return to Kazoo by itself.
func (a *App) SubmitVerificationGrant(input string) error {
	return backend.SubmitVerificationGrant(input)
}

// StartVerification opens the browser check again for the tracks waiting for it.
func (a *App) StartVerification() {
	backend.StartVerification()
}

// SomeoneAtPC reports whether this PC is being used right now, in any program,
// and shows nothing full-screen: a check may then open by itself.
func (a *App) SomeoneAtPC() bool {
	return !a.serveMode && someoneAtPC(time.Minute)
}

// GetPendingVerification is the verification check waiting for the user, or
// "" (for a frontend that connected after it opened).
func (a *App) GetPendingVerification() string {
	return backend.PendingVerificationURL()
}

// ---- Auto-update ------------------------------------------------------------

func (a *App) GetAppVersion() string {
	return backend.AppVersion
}

// CheckForUpdate asks GitHub Releases whether a newer version exists.
func (a *App) CheckForUpdate() (backend.UpdateInfo, error) {
	return backend.CheckForUpdate()
}

// ApplyUpdate downloads and stages the new binary. When the swap needs the
// process gone (Windows/Linux) the app quits itself after a short delay so
// the frontend can show the "restarting" state first.
func (a *App) ApplyUpdate() (string, error) {
	restarting, message, err := backend.ApplyUpdate()
	if err != nil {
		return "", err
	}
	if restarting {
		go func() {
			time.Sleep(1500 * time.Millisecond)
			if a.serveMode {
				os.Exit(0)
			}
			runtime.Quit(a.ctx)
		}()
	}
	return message, nil
}

// ---- Local music library (MediaMonkey-style catalog) -----------------------

// ScanLibraryFolder scans a folder tree into the library, emitting
// "library:scan-progress" events, and returns the result.
func (a *App) ScanLibraryFolder(path string) (backend.ScanResult, error) {
	res, err := backend.ScanLibraryFolder(path, false, a.scanProgress)
	a.libraryJob(backend.RefreshLibraryWatcher)
	return res, err
}

// EnsureLibraryFolder registers the download folder as a library folder
// (unless an existing folder already covers it) and scans it in the
// background. Keeps "where downloads go" and "what's in the library" one thing.
func (a *App) EnsureLibraryFolder(path string) (bool, error) {
	added, err := backend.EnsureLibraryFolder(path)
	if err != nil {
		return false, err
	}
	if added {
		a.libraryJob(func() {
			res, scanErr := backend.ScanLibraryFolder(path, false, a.scanProgress)
			backend.RefreshLibraryWatcher()
			if scanErr == nil && (res.Added > 0 || res.Updated > 0) {
				a.emit("library:changed", map[string]any{
					"added": res.Added, "updated": res.Updated, "removed": 0,
				})
			}
		})
	}
	return added, nil
}

// RescanLibrary walks every library folder incrementally (mtime-skip).
func (a *App) RescanLibrary() (backend.ScanResult, error) {
	res, err := backend.RescanAllFolders(a.scanProgress)
	a.libraryJob(backend.RefreshLibraryWatcher)
	return res, err
}

func (a *App) scanProgress(done, total int, current string) {
	a.emit("library:scan-progress", map[string]any{
		"done": done, "total": total, "current": current,
	})
}

// only returns whose "My library" a list is limited to: this person's when
// mine is set, everything otherwise. A Kazoo on its own has just the one.
func (a *App) only(mine bool) backend.PersonID {
	if mine {
		return a.person
	}
	return backend.LocalPerson
}

// GetSavedTrackIDs lists the tracks in this person's "My library".
func (a *App) GetSavedTrackIDs() ([]int64, error) {
	return backend.SavedTrackIDs(a.person)
}

// SetTracksSaved adds tracks to, or takes them out of, "My library". The
// files are not touched.
func (a *App) SetTracksSaved(ids []int64, saved bool) error {
	if err := backend.SetTracksSaved(a.person, ids, saved); err != nil {
		return err
	}
	a.emitReply("library:changed", map[string]any{"kind": "saved"})
	return nil
}

func (a *App) GetLibraryTracks(q backend.LibraryQuery) ([]backend.LibraryTrack, error) {
	q.Person = a.person
	return backend.QueryLibrary(q)
}

func (a *App) GetLibraryFacets(field string, mine bool) ([]backend.Facet, error) {
	return backend.LibraryFacets(field, a.only(mine))
}

func (a *App) GetLibraryStats(mine bool) (backend.LibStats, error) {
	return backend.LibraryStatsInfo(a.only(mine))
}

func (a *App) SetLibraryRating(id int64, rating int) error {
	return backend.SetTrackRating(id, rating)
}

func (a *App) RemoveMissingLibraryTracks() (int, error) {
	return backend.RemoveMissingTracks()
}

func (a *App) GetLibraryAlbums(search, sort string, desc bool, mine bool) ([]backend.LibraryAlbum, error) {
	return backend.GetLibraryAlbums(search, sort, desc, a.only(mine))
}

func (a *App) GetLibraryTracksByIDs(ids []int64) ([]backend.LibraryTrack, error) {
	return backend.GetTracksByIDs(ids)
}

func (a *App) GetAlbumTracks(albumID string) ([]backend.LibraryTrack, error) {
	return backend.GetAlbumTracks(albumID)
}

func (a *App) GetLibraryArtistsList(search, sort string, desc bool, mine bool) ([]backend.LibraryArtist, error) {
	return backend.GetLibraryArtistsList(search, sort, desc, a.only(mine))
}

func (a *App) GetLibraryAlbumArtists(search, sort string, desc bool, mine bool) ([]backend.LibraryArtist, error) {
	return backend.GetLibraryAlbumArtists(search, sort, desc, a.only(mine))
}

func (a *App) GetArtistReleases(name, sort string, desc bool) (backend.ArtistReleases, error) {
	return backend.GetArtistReleases(name, sort, desc)
}

func (a *App) GetEmbeddedCover(path string) (string, error) {
	return backend.GetEmbeddedCover(path)
}

func (a *App) GetTrackCredits(path string) ([]backend.Credit, error) {
	return backend.GetTrackCredits(path)
}

func (a *App) GetEditableMetadata(path string) (backend.TrackMeta, error) {
	return backend.GetEditableMetadata(path)
}

func (a *App) WriteTrackMetadata(m backend.TrackMeta) error {
	err := backend.WriteTrackMetadata(m)
	if err == nil {
		// Edits that change album identity move the file to its new
		// template folder right away — organizing is automatic, not a
		// separate chore. No-op when nothing needs to move.
		a.organizeTrackIDs(backend.TrackIDsForPaths([]string{m.Path}))
	}
	return err
}

func (a *App) WriteBulkTrackMetadata(trackIDs []int64, m backend.BulkMeta) (int, error) {
	n, err := backend.WriteBulkTrackMetadata(trackIDs, m)
	if err == nil && n > 0 {
		a.organizeTrackIDs(trackIDs)
	}
	return n, err
}

func (a *App) GetCommonMetadata(trackIDs []int64) (backend.CommonMeta, error) {
	return backend.GetCommonMetadata(trackIDs)
}

func (a *App) GetArtistMeta(name string) (backend.ArtistMeta, error) {
	return backend.GetArtistMeta(name)
}

func (a *App) WriteArtistMetadata(oldName, newName, genre string, fields []string) (int, error) {
	n, err := backend.WriteArtistMetadata(oldName, newName, genre, fields)
	if err == nil && n > 0 {
		// Renaming an artist re-homes their files under the new folder name.
		name := newName
		if strings.TrimSpace(name) == "" {
			name = oldName
		}
		if ids, idErr := backend.TrackIDsForArtists([]string{name}); idErr == nil {
			a.organizeTrackIDs(ids)
		}
	}
	return n, err
}

func (a *App) GetArtistImage(name string) (string, error) {
	return backend.GetArtistImage(name)
}

func (a *App) SetArtistImage(name, source string) error {
	return backend.SetArtistImage(name, source)
}

func (a *App) GetArtistBanner(name string) (string, error) {
	return backend.GetArtistBanner(name)
}

func (a *App) SetArtistBanner(name, source string) error {
	return backend.SetArtistBanner(name, source)
}

func (a *App) SetArtistBio(name, bio string) error {
	return backend.SetArtistBio(name, bio)
}

func (a *App) TrackIDsForAlbums(albumIDs []string) ([]int64, error) {
	return backend.TrackIDsForAlbums(albumIDs)
}

func (a *App) TrackIDsForArtists(names []string) ([]int64, error) {
	return backend.TrackIDsForArtists(names)
}

// GetImageInfo loads an image (local path or URL) and returns its resolution +
// a preview data URL.
func (a *App) GetImageInfo(source string) (backend.ImageInfo, error) {
	return backend.GetImageInfo(source)
}

// EmbedCoverFromSource embeds an image (local path or URL) into the given tracks.
func (a *App) EmbedCoverFromSource(trackIDs []int64, source string) (int, error) {
	return backend.EmbedCoverFromSource(trackIDs, source)
}

// ---- Playlists -------------------------------------------------------------

func (a *App) CreatePlaylist(name string) (int64, error) {
	return backend.CreatePlaylist(a.person, name)
}

func (a *App) GetPlaylists() ([]backend.Playlist, error) {
	return backend.GetPlaylists(a.person)
}

func (a *App) RenamePlaylist(id int64, name string) error {
	return backend.RenamePlaylist(a.person, id, name)
}

func (a *App) DeletePlaylist(id int64) error {
	return backend.DeletePlaylist(a.person, id)
}

func (a *App) AddTracksToPlaylist(id int64, trackIDs []int64) (int, error) {
	return backend.AddTracksToPlaylist(a.person, id, trackIDs)
}

func (a *App) RemoveTrackFromPlaylist(id, trackID int64) error {
	return backend.RemoveTrackFromPlaylist(a.person, id, trackID)
}

func (a *App) GetPlaylistTracks(id int64) ([]backend.LibraryTrack, error) {
	return backend.GetPlaylistTracks(a.person, id)
}

func (a *App) GetArtistAlbums(name string) ([]backend.LibraryAlbum, error) {
	return backend.GetArtistAlbums(name)
}

func (a *App) GetLibraryFolders() ([]backend.LibraryFolder, error) {
	return backend.GetLibraryFolders()
}

func (a *App) RemoveLibraryFolder(path string) (int, error) {
	n, err := backend.RemoveLibraryFolder(path)
	a.libraryJob(backend.RefreshLibraryWatcher)
	return n, err
}

func (a *App) EnrichLibraryArtist(name string) (backend.EnrichResult, error) {
	return backend.EnrichLibraryArtistThrottled(name)
}

// GetTrackWaveform returns cached waveform peaks for the player's seek bar.
func (a *App) GetTrackWaveform(id int64) ([]float64, error) {
	return backend.GetTrackWaveform(id)
}

// GetTrackAudioInfo returns codec/bit-depth/sample-rate/bitrate for the
// now-playing display.
func (a *App) GetTrackAudioInfo(id int64) (backend.TrackAudioInfo, error) {
	return backend.GetTrackAudioInfo(id)
}

// SetArtistSpotifyMatch is the Plex-style "Fix match" — pins an artist to a
// specific Spotify artist and re-pulls their metadata from it.
func (a *App) SetArtistSpotifyMatch(name, spotifyID string) (backend.EnrichResult, error) {
	return backend.SetArtistSpotifyMatch(name, spotifyID)
}

// SetArtistMatch pins a source-qualified match (spotify or deezer).
func (a *App) SetArtistMatch(name, source, id string) (backend.EnrichResult, error) {
	return backend.SetArtistMatch(name, source, id)
}

// SearchArtistMatchCandidates searches all supported sources for Fix Match.
func (a *App) SearchArtistMatchCandidates(query string) ([]backend.MatchCandidate, error) {
	return backend.SearchArtistMatchCandidates(query)
}

// GetArtistArtCandidates lists photo/banner options across sources.
func (a *App) GetArtistArtCandidates(name string) (backend.ArtistArtCandidates, error) {
	return backend.GetArtistArtCandidates(name)
}

// GetAlbumArtCandidates lists album-cover options across sources.
func (a *App) GetAlbumArtCandidates(album, artist string) ([]backend.ArtCandidate, error) {
	return backend.GetAlbumArtCandidates(album, artist)
}

// SearchSpotifyProfiles searches Spotify user profiles.
func (a *App) SearchSpotifyProfiles(query string) ([]backend.SpotifyProfile, error) {
	return backend.SearchSpotifyProfiles(query)
}

// GetUserPlaylists returns a Spotify profile's public playlists.
func (a *App) GetUserPlaylists(userID string) ([]backend.ProfilePlaylist, error) {
	return backend.GetUserPlaylists(userID)
}

// GetArtistSpotifyPlaylists returns editorial playlists ("This Is …") for an artist.
func (a *App) GetArtistSpotifyPlaylists(name string) ([]backend.ProfilePlaylist, error) {
	return backend.GetArtistSpotifyPlaylists(name)
}

// GetArtistCatalog returns every release Spotify lists for the artist with
// what the library has of each. refresh fetches the list again; the first
// fetch sends the bare list ahead as an "artist:catalog" event.
func (a *App) GetArtistCatalog(name string, refresh bool) (backend.ArtistCatalog, error) {
	return backend.GetArtistCatalog(name, refresh, func(partial backend.ArtistCatalog) {
		a.emitReply("artist:catalog", map[string]interface{}{"name": name, "catalog": partial})
	})
}

// LinkOnlineArtist returns the name to open an online artist's page under
// ("" when that name belongs to a different artist in the library).
func (a *App) LinkOnlineArtist(name, spotifyID string) (string, error) {
	return backend.LinkOnlineArtist(name, spotifyID)
}

// MatchOnline reports which online search results the library already has.
func (a *App) MatchOnline(req backend.OnlineMatchRequest) (backend.OnlineMatches, error) {
	return backend.MatchOnline(req)
}

// GetQobuzArtistDiscography assembles an artist's full discography from
// Qobuz's catalog — the fallback when Spotify's listing is missing or sparse
// (artists who pulled their music). Track IDs use the qobuz_ convention the
// queue already downloads directly. Returns JSON exactly like
// GetSpotifyMetadata so the frontend renders it through the same path.
func (a *App) GetQobuzArtistDiscography(name string) (string, error) {
	payload, err := backend.GetQobuzArtistDiscography(name)
	if err != nil {
		return "", err
	}
	jsonData, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return "", fmt.Errorf("failed to encode response: %v", err)
	}
	return string(jsonData), nil
}

// SearchQobuzArtists finds artists in Qobuz's catalog — reachable even when
// the artist has no Spotify presence at all.
func (a *App) SearchQobuzArtists(query string) ([]backend.QobuzArtistHit, error) {
	return backend.SearchQobuzArtists(query)
}

// SearchQobuzTracks searches Qobuz's catalog directly — for music that isn't
// on Spotify.
func (a *App) SearchQobuzTracks(query string) ([]backend.QobuzSearchTrack, error) {
	return backend.SearchQobuzTracks(query)
}

// RefreshArtistMetadata force-refreshes one artist's Spotify data (locked
// fields excepted) — used by the library-wide "Refresh metadata" pass.
func (a *App) RefreshArtistMetadata(name string) (backend.EnrichResult, error) {
	return backend.RefreshArtistMetadataThrottled(name)
}

func (a *App) LockArtistFields(name string, fields []string) error {
	return backend.LockArtistFields(name, fields)
}

func (a *App) UnlockArtistFields(name string) error {
	return backend.UnlockArtistFields(name)
}

func (a *App) GetArtistLocks(name string) ([]string, error) {
	return backend.GetArtistLocks(name)
}

// RescanLibraryQuiet is the automatic background scan (startup + periodic):
// incremental like RescanLibrary, but without progress events so no scan UI
// appears.
func (a *App) RescanLibraryQuiet() (backend.ScanResult, error) {
	return backend.RescanAllFolders(nil)
}

// AuditLibraryGenres reports genre problems without touching a file, so the
// UI can show what a repair would change before anything is written.
func (a *App) AuditLibraryGenres() (backend.GenreAuditReport, error) {
	return backend.AuditLibraryGenres()
}

// ReconcileLibraryGenres makes every copy of the same recording agree,
// including copies on albums too small for the audit to judge.
func (a *App) ReconcileLibraryGenres() (int, error) {
	rs := a.loadRunnerSettings()
	n, err := backend.ReconcileGenresByISRC(context.Background(), rs.useSingleGenre,
		func(done, total int, note string) {
			a.emit("library:genre-progress", map[string]any{
				"done": done, "total": total, "current": note,
			})
		})
	if n > 0 {
		a.emit("library:changed", map[string]any{"kind": "genre"})
	}
	return n, err
}

// RepairLibraryGenres rewrites the genres the audit flags. mode "all"
// re-derives every track instead, which costs one MusicBrainz request per
// track and takes hours on a large library.
func (a *App) RepairLibraryGenres(mode string) (backend.GenreAuditReport, error) {
	rs := a.loadRunnerSettings()
	report, err := backend.RepairLibraryGenres(context.Background(), mode, rs.useSingleGenre,
		func(done, total int, note string) {
			a.emit("library:genre-progress", map[string]any{
				"done": done, "total": total, "current": note,
			})
		})
	// Every copy of a recording should end up with the same genre, including
	// the copies whose album was too small for the audit to judge them.
	if err == nil {
		if n, rerr := backend.ReconcileGenresByISRC(context.Background(), rs.useSingleGenre,
			func(done, total int, note string) {
				a.emit("library:genre-progress", map[string]any{
					"done": done, "total": total, "current": note,
				})
			}); rerr == nil {
			report.Cleared += n
		}
	}
	if report.Repaired > 0 || report.Cleared > 0 {
		a.emit("library:changed", map[string]any{"kind": "genre"})
	}
	return report, err
}

func (a *App) GetArtistTopTracks(name string) ([]backend.ArtistTopTrack, error) {
	return backend.GetArtistTopTracks(name)
}

func (a *App) ListArtistsNeedingEnrichment() ([]string, error) {
	return backend.ListArtistsNeedingEnrichment()
}

// MatchSpotifyPlaylist fetches a Spotify playlist (no login) and matches it
// against the local library — the PC-companion "have vs missing" flow.
func (a *App) MatchSpotifyPlaylist(url string) (backend.PlaylistMatchResult, error) {
	var result backend.PlaylistMatchResult
	if strings.TrimSpace(url) == "" {
		return result, fmt.Errorf("playlist URL is required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Second)
	defer cancel()
	data, err := backend.GetFilteredSpotifyData(ctx, url, false, time.Second, backend.ArtistFieldSeparator, nil)
	if err != nil {
		return result, err
	}
	payload, ok := data.(backend.PlaylistResponsePayload)
	if !ok {
		if p, ok2 := data.(*backend.PlaylistResponsePayload); ok2 {
			payload = *p
		} else {
			return result, fmt.Errorf("URL is not a playlist")
		}
	}
	refs := make([]backend.SpotifyTrackRef, 0, len(payload.TrackList))
	for _, t := range payload.TrackList {
		refs = append(refs, backend.SpotifyTrackRefFromPlaylistTrack(t))
	}
	matches, err := backend.MatchPlaylistTracks(refs)
	if err != nil {
		return result, err
	}
	result.Name = payload.PlaylistInfo.Owner.Name
	result.Cover = payload.PlaylistInfo.Cover
	result.Total = len(matches)
	result.Matches = matches
	for _, m := range matches {
		if m.Local != nil {
			result.HaveCount++
		} else {
			result.MissingCount++
		}
	}
	return result, nil
}

// SyncSpotifyPlaylist saves a playlist as a synced snapshot in the library DB.
func (a *App) SyncSpotifyPlaylist(url string) (backend.SyncedPlaylist, error) {
	return backend.SyncSpotifyPlaylist(a.person, url)
}

// OpenSpotifyPlaylist retrieves a playlist for viewing (cached, metadata-style)
// without adding it to Playlist Sync.
func (a *App) OpenSpotifyPlaylist(url string) (backend.SyncedPlaylist, error) {
	return backend.OpenSpotifyPlaylist(a.person, url)
}

// SetPlaylistSynced pins or unpins a cached playlist in the Playlist Sync list.
func (a *App) SetPlaylistSynced(id int64, synced bool) error {
	return backend.SetPlaylistSynced(a.person, id, synced)
}

// ListSyncedPlaylists returns all synced playlists.
func (a *App) ListSyncedPlaylists() ([]backend.SyncedPlaylist, error) {
	return backend.ListSyncedPlaylists(a.person)
}

// GetSyncedPlaylistDetail returns a synced playlist re-matched against the
// current library.
func (a *App) GetSyncedPlaylistDetail(id int64) (backend.SyncedPlaylistDetail, error) {
	return backend.GetSyncedPlaylistDetail(a.person, id)
}

// ResyncSyncedPlaylist re-fetches a synced playlist from Spotify.
func (a *App) ResyncSyncedPlaylist(id int64) (backend.SyncedPlaylist, error) {
	return backend.ResyncSyncedPlaylist(a.person, id)
}

// RemoveSyncedPlaylist deletes a synced playlist.
func (a *App) RemoveSyncedPlaylist(id int64) error {
	return backend.RemoveSyncedPlaylist(a.person, id)
}

// SetTrackMatch pins a Spotify track to a library track (Fix Match) — applies
// to artist Popular lists and synced playlists alike. trackID <= 0 reverts to
// automatic matching.
func (a *App) SetTrackMatch(spotifyID string, trackID int64) error {
	return backend.SetTrackMatch(spotifyID, trackID)
}

// DeleteLibraryTracks deletes tracks from the library and their files from disk.
func (a *App) DeleteLibraryTracks(ids []int64) (int, error) {
	return backend.DeleteLibraryTracks(ids)
}

// DeleteAlbumRefs removes an album's virtual (borrowed-track) memberships.
func (a *App) DeleteAlbumRefs(albumID string) error {
	return backend.DeleteAlbumRefs(albumID)
}

// RefreshTrackMetadata force re-reads tags from disk for the given tracks.
func (a *App) RefreshTrackMetadata(ids []int64) (int, error) {
	n, err := backend.RefreshTracks(ids)
	if err == nil && n > 0 {
		// Re-read tags may have changed album identity — re-file to match.
		a.organizeTrackIDs(ids)
		a.emit("library:changed", map[string]any{"kind": "refresh"})
	}
	return n, err
}

// GetTrackDetails returns the "Get Info" payload: library row, file stats and
// the raw tag dump.
func (a *App) GetTrackDetails(id int64) (backend.TrackDetails, error) {
	return backend.GetTrackDetails(id)
}

// FindLibraryArtistName returns the library's spelling of an artist ("" if absent).
func (a *App) FindLibraryArtistName(name string) (string, error) {
	return backend.FindLibraryArtistName(name)
}

// FindLibraryAlbum locates a library album by title and artist (nil if absent).
func (a *App) FindLibraryAlbum(album, artist string) (*backend.LibraryAlbum, error) {
	return backend.FindLibraryAlbum(album, artist)
}

type SpotifyMetadataRequest struct {
	URL       string  `json:"url"`
	Batch     bool    `json:"batch"`
	Delay     float64 `json:"delay"`
	Timeout   float64 `json:"timeout"`
	Separator string  `json:"separator,omitempty"`
}

type DownloadRequest struct {
	Service              string `json:"service"`
	Query                string `json:"query,omitempty"`
	TrackName            string `json:"track_name,omitempty"`
	ArtistName           string `json:"artist_name,omitempty"`
	AlbumName            string `json:"album_name,omitempty"`
	AlbumArtist          string `json:"album_artist,omitempty"`
	ReleaseDate          string `json:"release_date,omitempty"`
	CoverURL             string `json:"cover_url,omitempty"`
	TidalAPIURL          string `json:"tidal_api_url,omitempty"`
	QobuzAPIURL          string `json:"qobuz_api_url,omitempty"`
	OutputDir            string `json:"output_dir,omitempty"`
	AudioFormat          string `json:"audio_format,omitempty"`
	FilenameFormat       string `json:"filename_format,omitempty"`
	TrackNumber          bool   `json:"track_number,omitempty"`
	Position             int    `json:"position,omitempty"`
	UseAlbumTrackNumber  bool   `json:"use_album_track_number,omitempty"`
	SpotifyID            string `json:"spotify_id,omitempty"`
	EmbedLyrics          bool   `json:"embed_lyrics,omitempty"`
	EmbedMaxQualityCover bool   `json:"embed_max_quality_cover,omitempty"`
	ServiceURL           string `json:"service_url,omitempty"`
	Duration             int    `json:"duration,omitempty"`
	ItemID               string `json:"item_id,omitempty"`
	// QueueAttempt marks one attempt of the queue runner's source walk. A
	// failed attempt is returned, not recorded: the runner tries the next
	// source and sets the final status itself, so an item never shows
	// "failed" while another source is still being tried.
	QueueAttempt       bool   `json:"-"`
	SpotifyTrackNumber int    `json:"spotify_track_number,omitempty"`
	SpotifyDiscNumber  int    `json:"spotify_disc_number,omitempty"`
	SpotifyTotalTracks int    `json:"spotify_total_tracks,omitempty"`
	SpotifyTotalDiscs  int    `json:"spotify_total_discs,omitempty"`
	ISRC               string `json:"isrc,omitempty"`
	Copyright          string `json:"copyright,omitempty"`
	Publisher          string `json:"publisher,omitempty"`
	Composer           string `json:"composer,omitempty"`
	PlaylistName       string `json:"playlist_name,omitempty"`
	PlaylistOwner      string `json:"playlist_owner,omitempty"`
	AllowFallback      bool   `json:"allow_fallback"`
	UseFirstArtistOnly bool   `json:"use_first_artist_only,omitempty"`
	UseSingleGenre     bool   `json:"use_single_genre,omitempty"`
	EmbedGenre         bool   `json:"embed_genre,omitempty"`
	Separator          string `json:"separator,omitempty"`
	SaveCover          bool   `json:"save_cover,omitempty"`
	Artists            string `json:"artists,omitempty"`
	Category           string `json:"category,omitempty"`
	UPC                string `json:"upc,omitempty"`
}

type DownloadResponse struct {
	Success       bool   `json:"success"`
	Message       string `json:"message"`
	File          string `json:"file,omitempty"`
	Error         string `json:"error,omitempty"`
	AlreadyExists bool   `json:"already_exists,omitempty"`
	Cancelled     bool   `json:"cancelled,omitempty"`
	ItemID        string `json:"item_id,omitempty"`
	SourceURL     string `json:"source_url,omitempty"`
	SourceLabel   string `json:"source_label,omitempty"`
}

func cleanupInvalidDownloadArtifacts(paths ...string) {
	seen := make(map[string]struct{}, len(paths))
	for _, path := range paths {
		if path == "" {
			continue
		}
		if _, ok := seen[path]; ok {
			continue
		}
		seen[path] = struct{}{}
		if err := os.Remove(path); err == nil {
			backend.Dbgf("Removed invalid download artifact: %s\n", path)
		}
	}
}

func (a *App) GetStreamingURLs(spotifyTrackID string, region string) (string, error) {
	if spotifyTrackID == "" {
		return "", fmt.Errorf("spotify track ID is required")
	}

	backend.Dbgf("[GetStreamingURLs] Called for track ID: %s, Region: %s\n", spotifyTrackID, region)
	client := backend.NewSongLinkClient()
	urls, err := client.GetAllURLsFromSpotify(spotifyTrackID, region)
	if err != nil {
		return "", err
	}

	jsonData, err := json.Marshal(urls)
	if err != nil {
		return "", fmt.Errorf("failed to encode response: %v", err)
	}

	return string(jsonData), nil
}

func (a *App) GetSpotifyMetadata(req SpotifyMetadataRequest) (string, error) {
	if req.URL == "" {
		return "", fmt.Errorf("URL parameter is required")
	}

	if req.Delay == 0 {
		req.Delay = 1.0
	}
	if req.Timeout == 0 {
		req.Timeout = 300.0
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(req.Timeout*float64(time.Second)))
	defer cancel()

	settings, err := a.LoadSettings()
	separator := req.Separator
	if separator == "" {
		// Same fallback as downloads and the frontend default: these strings
		// are split again downstream, and only ";" splits an artist field.
		separator = backend.ArtistFieldSeparator
		if err == nil && settings != nil {
			if sep, ok := settings["separator"].(string); ok {
				if sep == "semicolon" {
					separator = "; "
				} else if sep == "comma" {
					separator = ", "
				}
			}
		}
	}

	data, err := backend.GetFilteredSpotifyData(ctx, req.URL, req.Batch, time.Duration(req.Delay*float64(time.Second)), separator, func(tracks interface{}) {
		a.emitReply("metadata-stream", tracks)
	})
	if err != nil {
		return "", fmt.Errorf("failed to fetch metadata: %v", err)
	}

	jsonData, err := json.MarshalIndent(data, "", "  ")
	if err != nil {
		return "", fmt.Errorf("failed to encode response: %v", err)
	}

	return string(jsonData), nil
}

type SpotifySearchRequest struct {
	Query string `json:"query"`
	Limit int    `json:"limit"`
}

func (a *App) SearchSpotify(req SpotifySearchRequest) (*backend.SearchResponse, error) {
	if req.Query == "" {
		return nil, fmt.Errorf("search query is required")
	}

	if req.Limit <= 0 {
		req.Limit = 10
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	return backend.SearchSpotify(ctx, req.Query, req.Limit)
}

type SpotifySearchByTypeRequest struct {
	Query      string `json:"query"`
	SearchType string `json:"search_type"`
	Limit      int    `json:"limit"`
	Offset     int    `json:"offset"`
}

func (a *App) SearchSpotifyByType(req SpotifySearchByTypeRequest) ([]backend.SearchResult, error) {
	if req.Query == "" {
		return nil, fmt.Errorf("search query is required")
	}

	if req.SearchType == "" {
		return nil, fmt.Errorf("search type is required")
	}

	if req.Limit <= 0 {
		req.Limit = 50
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	return backend.SearchSpotifyByType(ctx, req.Query, req.SearchType, req.Limit, req.Offset)
}

func (a *App) DownloadTrack(req DownloadRequest) (DownloadResponse, error) {

	// Qobuz needs either a Spotify ID (to resolve an ISRC) or a direct ISRC —
	// catalog-browsed items carry a "qobuz_<id>" pseudo-ISRC and no Spotify ID.
	if req.Service == "qobuz" && req.SpotifyID == "" && strings.TrimSpace(req.ISRC) == "" {
		return DownloadResponse{
			Success: false,
			Error:   "Spotify ID or ISRC is required for Qobuz",
		}, fmt.Errorf("spotify ID or ISRC is required for Qobuz")
	}

	if req.Service == "" {
		req.Service = "tidal"
	}

	// Kazoo always pulls the best quality each source offers, degrading
	// gracefully when the top tier isn't available for a given track.
	req.AllowFallback = true
	switch strings.ToLower(strings.TrimSpace(req.Service)) {
	case "tidal":
		req.AudioFormat = "HI_RES_LOSSLESS"
	case "qobuz":
		req.AudioFormat = "27"
	case "amazon":
		req.AudioFormat = "24"
	}

	// OutputDir is final: folder precedence (playlist folder, template) is
	// decided once, by the caller (resolveItemOutputDir for the queue).
	// PlaylistName/PlaylistOwner only fill the {playlist}/{creator} tokens.
	if req.OutputDir == "" {
		req.OutputDir = "."
	} else {
		req.OutputDir = backend.SanitizeFolderPath(req.OutputDir)
	}

	if req.AudioFormat == "" {
		req.AudioFormat = "LOSSLESS"
	}

	var err error
	var filename string
	var sourceURL string
	var sourceLabel string

	if req.FilenameFormat == "" {
		req.FilenameFormat = "title-artist"
	}
	shouldResolveISRC := strings.Contains(req.FilenameFormat, "{isrc}") || backend.GetExistingFileCheckModeSetting() == "isrc"
	if req.ISRC == "" && shouldResolveISRC && req.SpotifyID != "" {
		req.ISRC = backend.ResolveTrackISRC(req.SpotifyID)
	}

	itemID := req.ItemID
	createRow := itemID == ""
	if createRow {

		if req.SpotifyID != "" {
			itemID = fmt.Sprintf("%s-%d", req.SpotifyID, time.Now().UnixNano())
		} else {
			itemID = fmt.Sprintf("%s-%s-%d", req.TrackName, req.ArtistName, time.Now().UnixNano())
		}
	}

	// Register this flow before its row can be seen or removed. Removing the
	// row cancels itemCtx and waits for endItem, which runs last — after any
	// output this call produced has been committed or discarded.
	itemCtx, endItem := backend.BeginItemDownload(itemID)
	defer endItem()
	if createRow {
		backend.AddToQueue(itemID, req.TrackName, req.ArtistName, req.AlbumName, req.SpotifyID)
	}
	cancelled := func() (DownloadResponse, error) {
		backend.SkipDownloadItemWithNote(itemID, "", "Cancelled")
		return DownloadResponse{
			Success:   false,
			Message:   "Download cancelled",
			Error:     "Download cancelled",
			ItemID:    itemID,
			Cancelled: true,
		}, nil
	}
	// A row removed before this flow registered is not downloaded at all.
	if itemCtx.Err() != nil || !backend.QueueItemExists(itemID) {
		return cancelled()
	}

	backend.SetDownloading(true)
	backend.StartDownloadItem(itemID)
	defer backend.SetDownloading(false)

	spotifyURL := ""
	if req.SpotifyID != "" {
		spotifyURL = fmt.Sprintf("https://open.spotify.com/track/%s", req.SpotifyID)
	}

	metadataSeparator := req.Separator
	if metadataSeparator == "" {
		// Fallback matches the frontend's default ("semicolon") — a comma
		// default would write artist tags our own ;-only scanner can't split.
		metadataSeparator = "; "
		metadataSettings, _ := a.LoadSettings()
		if metadataSettings != nil {
			if sep, ok := metadataSettings["separator"].(string); ok {
				if sep == "semicolon" {
					metadataSeparator = "; "
				} else if sep == "comma" {
					metadataSeparator = ", "
				}
			}
		}
	}

	if req.SpotifyID != "" && (req.Copyright == "" || req.Publisher == "" || req.Composer == "" || req.SpotifyTotalDiscs == 0 || req.ReleaseDate == "" || req.SpotifyTotalTracks == 0 || req.SpotifyTrackNumber == 0) {
		ctx, cancel := context.WithTimeout(itemCtx, 10*time.Second)
		defer cancel()

		trackURL := fmt.Sprintf("https://open.spotify.com/track/%s", req.SpotifyID)
		trackData, err := backend.GetFilteredSpotifyData(ctx, trackURL, false, 0, metadataSeparator, nil)
		if err == nil {

			var trackResp struct {
				Track struct {
					Copyright   string `json:"copyright"`
					Publisher   string `json:"publisher"`
					Composer    string `json:"composer"`
					TotalDiscs  int    `json:"total_discs"`
					TotalTracks int    `json:"total_tracks"`
					TrackNumber int    `json:"track_number"`
					ReleaseDate string `json:"release_date"`
				} `json:"track"`
			}
			if jsonData, jsonErr := json.Marshal(trackData); jsonErr == nil {
				if json.Unmarshal(jsonData, &trackResp) == nil {

					if req.Copyright == "" && trackResp.Track.Copyright != "" {
						req.Copyright = trackResp.Track.Copyright
					}
					if req.Publisher == "" && trackResp.Track.Publisher != "" {
						req.Publisher = trackResp.Track.Publisher
					}
					if req.Composer == "" && trackResp.Track.Composer != "" {
						req.Composer = trackResp.Track.Composer
					}
					if req.SpotifyTotalDiscs == 0 && trackResp.Track.TotalDiscs > 0 {
						req.SpotifyTotalDiscs = trackResp.Track.TotalDiscs
					}
					if req.SpotifyTotalTracks == 0 && trackResp.Track.TotalTracks > 0 {
						req.SpotifyTotalTracks = trackResp.Track.TotalTracks
					}
					if req.SpotifyTrackNumber == 0 && trackResp.Track.TrackNumber > 0 {
						req.SpotifyTrackNumber = trackResp.Track.TrackNumber
					}
					if req.ReleaseDate == "" && trackResp.Track.ReleaseDate != "" {
						req.ReleaseDate = trackResp.Track.ReleaseDate
					}
				}
			}
		}
	}

	if strings.Contains(req.FilenameFormat, "{") {
		artistsForTokens := req.Artists
		if strings.TrimSpace(artistsForTokens) == "" {
			artistsForTokens = req.ArtistName
		}
		req.FilenameFormat = backend.ApplyExtraFilenameTokens(req.FilenameFormat, artistsForTokens, req.SpotifyTotalTracks, req.SpotifyTotalDiscs)
		req.FilenameFormat = backend.ApplyFilenameContextTokens(req.FilenameFormat, req.Category, req.PlaylistName, req.PlaylistOwner, req.UPC)
	}

	if req.TrackName != "" && req.ArtistName != "" {
		expectedFilename := backend.BuildExpectedFilename(req.TrackName, req.ArtistName, req.AlbumName, req.AlbumArtist, req.ReleaseDate, req.FilenameFormat, req.PlaylistName, req.PlaylistOwner, req.TrackNumber, req.Position, req.SpotifyDiscNumber, req.SpotifyTotalDiscs, req.UseAlbumTrackNumber, req.ISRC)
		expectedPath := filepath.Join(req.OutputDir, expectedFilename)

		if !backend.GetRedownloadWithSuffixSetting() {
			if fileInfo, err := os.Stat(expectedPath); err == nil && fileInfo.Size() > 100*1024 {

				backend.SkipDownloadItem(itemID, expectedPath)
				return DownloadResponse{
					Success:       true,
					Message:       "File already exists",
					File:          expectedPath,
					AlreadyExists: true,
					ItemID:        itemID,
				}, nil
			}
		}
	}

	lyricsChan := make(chan string, 1)
	isrcChan := make(chan string, 1)

	if req.SpotifyID != "" {
		if req.EmbedLyrics {
			go func() {
				client := backend.NewLyricsClient()
				resp, _, err := client.FetchLyricsAllSources(req.SpotifyID, req.TrackName, req.ArtistName, req.AlbumName, req.Duration)
				if err == nil && resp != nil && len(resp.Lines) > 0 {
					lrc := client.ConvertToLRC(resp, req.TrackName, req.ArtistName)
					lyricsChan <- lrc
				} else {
					lyricsChan <- ""
				}
			}()
		} else {
			close(lyricsChan)
		}

		if req.Service == "qobuz" {
			go func() {
				client := backend.NewSongLinkClientContext(itemCtx)
				isrc, err := client.GetISRCDirect(req.SpotifyID)
				if err != nil {
					backend.Dbgf("Warning: failed to resolve ISRC for Qobuz: %v\n", err)
				}
				isrcChan <- isrc
			}()
		} else {
			close(isrcChan)
		}
	} else {
		close(lyricsChan)
		close(isrcChan)
	}

	switch req.Service {
	case "amazon", "tidal", "qobuz":
	default:
		return DownloadResponse{
			Success: false,
			Error:   fmt.Sprintf("Unknown service: %s", req.Service),
		}, fmt.Errorf("unknown service: %s", req.Service)
	}

	fromSource := a.downloadFromSource
	if a.sourceDownloader != nil {
		fromSource = a.sourceDownloader
	}
	filename, sourceURL, sourceLabel, err = fromSource(itemCtx, &req, metadataSeparator, spotifyURL, isrcChan)

	if err != nil {
		// Any failure once the item is cancelled is the cancellation, even
		// when a source wrapped it beyond recognition.
		if backend.IsDownloadCancelledError(err) || itemCtx.Err() != nil {
			if filename != "" && !strings.HasPrefix(filename, "EXISTS:") {
				cleanupInvalidDownloadArtifacts(filename)
			}
			return cancelled()
		}

		if !req.QueueAttempt {
			backend.FailDownloadItem(itemID, fmt.Sprintf("Download failed: %v", err))
		}

		if filename != "" && !strings.HasPrefix(filename, "EXISTS:") {

			if _, statErr := os.Stat(filename); statErr == nil {
				backend.Dbgf("Removing corrupted/partial file after failed download: %s\n", filename)
				if removeErr := os.Remove(filename); removeErr != nil {
					backend.Dbgf("Warning: Failed to remove corrupted file %s: %v\n", filename, removeErr)
				}
			}
		}

		return DownloadResponse{
			Success: false,
			Error:   fmt.Sprintf("Download failed: %v", err),
			ItemID:  itemID,
		}, err
	}

	alreadyExists := false
	if strings.HasPrefix(filename, "EXISTS:") {
		alreadyExists = true
		filename = strings.TrimPrefix(filename, "EXISTS:")
	}

	// From here a file exists. Until CommitItemDownload succeeds, a
	// cancelled item discards what this call produced (never a file that
	// was already there) and reports the cancellation instead.
	var createdCover string
	discard := func() (DownloadResponse, error) {
		if !alreadyExists {
			cleanupInvalidDownloadArtifacts(filename, createdCover)
		}
		return cancelled()
	}
	a.downloadStage(itemID, "transferred")
	if itemCtx.Err() != nil {
		return discard()
	}

	if !alreadyExists {
		validated, validationErr := backend.ValidateDownloadedTrackDuration(filename, req.Duration)
		if validationErr != nil {
			cleanupInvalidDownloadArtifacts(filename)
			errorMessage := validationErr.Error()
			if !req.QueueAttempt {
				backend.FailDownloadItem(itemID, errorMessage)
			}
			return DownloadResponse{
				Success: false,
				Error:   errorMessage,
				ItemID:  itemID,
			}, errors.New(errorMessage)
		}
		if !validated {
			backend.Dbgf("[DownloadValidation] Skipped duration validation for %s (expected=%ds)\n", filename, req.Duration)
		}
	}

	a.downloadStage(itemID, "validated")
	if itemCtx.Err() != nil {
		return discard()
	}

	if !alreadyExists && req.SpotifyID != "" && req.EmbedLyrics && (strings.HasSuffix(filename, ".flac") || strings.HasSuffix(filename, ".mp3") || strings.HasSuffix(filename, ".m4a")) {
		backend.Dbgf("\nWaiting for lyrics fetch to complete...\n")
		var lyrics string
		select {
		case lyrics = <-lyricsChan:
		case <-itemCtx.Done():
		}
		if lyrics != "" {
			backend.Dbgf("\n--- Full LRC Content ---\n")
			backend.Dbgln(lyrics)
			backend.Dbgf("--- End LRC Content ---\n\n")

			backend.Dbgf("Embedding into: %s\n", filename)

			if err := backend.EmbedLyricsOnlyUniversal(filename, lyrics); err != nil {
				backend.Dbgf("Failed to embed lyrics: %v\n", err)
			} else {
				backend.Dbgf("Lyrics embedded successfully!\n")
			}
		} else {
			backend.Dbgln("No lyrics found to embed.")
		}
	} else {

		select {
		case <-lyricsChan:
		default:
		}
	}

	if itemCtx.Err() != nil {
		return discard()
	}

	if !alreadyExists {
		backend.TagReleaseType(itemCtx, filename, req.SpotifyID)
	}

	message := "Download completed successfully"
	if alreadyExists {
		if !backend.CommitItemDownload(itemID) {
			return cancelled()
		}
		message = "File already exists"
		backend.SkipDownloadItem(itemID, filename)
	} else {
		if req.SaveCover && req.CoverURL != "" {
			coverStem := strings.TrimSuffix(filename, filepath.Ext(filename))
			// The cover may already exist under any image extension; only a
			// cover this download created is removed if it is cancelled.
			coverExisted := backend.ExistingImageFile(coverStem) != ""
			coverClient := backend.NewCoverClient()
			// Saved as <stem>.jpg/.png/.webp/.gif to match the validated format.
			if coverPath, coverErr := coverClient.DownloadCoverToPath(req.CoverURL, coverStem+".jpg", req.EmbedMaxQualityCover); coverErr != nil {
				backend.Dbgf("Warning: failed to save cover art: %v\n", coverErr)
			} else {
				backend.Dbgf("Cover art saved: %s\n", coverPath)
				if !coverExisted {
					createdCover = coverPath
				}
			}
		}

		if strings.EqualFold(filepath.Ext(filename), ".flac") && req.CoverURL != "" {
			coverClient := backend.NewCoverClient()
			if iconErr := coverClient.ApplyMacOSFLACFileIcon(filename, req.CoverURL, 256, req.EmbedMaxQualityCover); iconErr != nil {
				backend.Dbgf("Warning: failed to set macOS FLAC file icon: %v\n", iconErr)
			} else {
				backend.Dbgf("macOS FLAC file icon set: %s\n", filename)
			}
		}

		a.downloadStage(itemID, "finalizing")
		if !backend.CommitItemDownload(itemID) {
			return discard()
		}

		if fileInfo, statErr := os.Stat(filename); statErr == nil {
			finalSize := float64(fileInfo.Size()) / (1024 * 1024)
			backend.CompleteDownloadItem(itemID, filename, finalSize)
		} else {

			backend.CompleteDownloadItem(itemID, filename, 0)
		}

		fPath, track, artist, album, sID, cover, format, source := filename, req.TrackName, req.ArtistName, req.AlbumName, req.SpotifyID, req.CoverURL, req.AudioFormat, req.Service
		a.libraryJob(func() {
			time.Sleep(2 * time.Second)

			quality := "Unknown"
			durationStr := "0:00"

			meta, err := backend.GetTrackMetadata(fPath)
			if err == nil {
				if meta.Bitrate > 0 {
					quality = fmt.Sprintf("%dkbps/%.1fkHz", meta.Bitrate/1000, float64(meta.SampleRate)/1000.0)
				} else if meta.SampleRate > 0 {
					quality = fmt.Sprintf("%.1fkHz", float64(meta.SampleRate)/1000.0)
				}
				d := int(meta.Duration)
				durationStr = fmt.Sprintf("%d:%02d", d/60, d%60)
			} else {
				backend.Dbgf("[History] Failed to get metadata for %s: %v\n", fPath, err)
			}

			item := backend.HistoryItem{
				SpotifyID:   sID,
				Title:       track,
				Artists:     artist,
				Album:       album,
				DurationStr: durationStr,
				CoverURL:    cover,
				Quality:     quality,
				Path:        fPath,
				Source:      source,
			}

			item.Format = strings.ToUpper(strings.TrimSpace(format))

			if ext := filepath.Ext(fPath); len(ext) > 1 {
				item.Format = strings.ToUpper(ext[1:])
			}

			switch item.Format {
			case "6", "7", "27", "LOSSLESS", "HI_RES", "HI_RES_LOSSLESS":
				item.Format = "FLAC"
			case "ALAC", "APPLE", "ATMOS", "M4A-AAC", "M4A-ALAC":
				item.Format = "M4A"
			}

			backend.AddHistoryItem(item, "Kazoo")
		})
	}

	// Fresh downloads land in the library immediately — no manual rescan.
	importDir, importPath := req.OutputDir, filename
	a.libraryJob(func() {
		backend.ImportDownloadedFile(importDir, importPath)
		// Can take minutes, so it is not a library job to wait for.
		go backend.FinishDownloadGenre(importPath)
	})

	return DownloadResponse{
		Success:       true,
		Message:       message,
		File:          filename,
		AlreadyExists: alreadyExists,
		ItemID:        itemID,
		SourceURL:     sourceURL,
		SourceLabel:   sourceLabel,
	}, nil
}

// sourceDownloadFunc runs one source's transfer, transcode and tagging
// and returns the produced file ("EXISTS:"-prefixed when the source found
// it already present).
type sourceDownloadFunc func(ctx context.Context, req *DownloadRequest, metadataSeparator, spotifyURL string, isrcChan <-chan string) (filename, sourceURL, sourceLabel string, err error)

// newTidalDownloader asks the independent Tidal gateways before the shared
// community sources, unless the user configured their own Tidal instance.
func newTidalDownloader(customAPIURL string) *backend.TidalDownloader {
	downloader := backend.NewTidalDownloader(customAPIURL)
	downloader.SetHifiFirst(strings.TrimSpace(customAPIURL) == "")
	return downloader
}

// downloadFromSource is the production sourceDownloadFunc. Its network
// transfers and FFmpeg runs are bound to the executing item's context
// (see backend/download_cancel.go); ctx covers the waits made here.
func (a *App) downloadFromSource(ctx context.Context, req *DownloadRequest, metadataSeparator, spotifyURL string, isrcChan <-chan string) (filename, sourceURL, sourceLabel string, err error) {
	// Tidal and Qobuz render the filename template without playlist context;
	// fill {playlist}/{creator} here (on a copy) so their files match the
	// existence check. Amazon receives the playlist itself.
	if req.Service != "amazon" && (strings.Contains(req.FilenameFormat, "{playlist}") || strings.Contains(req.FilenameFormat, "{creator}")) {
		filled := *req
		filled.FilenameFormat = strings.NewReplacer(
			"{playlist}", backend.SanitizeFilename(req.PlaylistName),
			"{creator}", backend.SanitizeFilename(req.PlaylistOwner),
		).Replace(req.FilenameFormat)
		req = &filled
	}
	switch req.Service {
	case "amazon":

		downloader := backend.NewAmazonDownloader()
		if req.ServiceURL != "" {
			filename, err = downloader.DownloadByURL(req.ServiceURL, req.OutputDir, req.AudioFormat, req.FilenameFormat, req.PlaylistName, req.PlaylistOwner, req.TrackNumber, req.Position, req.TrackName, req.ArtistName, req.AlbumName, req.AlbumArtist, req.ReleaseDate, req.CoverURL, req.SpotifyTrackNumber, req.SpotifyDiscNumber, req.SpotifyTotalTracks, req.EmbedMaxQualityCover, req.SpotifyTotalDiscs, req.Copyright, req.Publisher, req.Composer, metadataSeparator, req.ISRC, spotifyURL, req.UseFirstArtistOnly, req.UseSingleGenre, req.EmbedGenre)
		} else {
			filename, err = downloader.DownloadBySpotifyID(req.SpotifyID, req.OutputDir, req.AudioFormat, req.FilenameFormat, req.PlaylistName, req.PlaylistOwner, req.TrackNumber, req.Position, req.TrackName, req.ArtistName, req.AlbumName, req.AlbumArtist, req.ReleaseDate, req.CoverURL, req.SpotifyTrackNumber, req.SpotifyDiscNumber, req.SpotifyTotalTracks, req.EmbedMaxQualityCover, req.SpotifyTotalDiscs, req.Copyright, req.Publisher, req.Composer, metadataSeparator, req.ISRC, spotifyURL, req.UseFirstArtistOnly, req.UseSingleGenre, req.EmbedGenre)
		}
		sourceURL = downloader.SourceURL

	case "tidal":
		downloader := newTidalDownloader(req.TidalAPIURL)
		if req.ServiceURL != "" {
			filename, err = downloader.DownloadByURL(req.ServiceURL, req.OutputDir, req.AudioFormat, req.FilenameFormat, req.TrackNumber, req.Position, req.TrackName, req.ArtistName, req.AlbumName, req.AlbumArtist, req.ReleaseDate, req.UseAlbumTrackNumber, req.CoverURL, req.EmbedMaxQualityCover, req.SpotifyTrackNumber, req.SpotifyDiscNumber, req.SpotifyTotalTracks, req.SpotifyTotalDiscs, req.Copyright, req.Publisher, req.Composer, metadataSeparator, req.ISRC, spotifyURL, req.AllowFallback, req.UseFirstArtistOnly, req.UseSingleGenre, req.EmbedGenre)
		} else {
			filename, err = downloader.Download(req.SpotifyID, req.OutputDir, req.AudioFormat, req.FilenameFormat, req.TrackNumber, req.Position, req.TrackName, req.ArtistName, req.AlbumName, req.AlbumArtist, req.ReleaseDate, req.UseAlbumTrackNumber, req.CoverURL, req.EmbedMaxQualityCover, req.SpotifyTrackNumber, req.SpotifyDiscNumber, req.SpotifyTotalTracks, req.SpotifyTotalDiscs, req.Copyright, req.Publisher, req.Composer, metadataSeparator, req.ISRC, spotifyURL, req.AllowFallback, req.UseFirstArtistOnly, req.UseSingleGenre, req.EmbedGenre)
		}
		sourceURL = downloader.SourceURL

	case "qobuz":

		isrc := strings.TrimSpace(req.ISRC)
		if isrc == "" {
			backend.Dbgln("Waiting for ISRC (Qobuz dependency)...")
			select {
			case isrc = <-isrcChan:
			case <-ctx.Done():
				return "", "", "", backend.ErrDownloadCancelled
			}
		}
		downloader := backend.NewQobuzDownloader()
		if strings.HasPrefix(strings.TrimRight(strings.TrimSpace(req.QobuzAPIURL), "/"), "https://") {
			downloader.SetCustomAPIURL(req.QobuzAPIURL)
		}
		downloader.ExpectedDurationSec = req.Duration
		quality := req.AudioFormat
		if quality == "" {
			quality = "6"
		}
		filename, err = downloader.DownloadTrackWithISRC(isrc, req.OutputDir, quality, req.FilenameFormat, req.TrackNumber, req.Position, req.TrackName, req.ArtistName, req.AlbumName, req.AlbumArtist, req.ReleaseDate, req.UseAlbumTrackNumber, req.CoverURL, req.EmbedMaxQualityCover, req.SpotifyTrackNumber, req.SpotifyDiscNumber, req.SpotifyTotalTracks, req.SpotifyTotalDiscs, req.Copyright, req.Publisher, req.Composer, metadataSeparator, spotifyURL, req.AllowFallback, req.UseFirstArtistOnly, req.UseSingleGenre, req.EmbedGenre)
		sourceURL = downloader.SourceURL
		sourceLabel = downloader.SourceLabel

	default:
		err = fmt.Errorf("unknown service: %s", req.Service)
	}
	return filename, sourceURL, sourceLabel, err
}

func (a *App) OpenFolder(path string) error {
	if path == "" {
		return fmt.Errorf("path is required")
	}

	err := backend.OpenFolderInExplorer(path)
	if err != nil {
		return fmt.Errorf("failed to open folder: %v", err)
	}

	return nil
}

func (a *App) OpenConfigFolder() error {
	configDir, err := backend.EnsureAppDir()
	if err != nil {
		return fmt.Errorf("failed to create config directory: %v", err)
	}
	return backend.OpenFolderInExplorer(configDir)
}

func (a *App) SelectFolder(defaultPath string) (string, error) {
	if a.serveMode {
		return "", fmt.Errorf("folder picker not available in server mode")
	}
	return backend.SelectFolderDialog(a.ctx, defaultPath)
}

func (a *App) SelectFile() (string, error) {
	if a.serveMode {
		return "", fmt.Errorf("file picker not available in server mode")
	}
	return backend.SelectFileDialog(a.ctx)
}

func (a *App) GetDefaults() map[string]string {
	return map[string]string{
		"downloadPath": backend.GetDefaultMusicPath(),
	}
}

func (a *App) GetDownloadProgress() backend.ProgressInfo {
	return backend.GetDownloadProgress()
}

func (a *App) GetDownloadQueue() backend.DownloadQueueInfo {
	return backend.GetDownloadQueue()
}

// GetDownloadQueueChanges leaves the list out when the page already has the
// version it names.
func (a *App) GetDownloadQueueChanges(known string) backend.DownloadQueueInfo {
	return backend.GetDownloadQueueChanges(known)
}

// GetDownloadQueueCounts is a lightweight poll target for the sidebar badge.
func (a *App) GetDownloadQueueCounts() map[string]int {
	queued, downloading := backend.GetDownloadQueueCounts()
	return map[string]int{"queued": queued, "downloading": downloading}
}

// ClearCompletedDownloads drops finished rows. A failure to save the change
// is returned, never reported as success.
func (a *App) ClearCompletedDownloads() error {
	return backend.ClearDownloadQueue()
}

// ClearAllDownloads resets the queue. A failure to save the change is
// returned, never reported as success.
func (a *App) ClearAllDownloads() error {
	return backend.ClearAllDownloads()
}

func (a *App) AddToDownloadQueue(spotifyID, trackName, artistName, albumName string) string {
	itemID := fmt.Sprintf("%s-%d", spotifyID, time.Now().UnixNano())
	backend.AddToQueue(itemID, trackName, artistName, albumName, spotifyID)
	return itemID
}

// SetQueuePaused pauses/resumes the download queue (current file finishes,
// then everything holds until resumed).
func (a *App) SetQueuePaused(paused bool) {
	backend.SetQueuePaused(paused)
}

// RemoveDownloadItems deletes queue rows by id.
func (a *App) RemoveDownloadItems(ids []string) error {
	return backend.RemoveDownloadItems(ids)
}

// RequeueDownloadItems puts failed/skipped rows back to queued.
func (a *App) RequeueDownloadItems(ids []string) error {
	return backend.RequeueDownloadItems(ids)
}

// GetQueueItemStatus returns a queue item's status ("" if removed).
func (a *App) GetQueueItemStatus(id string) string {
	return backend.GetQueueItemStatus(id)
}

func (a *App) MarkDownloadItemFailed(itemID, errorMsg string) {
	backend.FailDownloadItem(itemID, errorMsg)
}

func (a *App) CancelAllQueuedItems() {
	backend.CancelAllQueuedItems()
}

func (a *App) ForceStopDownloads() {
	backend.ForceStopActiveDownloads()
}

func (a *App) ExportFailedDownloads() (string, error) {
	if a.serveMode {
		return "", fmt.Errorf("save dialog not available in server mode")
	}
	queueInfo := backend.GetDownloadQueue()
	if c := a.home.Load(); c != nil {
		queueInfo = backend.DownloadQueueInfo{}
		if err := c.callInto(context.Background(), "GetDownloadQueue", &queueInfo); err != nil {
			return "", err
		}
	}
	var failedItems []string

	hasFailed := false
	for _, item := range queueInfo.Queue {
		if item.Status == backend.StatusFailed {
			hasFailed = true
			break
		}
	}

	if !hasFailed {
		return "No failed downloads to export.", nil
	}

	failedItems = append(failedItems, fmt.Sprintf("Failed Downloads Report - %s", time.Now().Format("2006-01-02 15:04:05")))
	failedItems = append(failedItems, strings.Repeat("-", 50))
	failedItems = append(failedItems, "")

	count := 0
	for _, item := range queueInfo.Queue {
		if item.Status == backend.StatusFailed {
			count++
			line := fmt.Sprintf("%d. %s - %s", count, item.TrackName, item.ArtistName)
			if item.AlbumName != "" {
				line += fmt.Sprintf(" (%s)", item.AlbumName)
			}
			failedItems = append(failedItems, line)
			failedItems = append(failedItems, fmt.Sprintf("   Error: %s", item.ErrorMessage))

			if item.SpotifyID != "" {
				failedItems = append(failedItems, fmt.Sprintf("   ID: %s", item.SpotifyID))
				failedItems = append(failedItems, fmt.Sprintf("   URL: https://open.spotify.com/track/%s", item.SpotifyID))
			}
			failedItems = append(failedItems, "")
		}
	}

	content := strings.Join(failedItems, "\n")
	defaultFilename := fmt.Sprintf("Kazoo_%s_Failed.txt", time.Now().Format("20060102_150405"))

	path, err := runtime.SaveFileDialog(a.ctx, runtime.SaveDialogOptions{
		DefaultFilename: defaultFilename,
		Title:           "Export Failed Downloads",
		Filters: []runtime.FileFilter{
			{
				DisplayName: "Text Files (*.txt)",
				Pattern:     "*.txt",
			},
		},
	})

	if err != nil {
		return "", fmt.Errorf("failed to open save dialog: %v", err)
	}

	if path == "" {
		return "Export cancelled", nil
	}

	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		return "", fmt.Errorf("failed to write file: %v", err)
	}

	return fmt.Sprintf("Successfully exported %d failed downloads to %s", count, path), nil
}

func (a *App) CheckAPIStatus(apiType string, apiURL string) bool {
	isOnline, err := runWithTimeout(checkOperationTimeout, func(ctx context.Context) (bool, error) {
		switch apiType {
		case "tidal":
			return checkGroupedAPIStatus(ctx, "tidal", buildTidalStatusCheckURLs(apiURL)), nil
		case "qobuz", "qbz":
			return checkGroupedAPIStatus(ctx, "qobuz", buildQobuzStatusCheckURLs(apiURL)), nil
		case "amazon":
			return checkGroupedAPIStatus(ctx, "amazon", buildAmazonStatusCheckURLs(apiURL)), nil
		case "lrclib":
			return checkGroupedAPIStatus(ctx, "lrclib", buildLRCLIBStatusCheckURLs(apiURL)), nil
		case "musicbrainz":
			return checkGroupedAPIStatus(ctx, "musicbrainz", buildMusicBrainzStatusCheckURLs(apiURL)), nil
		default:
			return checkGroupedAPIStatus(ctx, apiType, []string{strings.TrimSpace(apiURL)}), nil
		}
	})
	if err != nil {
		if apiType == "musicbrainz" {
			backend.SetMusicBrainzStatusCheckResult(false)
		}
		backend.Dbgf("CheckAPIStatus timeout/error for %s (%s): %v\n", apiType, apiURL, err)
		return false
	}

	if apiType == "musicbrainz" {
		backend.SetMusicBrainzStatusCheckResult(isOnline)
	}

	return isOnline
}

func (a *App) CheckAPIStatusReport(apiType string, apiURL string) APIStatusReport {
	report, err := runWithTimeout(checkOperationTimeout, func(ctx context.Context) (APIStatusReport, error) {
		switch apiType {
		case "tidal":
			return buildGroupedAPIStatusReport(ctx, "tidal", buildTidalStatusCheckURLs(apiURL), false), nil
		case "qobuz", "qbz":
			return buildGroupedAPIStatusReport(ctx, "qobuz", buildQobuzStatusCheckURLs(apiURL), false), nil
		case "amazon":
			return buildGroupedAPIStatusReport(ctx, "amazon", buildAmazonStatusCheckURLs(apiURL), false), nil
		case "lrclib":
			return buildGroupedAPIStatusReport(ctx, "lrclib", buildLRCLIBStatusCheckURLs(apiURL), false), nil
		case "musicbrainz":
			return buildGroupedAPIStatusReport(ctx, "musicbrainz", buildMusicBrainzStatusCheckURLs(apiURL), false), nil
		default:
			return buildGroupedAPIStatusReport(ctx, apiType, []string{strings.TrimSpace(apiURL)}, false), nil
		}
	})
	if err != nil {
		return APIStatusReport{
			Type:       apiType,
			Online:     false,
			RequireAll: apiType == "qobuz" || apiType == "qbz",
			Details: []APIStatusTargetResult{{
				Target:  strings.TrimSpace(apiURL),
				Label:   describeAPIStatusTarget(apiType, apiURL),
				Online:  false,
				Message: err.Error(),
			}},
		}
	}
	return report
}

func fetchKazooStatusPayload(ctx context.Context, statusURL string) (map[string]string, error) {
	parsedURL, err := url.Parse(statusURL)
	if err != nil {
		return nil, err
	}
	query := parsedURL.Query()
	query.Set("t", fmt.Sprintf("%d", time.Now().UnixMilli()))
	parsedURL.RawQuery = query.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, parsedURL.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/146.0.0.0 Safari/537.36")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Cache-Control", "no-cache")
	req.Header.Set("Pragma", "no-cache")

	client := &http.Client{Timeout: checkOperationTimeout}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, kazooStatusPayloadMaxBytes))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("Kazoo status returned %d: %s", resp.StatusCode, previewResponseBody(body, 200))
	}

	var payload map[string]string
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, err
	}
	if payload == nil {
		return map[string]string{}, nil
	}
	return payload, nil
}

func (a *App) FetchKazooStatusPayload(kind string) (map[string]string, error) {
	var statusURL string
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "next":
		statusURL = kazooNextStatusURL
	case "current":
		statusURL = kazooCurrentStatusURL
	default:
		return nil, fmt.Errorf("unknown Kazoo status payload: %s", kind)
	}

	return runWithTimeout(checkOperationTimeout, func(ctx context.Context) (map[string]string, error) {
		return fetchKazooStatusPayload(ctx, statusURL)
	})
}
func (a *App) CheckCustomTidalAPI(apiURL string) bool {
	type tidalProbeResponse struct {
		Version string `json:"version"`
		Data    struct {
			TrackID           int64  `json:"trackId"`
			AssetPresentation string `json:"assetPresentation"`
			ManifestMimeType  string `json:"manifestMimeType"`
			Manifest          string `json:"manifest"`
		} `json:"data"`
	}
	type tidalLegacyResponse struct {
		OriginalTrackURL string `json:"OriginalTrackUrl"`
	}

	apiURL = strings.TrimRight(strings.TrimSpace(apiURL), "/")
	if apiURL == "" {
		return false
	}

	const probeTrackID int64 = 441821360
	probeURL := fmt.Sprintf("%s/track/?id=%d&quality=LOSSLESS", apiURL, probeTrackID)

	req, err := http.NewRequest(http.MethodGet, probeURL, nil)
	if err != nil {
		backend.Dbgf("[CheckCustomTidalAPI] Failed to create request for %s: %v\n", apiURL, err)
		return false
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/146.0.0.0 Safari/537.36")
	req.Header.Set("Accept", "application/json")

	client := &http.Client{Timeout: 12 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		backend.Dbgf("[CheckCustomTidalAPI] Probe request failed for %s: %v\n", apiURL, err)
		return false
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		backend.Dbgf("[CheckCustomTidalAPI] Failed to read probe response for %s: %v\n", apiURL, err)
		return false
	}
	if resp.StatusCode != http.StatusOK {
		backend.Dbgf("[CheckCustomTidalAPI] Probe returned status %d for %s: %s\n", resp.StatusCode, apiURL, previewResponseBody(body, 200))
		return false
	}

	var probe tidalProbeResponse
	if err := json.Unmarshal(body, &probe); err == nil {
		assetPresentation := strings.ToUpper(strings.TrimSpace(probe.Data.AssetPresentation))
		switch assetPresentation {
		case "FULL":
			if strings.TrimSpace(probe.Data.Manifest) != "" {
				backend.Dbgf("[CheckCustomTidalAPI] Tidal API is ONLINE for %s (assetPresentation=%s)\n", apiURL, assetPresentation)
				return true
			}
			backend.Dbgf("[CheckCustomTidalAPI] Probe returned FULL without manifest for %s\n", apiURL)
			return false
		case "PREVIEW":
			backend.Dbgf("[CheckCustomTidalAPI] Probe returned PREVIEW for %s\n", apiURL)
			return false
		case "":

		default:
			backend.Dbgf("[CheckCustomTidalAPI] Probe returned unsupported assetPresentation=%s for %s\n", assetPresentation, apiURL)
			return false
		}
	}

	var legacy []tidalLegacyResponse
	if err := json.Unmarshal(body, &legacy); err == nil {
		for _, item := range legacy {
			if strings.TrimSpace(item.OriginalTrackURL) != "" {
				backend.Dbgf("[CheckCustomTidalAPI] Tidal API is ONLINE for %s (legacy response)\n", apiURL)
				return true
			}
		}
	}

	backend.Dbgf("[CheckCustomTidalAPI] Probe response was unusable for %s: %s\n", apiURL, previewResponseBody(body, 200))
	return false
}

func (a *App) CheckCustomQobuzAPI(apiURL string) bool {
	apiURL = strings.TrimRight(strings.TrimSpace(apiURL), "/")
	if !strings.HasPrefix(apiURL, "https://") {
		return false
	}

	const probeTrackID int64 = 64868955
	probeURL := fmt.Sprintf("%s/api/download-music?track_id=%d&quality=27", apiURL, probeTrackID)

	req, err := http.NewRequest(http.MethodGet, probeURL, nil)
	if err != nil {
		backend.Dbgf("[CheckCustomQobuzAPI] Failed to create request for %s: %v\n", apiURL, err)
		return false
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/146.0.0.0 Safari/537.36")
	req.Header.Set("Accept", "application/json")

	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		backend.Dbgf("[CheckCustomQobuzAPI] Probe request failed for %s: %v\n", apiURL, err)
		return false
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		backend.Dbgf("[CheckCustomQobuzAPI] Failed to read probe response for %s: %v\n", apiURL, err)
		return false
	}
	if resp.StatusCode != http.StatusOK {
		backend.Dbgf("[CheckCustomQobuzAPI] Probe returned status %d for %s: %s\n", resp.StatusCode, apiURL, previewResponseBody(body, 200))
		return false
	}

	var probe struct {
		Success bool `json:"success"`
		Data    struct {
			URL string `json:"url"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &probe); err != nil {
		backend.Dbgf("[CheckCustomQobuzAPI] Failed to decode probe response for %s: %v\n", apiURL, err)
		return false
	}
	if probe.Success && strings.TrimSpace(probe.Data.URL) != "" {
		backend.Dbgf("[CheckCustomQobuzAPI] Qobuz instance is ONLINE for %s\n", apiURL)
		return true
	}

	backend.Dbgf("[CheckCustomQobuzAPI] Probe response was unusable for %s: %s\n", apiURL, previewResponseBody(body, 200))
	return false
}

func buildTidalStatusCheckURLs(apiURL string) []string {
	apiURL = strings.TrimRight(strings.TrimSpace(apiURL), "/")
	if apiURL == "" {
		return nil
	}
	return []string{fmt.Sprintf("%s/track/?id=441821360&quality=HI_RES_LOSSLESS", apiURL)}
}

func buildQobuzStatusCheckURLs(apiURL string) []string {
	if trimmed := strings.TrimSpace(apiURL); trimmed != "" {
		return []string{trimmed}
	}

	return []string{backend.GetZarzHealthURL()}
}

func buildAmazonStatusCheckURLs(apiURL string) []string {
	baseURL := strings.TrimRight(strings.TrimSpace(apiURL), "/")
	if baseURL == "" {
		return []string{backend.GetZarzHealthURL()}
	}
	return []string{fmt.Sprintf("%s/status", baseURL)}
}

func buildLRCLIBStatusCheckURLs(apiURL string) []string {
	baseURL := strings.TrimRight(strings.TrimSpace(apiURL), "/")
	if baseURL == "" {
		baseURL = "https://lrclib.net"
	}
	return []string{fmt.Sprintf("%s/api/search?artist_name=Adele&track_name=Hello", baseURL)}
}

func buildMusicBrainzStatusCheckURLs(apiURL string) []string {
	baseURL := strings.TrimRight(strings.TrimSpace(apiURL), "/")
	if baseURL == "" {
		baseURL = "https://musicbrainz.org"
	}
	return []string{fmt.Sprintf("%s/ws/2/recording?query=%s&fmt=json&limit=1", baseURL, url.QueryEscape(`recording:"Hello" AND artist:"Adele"`))}
}

// checkGroupedAPIStatus reports whether any target is online. The first
// online answer cancels the remaining probes.
func checkGroupedAPIStatus(ctx context.Context, apiType string, checkURLs []string) bool {
	filtered := make([]string, 0, len(checkURLs))
	for _, rawURL := range checkURLs {
		url := strings.TrimSpace(rawURL)
		if url == "" {
			continue
		}
		filtered = append(filtered, url)
	}

	if len(filtered) == 0 {
		return false
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	results := make(chan bool, len(filtered))
	var wg sync.WaitGroup

	for _, checkURL := range filtered {
		wg.Add(1)
		go func(target string) {
			defer wg.Done()
			results <- checkSingleAPIStatus(ctx, apiType, target)
		}(checkURL)
	}

	go func() {
		wg.Wait()
		close(results)
	}()

	for online := range results {
		if online {
			return true
		}
	}

	return false
}

func buildGroupedAPIStatusReport(ctx context.Context, apiType string, checkURLs []string, requireAll bool) APIStatusReport {
	filtered := make([]string, 0, len(checkURLs))
	for _, rawURL := range checkURLs {
		target := strings.TrimSpace(rawURL)
		if target == "" {
			continue
		}
		filtered = append(filtered, target)
	}

	report := APIStatusReport{
		Type:       apiType,
		Online:     !requireAll,
		RequireAll: requireAll,
		Details:    make([]APIStatusTargetResult, len(filtered)),
	}

	if len(filtered) == 0 {
		report.Online = false
		return report
	}

	var wg sync.WaitGroup
	for index, target := range filtered {
		wg.Add(1)
		go func(idx int, rawTarget string) {
			defer wg.Done()
			report.Details[idx] = checkSingleAPIStatusDetailed(ctx, apiType, rawTarget)
		}(index, target)
	}
	wg.Wait()

	if requireAll {
		report.Online = true
		for _, detail := range report.Details {
			if !detail.Online {
				report.Online = false
				break
			}
		}
	} else {
		report.Online = false
		for _, detail := range report.Details {
			if detail.Online {
				report.Online = true
				break
			}
		}
	}

	return report
}

func describeAPIStatusTarget(apiType string, checkURL string) string {
	trimmedType := strings.TrimSpace(strings.ToLower(apiType))
	trimmedURL := strings.TrimSpace(checkURL)

	if trimmedURL != "" {
		if parsed, err := url.Parse(trimmedURL); err == nil && strings.TrimSpace(parsed.Host) != "" {
			return strings.TrimSpace(parsed.Host)
		}
	}

	if trimmedType == "" {
		return "Unknown"
	}

	return strings.ToUpper(trimmedType)
}

func checkSingleAPIStatusDetailed(ctx context.Context, apiType string, checkURL string) APIStatusTargetResult {
	result := APIStatusTargetResult{
		Target: strings.TrimSpace(checkURL),
		Label:  describeAPIStatusTarget(apiType, checkURL),
	}

	client := &http.Client{Timeout: 4 * time.Second}
	trimmedType := strings.TrimSpace(strings.ToLower(apiType))

	req, err := backend.NewRequestWithDefaultHeaders(http.MethodGet, checkURL, nil)
	if err != nil {
		result.Message = fmt.Sprintf("failed to create request: %v", err)
		return result
	}
	req = req.WithContext(ctx)

	resp, err := client.Do(req)
	if err != nil {
		result.Message = fmt.Sprintf("request failed: %v", err)
		return result
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 2048))
	if err != nil {
		result.Message = fmt.Sprintf("failed to read response: %v", err)
		return result
	}

	// The zarz gateway health check answers for Amazon as a whole; only a
	// custom Amazon instance reports amazonMusic separately.
	if backend.IsZarzHealthURL(checkURL) {
		trimmedType = "zarz"
	}

	switch trimmedType {
	case "amazon":
		if resp.StatusCode == http.StatusOK && strings.Contains(string(body), `"amazonMusic":"up"`) {
			result.Online = true
			result.Message = `amazonMusic="up"`
			return result
		}
		if resp.StatusCode != http.StatusOK {
			result.Message = fmt.Sprintf("HTTP %d: %s", resp.StatusCode, previewResponseBody(body, 160))
			return result
		}
		result.Message = `amazonMusic was not reported as "up"`
		return result
	default:
		if resp.StatusCode == http.StatusOK {
			result.Online = true
			result.Message = fmt.Sprintf("HTTP %d", resp.StatusCode)
			return result
		}
		result.Message = fmt.Sprintf("HTTP %d: %s", resp.StatusCode, previewResponseBody(body, 160))
		return result
	}
}

func checkSingleAPIStatus(ctx context.Context, apiType string, checkURL string) bool {
	client := &http.Client{Timeout: 4 * time.Second}
	req, err := backend.NewRequestWithDefaultHeaders(http.MethodGet, checkURL, nil)
	if err != nil {
		return false
	}
	req = req.WithContext(ctx)

	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return false
	}

	statusCode := resp.StatusCode
	if backend.IsZarzHealthURL(checkURL) {
		return statusCode == http.StatusOK
	}
	switch apiType {
	case "amazon":
		return statusCode == http.StatusOK && strings.Contains(string(body), `"amazonMusic":"up"`)
	case "lrclib":
		return statusCode == http.StatusOK && containsLRCLIBResults(body)
	case "musicbrainz":
		return statusCode == http.StatusOK && containsMusicBrainzResults(body)
	default:
		return statusCode == http.StatusOK
	}
}

// Quit closes the desktop window through the Wails runtime, which then runs
// OnShutdown (app.shutdown). AUD-030: it used to panic. It is deliberately
// not on the serve-mode allowlist — a browser never controls the server
// process; serve mode is stopped by its operator (Ctrl+C / SIGTERM), which
// shuts down gracefully (runServe). Outside a live Wails window (serve mode,
// or before startup) runtime.Quit would log.Fatal, so it is a logged no-op.
func (a *App) Quit() {
	if a.serveMode || a.ctx == nil {
		backend.Dbgf("Quit ignored: no desktop window to close\n")
		return
	}
	runtime.Quit(a.ctx)
}

func (a *App) GetDownloadHistory() ([]backend.HistoryItem, error) {
	return backend.GetHistoryItems("Kazoo")
}

func (a *App) ClearDownloadHistory() error {
	return backend.ClearHistory("Kazoo")
}

func (a *App) DeleteDownloadHistoryItem(id string) error {
	return backend.DeleteHistoryItem(id, "Kazoo")
}

func (a *App) GetFetchHistory() ([]backend.FetchHistoryItem, error) {
	return backend.GetFetchHistoryItems("Kazoo")
}

func (a *App) AddFetchHistory(item backend.FetchHistoryItem) error {
	return backend.AddFetchHistoryItem(item, "Kazoo")
}

func (a *App) ClearFetchHistory() error {
	return backend.ClearFetchHistory("Kazoo")
}

func (a *App) DeleteFetchHistoryItem(id string) error {
	return backend.DeleteFetchHistoryItem(id, "Kazoo")
}

func (a *App) ClearFetchHistoryByType(itemType string) error {
	return backend.ClearFetchHistoryByType(itemType, "Kazoo")
}

func (a *App) GetRecentFetches() (string, error) {
	items, err := backend.LoadRecentFetches()
	if err != nil {
		return "", err
	}

	data, err := json.Marshal(items)
	if err != nil {
		return "", err
	}

	return string(data), nil
}

func (a *App) SaveRecentFetches(payload string) error {
	payload = strings.TrimSpace(payload)
	if payload == "" {
		payload = "[]"
	}

	var items []backend.RecentFetchItem
	if err := json.Unmarshal([]byte(payload), &items); err != nil {
		return err
	}

	return backend.SaveRecentFetches(items)
}

func (a *App) SaveSpectrumImage(audioFilePath string, base64Data string) (string, error) {
	if audioFilePath == "" || base64Data == "" {
		return "", fmt.Errorf("file path and image data are required")
	}

	base64Data = strings.TrimPrefix(base64Data, "data:image/png;base64,")

	data, err := base64.StdEncoding.DecodeString(base64Data)
	if err != nil {
		return "", fmt.Errorf("failed to decode base64 image: %v", err)
	}

	ext := filepath.Ext(audioFilePath)
	baseName := strings.TrimSuffix(filepath.Base(audioFilePath), ext)
	outPath := filepath.Join(filepath.Dir(audioFilePath), baseName+".png")

	err = os.WriteFile(outPath, data, 0644)
	if err != nil {
		return "", fmt.Errorf("failed to save image to disk: %v", err)
	}

	return outPath, nil
}

type LyricsDownloadRequest struct {
	SpotifyID           string `json:"spotify_id"`
	TrackName           string `json:"track_name"`
	ArtistName          string `json:"artist_name"`
	AlbumName           string `json:"album_name"`
	AlbumArtist         string `json:"album_artist"`
	ReleaseDate         string `json:"release_date"`
	ISRC                string `json:"isrc,omitempty"`
	OutputDir           string `json:"output_dir"`
	FilenameFormat      string `json:"filename_format"`
	TrackNumber         bool   `json:"track_number"`
	Position            int    `json:"position"`
	UseAlbumTrackNumber bool   `json:"use_album_track_number"`
	DiscNumber          int    `json:"disc_number"`
}

func (a *App) DownloadLyrics(req LyricsDownloadRequest) (backend.LyricsDownloadResponse, error) {
	if req.SpotifyID == "" {
		return backend.LyricsDownloadResponse{
			Success: false,
			Error:   "Spotify ID is required",
		}, fmt.Errorf("spotify ID is required")
	}

	client := backend.NewLyricsClient()
	backendReq := backend.LyricsDownloadRequest{
		SpotifyID:           req.SpotifyID,
		TrackName:           req.TrackName,
		ArtistName:          req.ArtistName,
		AlbumName:           req.AlbumName,
		AlbumArtist:         req.AlbumArtist,
		ReleaseDate:         req.ReleaseDate,
		ISRC:                req.ISRC,
		OutputDir:           req.OutputDir,
		FilenameFormat:      req.FilenameFormat,
		TrackNumber:         req.TrackNumber,
		Position:            req.Position,
		UseAlbumTrackNumber: req.UseAlbumTrackNumber,
		DiscNumber:          req.DiscNumber,
	}

	resp, err := client.DownloadLyrics(backendReq)
	if err != nil {
		return backend.LyricsDownloadResponse{
			Success: false,
			Error:   err.Error(),
		}, err
	}

	return *resp, nil
}

// DownloadLyricsForFile writes lyrics next to an already-downloaded audio
// file (same basename, .lrc). Used by the auto-download-lyrics setting.
func (a *App) DownloadLyricsForFile(audioPath, spotifyID, trackName, artistName, albumName string) (backend.LyricsDownloadResponse, error) {
	client := backend.NewLyricsClient()
	resp, err := client.DownloadLyricsForFile(audioPath, spotifyID, trackName, artistName, albumName)
	if err != nil {
		return backend.LyricsDownloadResponse{Success: false, Error: err.Error()}, nil
	}
	return *resp, nil
}

type CoverDownloadRequest struct {
	CoverURL       string `json:"cover_url"`
	TrackName      string `json:"track_name"`
	ArtistName     string `json:"artist_name"`
	AlbumName      string `json:"album_name"`
	AlbumArtist    string `json:"album_artist"`
	ReleaseDate    string `json:"release_date"`
	OutputDir      string `json:"output_dir"`
	FilenameFormat string `json:"filename_format"`
	TrackNumber    bool   `json:"track_number"`
	Position       int    `json:"position"`
	DiscNumber     int    `json:"disc_number"`
}

func (a *App) DownloadCover(req CoverDownloadRequest) (backend.CoverDownloadResponse, error) {
	if req.CoverURL == "" {
		return backend.CoverDownloadResponse{
			Success: false,
			Error:   "Cover URL is required",
		}, fmt.Errorf("cover URL is required")
	}

	client := backend.NewCoverClient()
	backendReq := backend.CoverDownloadRequest{
		CoverURL:       req.CoverURL,
		TrackName:      req.TrackName,
		ArtistName:     req.ArtistName,
		AlbumName:      req.AlbumName,
		AlbumArtist:    req.AlbumArtist,
		ReleaseDate:    req.ReleaseDate,
		OutputDir:      req.OutputDir,
		FilenameFormat: req.FilenameFormat,
		TrackNumber:    req.TrackNumber,
		Position:       req.Position,
		DiscNumber:     req.DiscNumber,
	}

	resp, err := client.DownloadCover(backendReq)
	if err != nil {
		return backend.CoverDownloadResponse{
			Success: false,
			Error:   err.Error(),
		}, err
	}

	return *resp, nil
}

type HeaderDownloadRequest struct {
	HeaderURL  string `json:"header_url"`
	ArtistName string `json:"artist_name"`
	OutputDir  string `json:"output_dir"`
}

func (a *App) DownloadHeader(req HeaderDownloadRequest) (backend.HeaderDownloadResponse, error) {
	if req.HeaderURL == "" {
		return backend.HeaderDownloadResponse{
			Success: false,
			Error:   "Header URL is required",
		}, fmt.Errorf("header URL is required")
	}

	if req.ArtistName == "" {
		return backend.HeaderDownloadResponse{
			Success: false,
			Error:   "Artist name is required",
		}, fmt.Errorf("artist name is required")
	}

	client := backend.NewCoverClient()
	backendReq := backend.HeaderDownloadRequest{
		HeaderURL:  req.HeaderURL,
		ArtistName: req.ArtistName,
		OutputDir:  req.OutputDir,
	}

	resp, err := client.DownloadHeader(backendReq)
	if err != nil {
		return backend.HeaderDownloadResponse{
			Success: false,
			Error:   err.Error(),
		}, err
	}

	return *resp, nil
}

type GalleryImageDownloadRequest struct {
	ImageURL   string `json:"image_url"`
	ArtistName string `json:"artist_name"`
	ImageIndex int    `json:"image_index"`
	OutputDir  string `json:"output_dir"`
}

func (a *App) DownloadGalleryImage(req GalleryImageDownloadRequest) (backend.GalleryImageDownloadResponse, error) {
	if req.ImageURL == "" {
		return backend.GalleryImageDownloadResponse{
			Success: false,
			Error:   "Image URL is required",
		}, fmt.Errorf("image URL is required")
	}

	if req.ArtistName == "" {
		return backend.GalleryImageDownloadResponse{
			Success: false,
			Error:   "Artist name is required",
		}, fmt.Errorf("artist name is required")
	}

	client := backend.NewCoverClient()
	backendReq := backend.GalleryImageDownloadRequest{
		ImageURL:   req.ImageURL,
		ArtistName: req.ArtistName,
		ImageIndex: req.ImageIndex,
		OutputDir:  req.OutputDir,
	}

	resp, err := client.DownloadGalleryImage(backendReq)
	if err != nil {
		return backend.GalleryImageDownloadResponse{
			Success: false,
			Error:   err.Error(),
		}, err
	}

	return *resp, nil
}

type AvatarDownloadRequest struct {
	AvatarURL  string `json:"avatar_url"`
	ArtistName string `json:"artist_name"`
	OutputDir  string `json:"output_dir"`
}

func (a *App) DownloadAvatar(req AvatarDownloadRequest) (backend.AvatarDownloadResponse, error) {
	if req.AvatarURL == "" {
		return backend.AvatarDownloadResponse{
			Success: false,
			Error:   "Avatar URL is required",
		}, fmt.Errorf("avatar URL is required")
	}

	if req.ArtistName == "" {
		return backend.AvatarDownloadResponse{
			Success: false,
			Error:   "Artist name is required",
		}, fmt.Errorf("artist name is required")
	}

	client := backend.NewCoverClient()
	backendReq := backend.AvatarDownloadRequest{
		AvatarURL:  req.AvatarURL,
		ArtistName: req.ArtistName,
		OutputDir:  req.OutputDir,
	}

	resp, err := client.DownloadAvatar(backendReq)
	if err != nil {
		return backend.AvatarDownloadResponse{
			Success: false,
			Error:   err.Error(),
		}, err
	}

	return *resp, nil
}

func (a *App) CheckTrackAvailability(spotifyTrackID string) (string, error) {
	if spotifyTrackID == "" {
		return "", fmt.Errorf("spotify track ID is required")
	}

	return runWithTimeout(checkOperationTimeout, func(ctx context.Context) (string, error) {
		client := backend.NewSongLinkClientContext(ctx)
		availability, err := client.CheckTrackAvailability(spotifyTrackID)
		if err != nil {
			return "", err
		}

		jsonData, err := json.Marshal(availability)
		if err != nil {
			return "", fmt.Errorf("failed to encode response: %v", err)
		}

		return string(jsonData), nil
	})
}

func (a *App) IsFFmpegInstalled() (bool, error) {
	return backend.IsFFmpegInstalled()
}

func (a *App) IsFFprobeInstalled() (bool, error) {
	return backend.IsFFprobeInstalled()
}

type DownloadFFmpegRequest struct{}

type DownloadFFmpegResponse struct {
	Success bool   `json:"success"`
	Message string `json:"message"`
	Error   string `json:"error,omitempty"`
}

func (a *App) DownloadFFmpeg() DownloadFFmpegResponse {
	a.emit("ffmpeg:status", "starting")
	err := backend.DownloadFFmpeg(func(progress int) {
		a.emit("ffmpeg:progress", progress)
	})
	if err != nil {
		a.emit("ffmpeg:status", "failed")
		return DownloadFFmpegResponse{
			Success: false,
			Error:   err.Error(),
		}
	}

	a.emit("ffmpeg:status", "completed")
	return DownloadFFmpegResponse{
		Success: true,
		Message: "FFmpeg installed successfully",
	}
}

func (a *App) GetBrewPath() string {
	return backend.GetBrewPath()
}

func (a *App) IsBrewFFmpegInstalled() (bool, error) {
	return backend.IsBrewFFmpegInstalled()
}

type InstallFFmpegWithBrewResponse struct {
	Success bool   `json:"success"`
	Message string `json:"message"`
	Error   string `json:"error,omitempty"`
}

func (a *App) InstallFFmpegWithBrew() InstallFFmpegWithBrewResponse {
	a.emit("ffmpeg:status", "Installing FFmpeg via Homebrew...")
	err := backend.InstallFFmpegWithBrew(func(progress int, status string) {
		a.emit("ffmpeg:progress", progress)
		a.emit("ffmpeg:status", status)
	})
	if err != nil {
		a.emit("ffmpeg:status", "failed")
		return InstallFFmpegWithBrewResponse{
			Success: false,
			Error:   err.Error(),
		}
	}

	a.emit("ffmpeg:status", "completed")
	return InstallFFmpegWithBrewResponse{
		Success: true,
		Message: "FFmpeg installed successfully via Homebrew",
	}
}

type ConvertAudioRequest struct {
	InputFiles   []string `json:"input_files"`
	OutputFormat string   `json:"output_format"`
	Bitrate      string   `json:"bitrate"`
	Codec        string   `json:"codec"`
}

func (a *App) ConvertAudio(req ConvertAudioRequest) ([]backend.ConvertAudioResult, error) {
	backendReq := backend.ConvertAudioRequest{
		InputFiles:   req.InputFiles,
		OutputFormat: req.OutputFormat,
		Bitrate:      req.Bitrate,
		Codec:        req.Codec,
	}
	return backend.ConvertAudio(backendReq)
}

type ResampleAudioRequest struct {
	InputFiles []string `json:"input_files"`
	SampleRate string   `json:"sample_rate"`
	BitDepth   string   `json:"bit_depth"`
}

func (a *App) ResampleAudio(req ResampleAudioRequest) ([]backend.ResampleResult, error) {
	backendReq := backend.ResampleRequest{
		InputFiles: req.InputFiles,
		SampleRate: req.SampleRate,
		BitDepth:   req.BitDepth,
	}
	return backend.ResampleAudio(backendReq)
}

func (a *App) SelectAudioFiles() ([]string, error) {
	if a.serveMode {
		return nil, fmt.Errorf("file picker not available in server mode")
	}
	files, err := backend.SelectMultipleFiles(a.ctx)
	if err != nil {
		return nil, err
	}
	return files, nil
}

func (a *App) GetFlacInfoBatch(paths []string) []backend.FlacInfo {
	return backend.GetFlacInfoBatch(paths)
}

func (a *App) GetFileSizes(files []string) map[string]int64 {
	return backend.GetFileSizes(files)
}

func (a *App) ListDirectoryFiles(dirPath string) ([]backend.FileInfo, error) {
	if dirPath == "" {
		return nil, fmt.Errorf("directory path is required")
	}
	return backend.ListDirectory(dirPath)
}

func (a *App) ListAudioFilesInDir(dirPath string) ([]backend.FileInfo, error) {
	if dirPath == "" {
		return nil, fmt.Errorf("directory path is required")
	}
	return backend.ListAudioFiles(dirPath)
}

func (a *App) ReadFileMetadata(filePath string) (*backend.AudioMetadata, error) {
	if filePath == "" {
		return nil, fmt.Errorf("file path is required")
	}
	return backend.ReadAudioMetadata(filePath)
}

func (a *App) ReadEmbeddedLyrics(filePath string) (*backend.EmbeddedLyrics, error) {
	if filePath == "" {
		return nil, fmt.Errorf("file path is required")
	}
	return backend.ReadEmbeddedLyrics(filePath)
}

func (a *App) ExtractLyricsToLRC(filePath string, overwrite bool) (*backend.ExtractLyricsResult, error) {
	if filePath == "" {
		return nil, fmt.Errorf("file path is required")
	}
	return backend.ExtractLyricsToLRC(filePath, overwrite)
}

func (a *App) SelectLyricsFiles() ([]string, error) {
	if a.serveMode {
		return nil, fmt.Errorf("file picker not available in server mode")
	}
	files, err := backend.SelectLyricsFiles(a.ctx)
	if err != nil {
		return nil, err
	}
	return files, nil
}

func (a *App) SelectLyricsFolder() (string, error) {
	if a.serveMode {
		return "", fmt.Errorf("folder picker not available in server mode")
	}
	return backend.SelectLyricsFolder(a.ctx)
}

func (a *App) ScanLyricsFolder(dir string) ([]string, error) {
	if dir == "" {
		return nil, fmt.Errorf("folder path is required")
	}
	return backend.ScanLyricsFolder(dir)
}

func (a *App) SaveLyrics(filePath string, lyrics string) (*backend.SaveLyricsResult, error) {
	if filePath == "" {
		return nil, fmt.Errorf("file path is required")
	}
	return backend.SaveLyrics(filePath, lyrics)
}

func (a *App) PreviewRenameFiles(files []string, format string) []backend.RenamePreview {
	return backend.PreviewRename(files, format)
}

func (a *App) RenameFilesByMetadata(files []string, format string) []backend.RenameResult {
	return backend.RenameFiles(files, format)
}

func (a *App) ReadTextFile(filePath string) (string, error) {
	content, err := os.ReadFile(filePath)
	if err != nil {
		return "", err
	}
	return string(content), nil
}

// ReadFileAsBase64 feeds the frontend audio analyzer (its only caller); the
// read is size-capped in backend/analysis.go (AUD-017).
func (a *App) ReadFileAsBase64(filePath string) (string, error) {
	return backend.ReadFileForAnalysisBase64(filePath)
}

func (a *App) DecodeAudioForAnalysis(filePath string) (*backend.AnalysisDecodeResponse, error) {
	if filePath == "" {
		return nil, fmt.Errorf("file path is required")
	}

	return backend.DecodeAudioForAnalysis(filePath)
}

func (a *App) RenameFileTo(oldPath, newName string) error {
	dir := filepath.Dir(oldPath)
	ext := filepath.Ext(oldPath)
	newPath := filepath.Join(dir, newName+ext)
	return os.Rename(oldPath, newPath)
}

func (a *App) SelectImageVideo() ([]string, error) {
	if a.serveMode {
		return nil, fmt.Errorf("file picker not available in server mode")
	}
	return backend.SelectImageVideoDialog(a.ctx)
}

// ReadImageAsBase64 returns a local image as a data URL for previews. The
// read is bounded, the image is fully validated, and the MIME type is the
// validated format's rather than the file extension's (AUD-004/AUD-019).
func (a *App) ReadImageAsBase64(filePath string) (string, error) {
	return backend.ReadImageDataURL(filePath)
}

type CheckFileExistenceRequest struct {
	SpotifyID           string `json:"spotify_id"`
	TrackName           string `json:"track_name"`
	ArtistName          string `json:"artist_name"`
	Artists             string `json:"artists,omitempty"`
	AlbumName           string `json:"album_name,omitempty"`
	AlbumArtist         string `json:"album_artist,omitempty"`
	Category            string `json:"category,omitempty"`
	UPC                 string `json:"upc,omitempty"`
	ReleaseDate         string `json:"release_date,omitempty"`
	ISRC                string `json:"isrc,omitempty"`
	TrackNumber         int    `json:"track_number,omitempty"`
	DiscNumber          int    `json:"disc_number,omitempty"`
	TotalTracks         int    `json:"total_tracks,omitempty"`
	TotalDiscs          int    `json:"total_discs,omitempty"`
	Position            int    `json:"position,omitempty"`
	UseAlbumTrackNumber bool   `json:"use_album_track_number,omitempty"`
	FilenameFormat      string `json:"filename_format,omitempty"`
	IncludeTrackNumber  bool   `json:"include_track_number,omitempty"`
	AudioFormat         string `json:"audio_format,omitempty"`
	RelativePath        string `json:"relative_path,omitempty"`
	// Playlist context for the {playlist}/{creator} filename tokens, so the
	// check looks for the same name the download would write.
	PlaylistName  string `json:"playlist_name,omitempty"`
	PlaylistOwner string `json:"playlist_owner,omitempty"`
}

type CheckFileExistenceResult struct {
	SpotifyID  string `json:"spotify_id"`
	Exists     bool   `json:"exists"`
	FilePath   string `json:"file_path,omitempty"`
	TrackName  string `json:"track_name,omitempty"`
	ArtistName string `json:"artist_name,omitempty"`
}

type existingFileLookupIndex struct {
	byFilename map[string][]backend.ExistingFileRow
	byISRC     map[string]string
}

func isAudioFileForExistenceCheck(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".flac", ".mp3", ".m4a":
		return true
	default:
		return false
	}
}

func normalizeExistingFileIdentifier(value string) string {
	return strings.ToUpper(strings.TrimSpace(value))
}

// buildExistingFileLookupIndex answers "do I already have this track?" from
// the library database rather than the filesystem. The DB already indexes
// every path and ISRC, so the old walk re-derived identical data for every
// queued item — ~900ms each here, and 12s when the folder is cloud-synced.
func buildExistingFileLookupIndex(scanRoot string, mode string) existingFileLookupIndex {
	index := existingFileLookupIndex{
		byFilename: make(map[string][]backend.ExistingFileRow),
		byISRC:     make(map[string]string),
	}

	scanRoot = backend.NormalizePath(scanRoot)
	if scanRoot == "" {
		return index
	}

	for _, row := range backend.TracksForExistenceCheck(scanRoot) {
		// Same guard the walk used: stubs aren't a real copy of the track.
		if row.Size > 0 && row.Size <= 100*1024 {
			continue
		}
		if !isAudioFileForExistenceCheck(row.Path) {
			continue
		}
		if base := filepath.Base(row.Path); base != "" {
			index.byFilename[base] = append(index.byFilename[base], row)
		}
		if mode == "filename" {
			continue
		}
		if normalizedISRC := normalizeExistingFileIdentifier(row.ISRC); normalizedISRC != "" {
			if _, exists := index.byISRC[normalizedISRC]; !exists {
				index.byISRC[normalizedISRC] = row.Path
			}
		}
	}

	return index
}

func (a *App) CheckFilesExistence(outputDir string, rootDir string, tracks []CheckFileExistenceRequest) []CheckFileExistenceResult {
	if len(tracks) == 0 {
		return []CheckFileExistenceResult{}
	}

	outputDir = backend.NormalizePath(outputDir)
	if rootDir != "" {
		rootDir = backend.NormalizePath(rootDir)
	}

	defaultFilenameFormat := "title-artist"
	redownloadWithSuffix := backend.GetRedownloadWithSuffixSetting()
	existingFileCheckMode := backend.GetExistingFileCheckModeSetting()
	scanRoot := outputDir
	if rootDir != "" {
		scanRoot = rootDir
	}

	type result struct {
		index  int
		result CheckFileExistenceResult
	}

	resultsChan := make(chan result, len(tracks))
	var lookupIndex existingFileLookupIndex
	var lookupIndexOnce sync.Once
	getLookupIndex := func() existingFileLookupIndex {
		lookupIndexOnce.Do(func() {
			lookupIndex = buildExistingFileLookupIndex(scanRoot, existingFileCheckMode)
		})
		return lookupIndex
	}

	for i, track := range tracks {
		go func(idx int, t CheckFileExistenceRequest) {
			res := CheckFileExistenceResult{
				SpotifyID:  t.SpotifyID,
				TrackName:  t.TrackName,
				ArtistName: t.ArtistName,
				Exists:     false,
			}

			if t.TrackName == "" || t.ArtistName == "" {
				resultsChan <- result{index: idx, result: res}
				return
			}

			filenameFormat := t.FilenameFormat
			if filenameFormat == "" {
				filenameFormat = defaultFilenameFormat
			}
			if strings.Contains(filenameFormat, "{") {
				artistsForTokens := t.Artists
				if strings.TrimSpace(artistsForTokens) == "" {
					artistsForTokens = t.ArtistName
				}
				filenameFormat = backend.ApplyExtraFilenameTokens(filenameFormat, artistsForTokens, t.TotalTracks, t.TotalDiscs)
				filenameFormat = backend.ApplyFilenameContextTokens(filenameFormat, t.Category, t.PlaylistName, t.PlaylistOwner, t.UPC)
			}
			isrc := strings.TrimSpace(t.ISRC)
			shouldResolveISRC := existingFileCheckMode == "isrc" || strings.Contains(filenameFormat, "{isrc}")
			if isrc == "" && shouldResolveISRC && t.SpotifyID != "" {
				isrc = backend.ResolveTrackISRC(t.SpotifyID)
			}

			trackNumber := t.Position
			if t.UseAlbumTrackNumber && t.TrackNumber > 0 {
				trackNumber = t.TrackNumber
			}

			fileExt := ".flac"
			switch strings.ToLower(strings.TrimSpace(t.AudioFormat)) {
			case "mp3":
				fileExt = ".mp3"
			case "m4a", "m4a-aac", "m4a-alac", "alac", "atmos", "apple":
				fileExt = ".m4a"
			}

			expectedFilenameBase := backend.BuildExpectedFilename(
				t.TrackName,
				t.ArtistName,
				t.AlbumName,
				t.AlbumArtist,
				t.ReleaseDate,
				filenameFormat,
				t.PlaylistName,
				t.PlaylistOwner,
				t.IncludeTrackNumber,
				trackNumber,
				t.DiscNumber,
				t.TotalDiscs,
				t.UseAlbumTrackNumber,
				isrc,
			)

			expectedFilename := strings.TrimSuffix(expectedFilenameBase, ".flac") + fileExt

			targetDir := outputDir
			if t.RelativePath != "" {
				targetDir = filepath.Join(outputDir, t.RelativePath)
			}

			expectedPath := filepath.Join(targetDir, expectedFilename)
			if redownloadWithSuffix {
				expectedPath, _ = backend.ResolveOutputPathForDownload(expectedPath, true)
				resultsChan <- result{index: idx, result: res}
				return
			}

			normalizedISRC := normalizeExistingFileIdentifier(isrc)
			effectiveMode := existingFileCheckMode
			if effectiveMode == "isrc" && normalizedISRC == "" {
				effectiveMode = "filename"
			}

			switch effectiveMode {
			case "isrc":
				if path, ok := getLookupIndex().byISRC[normalizedISRC]; ok {
					res.Exists = true
					res.FilePath = path
				}
			default:
				if fileInfo, err := os.Stat(expectedPath); err == nil && fileInfo.Size() > 100*1024 {
					res.Exists = true
					res.FilePath = expectedPath
				} else {
					for _, row := range getLookupIndex().byFilename[filepath.Base(expectedPath)] {
						if row.SameRelease(t.AlbumName, t.ArtistName, t.Artists, t.AlbumArtist) {
							res.Exists, res.FilePath = true, row.Path
							break
						}
					}
				}
			}

			resultsChan <- result{index: idx, result: res}
		}(i, track)
	}

	results := make([]CheckFileExistenceResult, len(tracks))

	for i := 0; i < len(tracks); i++ {
		r := <-resultsChan
		results[r.index] = r.result
	}

	return results
}

func (a *App) SkipDownloadItem(itemID, filePath string) {
	backend.SkipDownloadItem(itemID, filePath)
}

func (a *App) GetTrackISRC(spotifyTrackID string) string {
	return backend.ResolveTrackISRC(spotifyTrackID)
}

// Keep this direct-return binding: it's what makes Wails emit the TrackQuality
// TS model (map returns alone don't), which lib/quality.ts imports.
func (a *App) GetBestTrackQuality(spotifyID string) (backend.TrackQuality, error) {
	return backend.GetBestTrackQuality(spotifyID)
}

func (a *App) GetBestTrackQualities(reqs []backend.QualityRequest) (map[string]backend.TrackQuality, error) {
	return backend.GetBestTrackQualities(reqs)
}

func (a *App) GetBestAlbumQualitiesByID(albumIDs []string) (map[string]backend.TrackQuality, error) {
	return backend.GetBestAlbumQualitiesByID(albumIDs)
}

func (a *App) GetPreviewURL(trackID string) (string, error) {
	return backend.GetPreviewURL(trackID)
}

func (a *App) GetConfigPath() (string, error) {
	dir, err := backend.GetFFmpegDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "config.json"), nil
}

func (a *App) GetFontsPath() (string, error) {
	dir, err := backend.GetFFmpegDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "fonts.json"), nil
}

// SaveSettings persists settings atomically and returns any failure, so the
// UI keeps its unsaved changes and reports the error instead of success.
func (a *App) SaveSettings(settings map[string]interface{}) error {
	if c := a.home.Load(); c != nil {
		return a.saveHomeSettings(c, settings)
	}
	return backend.SaveConfigSettings(settings)
}

func (a *App) SaveFonts(fonts []map[string]interface{}) error {
	fontsPath, err := a.GetFontsPath()
	if err != nil {
		return err
	}

	dir := filepath.Dir(fontsPath)
	if _, err := os.Stat(dir); os.IsNotExist(err) {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return err
		}
	}

	data, err := json.MarshalIndent(fonts, "", "  ")
	if err != nil {
		return err
	}

	return backend.WriteFileAtomic(fontsPath, data, 0644)
}

// LoadSettings reads config.json the same way the queue and organizer do
// (backend.LoadConfigSettings, which tolerates a BOM), so the UI can never
// fail to read a file the backend accepts and then fall back to — and save
// over it with — its stale local cache. A missing file is (nil, nil).
func (a *App) LoadSettings() (map[string]interface{}, error) {
	if c := a.home.Load(); c != nil {
		return a.homeSettings(c)
	}
	return backend.LoadConfigSettings()
}

func (a *App) LoadFonts() ([]map[string]interface{}, error) {
	fontsPath, err := a.GetFontsPath()
	if err != nil {
		return nil, err
	}

	if _, err := os.Stat(fontsPath); os.IsNotExist(err) {
		return nil, nil
	}

	data, err := os.ReadFile(fontsPath)
	if err != nil {
		return nil, err
	}

	var fonts []map[string]interface{}
	if err := json.Unmarshal(data, &fonts); err != nil {
		return nil, err
	}
	if fonts == nil {
		return []map[string]interface{}{}, nil
	}

	return fonts, nil
}

func (a *App) CheckFFmpegInstalled() (bool, error) {
	return backend.IsFFmpegInstalled()
}

func (a *App) CreateM3U8File(m3u8Name string, outputDir string, filePaths []string) error {
	if len(filePaths) == 0 {
		return nil
	}

	// Playlists get their own subfolder — nothing loose at the library root.
	outputDir = filepath.Join(outputDir, "Playlists")
	if err := os.MkdirAll(outputDir, 0755); err != nil {
		return err
	}

	fnName := m3u8Name

	safeName := backend.SanitizeFilename(fnName)
	if safeName == "" {
		safeName = "playlist"
	}

	m3u8Path := filepath.Join(outputDir, safeName+".m3u8")

	f, err := os.Create(m3u8Path)
	if err != nil {
		return err
	}
	defer f.Close()

	if _, err := f.WriteString("#EXTM3U\n"); err != nil {
		return err
	}

	for _, path := range filePaths {
		if path == "" {
			continue
		}

		relPath, err := filepath.Rel(outputDir, path)
		if err != nil {

			relPath = path
		}

		relPath = filepath.ToSlash(relPath)

		if _, err := f.WriteString(relPath + "\n"); err != nil {
			return err
		}
	}

	return nil
}

func (a *App) CreateLogFile(fileName string, outputDir string, logs []string) error {
	if len(logs) == 0 {
		return nil
	}

	// Failure reports get their own subfolder — nothing loose at the
	// library root.
	outputDir = filepath.Join(outputDir, "Logs")
	if err := os.MkdirAll(outputDir, 0755); err != nil {
		return err
	}

	safeName := backend.SanitizeFilename(fileName)
	if safeName == "" {
		safeName = "download_log"
	}

	logPath := filepath.Join(outputDir, safeName+".txt")

	f, err := os.Create(logPath)
	if err != nil {
		return err
	}
	defer f.Close()

	for _, log := range logs {
		if _, err := f.WriteString(log + "\n"); err != nil {
			return err
		}
	}

	return nil
}
