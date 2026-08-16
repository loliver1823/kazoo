package main

// Headless server mode: exposes a strict allowlist of App methods over HTTP +
// a WebSocket event stream, and serves the frontend with a shim that
// impersonates the Wails bridge.
//
// AUD-001 security model:
//   - Every API/WebSocket request must carry a per-launch cryptographic token.
//   - Only methods in the explicit allowlist are callable; reflection is gone.
//   - Host and Origin are validated against loopback.
//   - POST + application/json only; request bodies are capped.
//   - Handler panics are recovered and logged safely.
//   - The HTTP server has read, write, and idle timeouts.
//   - File-read, updater, process-control, and filesystem-mutation methods
//     are excluded from the allowlist entirely.

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"kazoo/backend"

	"github.com/gorilla/websocket"
)

// ---------------------------------------------------------------------------
// Launch token
// ---------------------------------------------------------------------------

// generateToken produces a 32-byte (256-bit) hex-encoded random token. If
// crypto/rand fails, the process exits rather than running unauthenticated.
func generateToken() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		log.Fatalf("FATAL: cannot generate launch token: %v", err)
	}
	return hex.EncodeToString(b)
}

// ---------------------------------------------------------------------------
// Event hub (WebSocket broadcast to all connected frontends)
// ---------------------------------------------------------------------------

type eventHub struct {
	mu    sync.Mutex
	conns map[*websocket.Conn]bool
}

var serveHub *eventHub

// serveBroadcast pushes an event to all connected frontends. Safe to call
// when the server isn't running (desktop Wails mode) — it's a no-op then.
func serveBroadcast(name string, data ...interface{}) {
	if serveHub == nil {
		return
	}
	payload, err := json.Marshal(map[string]interface{}{"name": name, "data": data})
	if err != nil {
		return
	}
	serveHub.mu.Lock()
	defer serveHub.mu.Unlock()
	for c := range serveHub.conns {
		// Per-connection write deadline so a slow consumer cannot block the
		// event loop and every other client behind it (AUD-020).
		c.SetWriteDeadline(time.Now().Add(5 * time.Second))
		if err := c.WriteMessage(websocket.TextMessage, payload); err != nil {
			c.Close()
			delete(serveHub.conns, c)
		}
	}
}

// ---------------------------------------------------------------------------
// Host / Origin validation
// ---------------------------------------------------------------------------

// isLoopbackHost returns true when host (without port) is a loopback name.
func isLoopbackHost(host string) bool {
	h := host
	if idx := strings.LastIndex(h, ":"); idx >= 0 {
		h, _, _ = net.SplitHostPort(host)
	}
	h = strings.ToLower(strings.TrimSpace(h))
	switch h {
	case "127.0.0.1", "localhost", "[::1]", "::1", "":
		return true
	}
	if ip := net.ParseIP(h); ip != nil {
		return ip.IsLoopback()
	}
	return false
}

// validateOrigin checks that the Origin header, when present, refers to a
// loopback address. Browsers set Origin on cross-origin requests; a same-
// origin request from the served frontend has no Origin or a loopback one.
func validateOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true // same-origin or non-browser
	}
	// Strip scheme — we only care about the host.
	o := origin
	if idx := strings.Index(o, "://"); idx >= 0 {
		o = o[idx+3:]
	}
	return isLoopbackHost(o)
}

// ---------------------------------------------------------------------------
// Request-size limit
// ---------------------------------------------------------------------------

const maxRequestBody = 16 * 1024 * 1024 // 16 MiB — generous for base64 covers

// ---------------------------------------------------------------------------
// HTTP server timeouts
// ---------------------------------------------------------------------------

const (
	httpReadHeaderTimeout = 10 * time.Second
	httpReadTimeout       = 60 * time.Second
	httpWriteTimeout      = 5 * time.Minute // large for streaming media / long downloads
	httpIdleTimeout       = 120 * time.Second
)

// ---------------------------------------------------------------------------
// API allowlist — the ONLY methods callable via /api/<Name>
// ---------------------------------------------------------------------------

// apiHandler is a method that the serve-mode API dispatches to. It receives
// the raw JSON argument array and returns a result + optional error.
type apiHandler func(rawArgs []json.RawMessage) (interface{}, error)

func (a *App) buildAPIAllowlist() map[string]apiHandler {
	// The allowlist IS the security boundary. Every method the frontend
	// legitimately calls is here with its exact argument types. Methods that
	// touch the raw filesystem (ReadTextFile, ReadFileAsBase64, OpenFolder,
	// RenameFileTo, ListDirectoryFiles, etc.), the updater (ApplyUpdate,
	// CheckForUpdate), process control (Quit, StartServe), the FFmpeg
	// installer (DownloadFFmpeg, InstallFFmpegWithBrew), path disclosure
	// (GetConfigPath, GetFontsPath), and filesystem mutation helpers
	// (RenameFilesByMetadata, CreateM3U8File, CreateLogFile, SaveSpectrumImage)
	// are deliberately absent.
	//
	// Adding a method here is a security decision. Review before adding.

	return map[string]apiHandler{
		// ── SEARCH / STREAMING ──────────────────────────────────────────────
		"SearchSpotify": func(args []json.RawMessage) (interface{}, error) {
			var a0 SpotifySearchRequest
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			return a.SearchSpotify(a0)
		},
		"SearchSpotifyByType": func(args []json.RawMessage) (interface{}, error) {
			var a0 SpotifySearchByTypeRequest
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			return a.SearchSpotifyByType(a0)
		},
		"GetSpotifyMetadata": func(args []json.RawMessage) (interface{}, error) {
			var a0 SpotifyMetadataRequest
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			return a.GetSpotifyMetadata(a0)
		},
		"GetStreamingURLs": func(args []json.RawMessage) (interface{}, error) {
			var a0, a1 string
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			if err := json.Unmarshal(args[1], &a1); err != nil {
				return nil, err
			}
			return a.GetStreamingURLs(a0, a1)
		},
		"SearchQobuzArtists": func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			return a.SearchQobuzArtists(a0)
		},
		"SearchQobuzTracks": func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			return a.SearchQobuzTracks(a0)
		},
		"GetQobuzArtistDiscography": func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			return a.GetQobuzArtistDiscography(a0)
		},
		"CheckTrackAvailability": func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			return a.CheckTrackAvailability(a0)
		},
		"GetTrackISRC": func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			return a.GetTrackISRC(a0), nil
		},
		"GetPreviewURL": func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			return a.GetPreviewURL(a0)
		},
		"GetBestTrackQuality": func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			return a.GetBestTrackQuality(a0)
		},
		"GetBestTrackQualities": func(args []json.RawMessage) (interface{}, error) {
			var a0 []backend.QualityRequest
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			return a.GetBestTrackQualities(a0)
		},
		"GetBestAlbumQualitiesByID": func(args []json.RawMessage) (interface{}, error) {
			var a0 []string
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			return a.GetBestAlbumQualitiesByID(a0)
		},
		"MaterializeAlbumRef": func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			var a1 int64
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			if err := json.Unmarshal(args[1], &a1); err != nil {
				return nil, err
			}
			return a.MaterializeAlbumRef(a0, a1)
		},

		// ── DOWNLOAD QUEUE ──────────────────────────────────────────────────
		"DownloadTrack": func(args []json.RawMessage) (interface{}, error) {
			var a0 DownloadRequest
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			return a.DownloadTrack(a0)
		},
		"EnqueueDownload": func(args []json.RawMessage) (interface{}, error) {
			var a0 backend.DownloadItem
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			return a.EnqueueDownload(a0), nil
		},
		"AddToDownloadQueue": func(args []json.RawMessage) (interface{}, error) {
			var a0, a1, a2, a3 string
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			if err := json.Unmarshal(args[1], &a1); err != nil {
				return nil, err
			}
			if err := json.Unmarshal(args[2], &a2); err != nil {
				return nil, err
			}
			if err := json.Unmarshal(args[3], &a3); err != nil {
				return nil, err
			}
			return a.AddToDownloadQueue(a0, a1, a2, a3), nil
		},
		"GetDownloadProgress": func(args []json.RawMessage) (interface{}, error) {
			return a.GetDownloadProgress(), nil
		},
		"GetDownloadQueue": func(args []json.RawMessage) (interface{}, error) {
			return a.GetDownloadQueue(), nil
		},
		"GetDownloadQueueCounts": func(args []json.RawMessage) (interface{}, error) {
			return a.GetDownloadQueueCounts(), nil
		},
		"ClearCompletedDownloads": func(args []json.RawMessage) (interface{}, error) {
			a.ClearCompletedDownloads()
			return nil, nil
		},
		"ClearAllDownloads": func(args []json.RawMessage) (interface{}, error) {
			a.ClearAllDownloads()
			return nil, nil
		},
		"SetQueuePaused": func(args []json.RawMessage) (interface{}, error) {
			var a0 bool
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			a.SetQueuePaused(a0)
			return nil, nil
		},
		"RemoveDownloadItems": func(args []json.RawMessage) (interface{}, error) {
			var a0 []string
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			a.RemoveDownloadItems(a0)
			return nil, nil
		},
		"RequeueDownloadItems": func(args []json.RawMessage) (interface{}, error) {
			var a0 []string
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			a.RequeueDownloadItems(a0)
			return nil, nil
		},
		"GetQueueItemStatus": func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			return a.GetQueueItemStatus(a0), nil
		},
		"MarkDownloadItemFailed": func(args []json.RawMessage) (interface{}, error) {
			var a0, a1 string
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			if err := json.Unmarshal(args[1], &a1); err != nil {
				return nil, err
			}
			a.MarkDownloadItemFailed(a0, a1)
			return nil, nil
		},
		"CancelAllQueuedItems": func(args []json.RawMessage) (interface{}, error) {
			a.CancelAllQueuedItems()
			return nil, nil
		},
		"ForceStopDownloads": func(args []json.RawMessage) (interface{}, error) {
			a.ForceStopDownloads()
			return nil, nil
		},
		"ExportFailedDownloads": func(args []json.RawMessage) (interface{}, error) {
			return a.ExportFailedDownloads()
		},
		"SkipDownloadItem": func(args []json.RawMessage) (interface{}, error) {
			var a0, a1 string
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			if err := json.Unmarshal(args[1], &a1); err != nil {
				return nil, err
			}
			a.SkipDownloadItem(a0, a1)
			return nil, nil
		},
		"CheckFilesExistence": func(args []json.RawMessage) (interface{}, error) {
			var a0, a1 string
			var a2 []CheckFileExistenceRequest
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			if err := json.Unmarshal(args[1], &a1); err != nil {
				return nil, err
			}
			if err := json.Unmarshal(args[2], &a2); err != nil {
				return nil, err
			}
			return a.CheckFilesExistence(a0, a1, a2), nil
		},

		// ── LIBRARY ─────────────────────────────────────────────────────────
		"ScanLibraryFolder": func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			return a.ScanLibraryFolder(a0)
		},
		"EnsureLibraryFolder": func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			return a.EnsureLibraryFolder(a0)
		},
		"RescanLibrary": func(args []json.RawMessage) (interface{}, error) {
			return a.RescanLibrary()
		},
		"RescanLibraryQuiet": func(args []json.RawMessage) (interface{}, error) {
			return a.RescanLibraryQuiet()
		},
		"GetLibraryTracks": func(args []json.RawMessage) (interface{}, error) {
			var a0 backend.LibraryQuery
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			return a.GetLibraryTracks(a0)
		},
		"GetLibraryTracksByIDs": func(args []json.RawMessage) (interface{}, error) {
			var a0 []int64
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			return a.GetLibraryTracksByIDs(a0)
		},
		"GetLibraryFacets": func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			return a.GetLibraryFacets(a0)
		},
		"GetLibraryStats": func(args []json.RawMessage) (interface{}, error) {
			return a.GetLibraryStats()
		},
		"SetLibraryRating": func(args []json.RawMessage) (interface{}, error) {
			var a0 int64
			var a1 int
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			if err := json.Unmarshal(args[1], &a1); err != nil {
				return nil, err
			}
			return nil, a.SetLibraryRating(a0, a1)
		},
		"RemoveMissingLibraryTracks": func(args []json.RawMessage) (interface{}, error) {
			return a.RemoveMissingLibraryTracks()
		},
		"GetLibraryAlbums": func(args []json.RawMessage) (interface{}, error) {
			var a0, a1 string
			var a2 bool
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			if err := json.Unmarshal(args[1], &a1); err != nil {
				return nil, err
			}
			if err := json.Unmarshal(args[2], &a2); err != nil {
				return nil, err
			}
			return a.GetLibraryAlbums(a0, a1, a2)
		},
		"GetAlbumTracks": func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			return a.GetAlbumTracks(a0)
		},
		"GetLibraryArtistsList": func(args []json.RawMessage) (interface{}, error) {
			var a0, a1 string
			var a2 bool
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			if err := json.Unmarshal(args[1], &a1); err != nil {
				return nil, err
			}
			if err := json.Unmarshal(args[2], &a2); err != nil {
				return nil, err
			}
			return a.GetLibraryArtistsList(a0, a1, a2)
		},
		"GetLibraryAlbumArtists": func(args []json.RawMessage) (interface{}, error) {
			var a0, a1 string
			var a2 bool
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			if err := json.Unmarshal(args[1], &a1); err != nil {
				return nil, err
			}
			if err := json.Unmarshal(args[2], &a2); err != nil {
				return nil, err
			}
			return a.GetLibraryAlbumArtists(a0, a1, a2)
		},
		"GetArtistReleases": func(args []json.RawMessage) (interface{}, error) {
			var a0, a1 string
			var a2 bool
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			if err := json.Unmarshal(args[1], &a1); err != nil {
				return nil, err
			}
			if err := json.Unmarshal(args[2], &a2); err != nil {
				return nil, err
			}
			return a.GetArtistReleases(a0, a1, a2)
		},
		"GetArtistAlbums": func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			return a.GetArtistAlbums(a0)
		},
		"GetLibraryFolders": func(args []json.RawMessage) (interface{}, error) {
			return a.GetLibraryFolders()
		},
		"RemoveLibraryFolder": func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			return a.RemoveLibraryFolder(a0)
		},
		"DeleteLibraryTracks": func(args []json.RawMessage) (interface{}, error) {
			var a0 []int64
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			return a.DeleteLibraryTracks(a0)
		},
		"DeleteAlbumRefs": func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			return nil, a.DeleteAlbumRefs(a0)
		},
		"RefreshTrackMetadata": func(args []json.RawMessage) (interface{}, error) {
			var a0 []int64
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			return a.RefreshTrackMetadata(a0)
		},
		"GetTrackDetails": func(args []json.RawMessage) (interface{}, error) {
			var a0 int64
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			return a.GetTrackDetails(a0)
		},
		"FindLibraryArtistName": func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			return a.FindLibraryArtistName(a0)
		},
		"FindLibraryAlbum": func(args []json.RawMessage) (interface{}, error) {
			var a0, a1 string
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			if err := json.Unmarshal(args[1], &a1); err != nil {
				return nil, err
			}
			return a.FindLibraryAlbum(a0, a1)
		},
		"TrackIDsForAlbums": func(args []json.RawMessage) (interface{}, error) {
			var a0 []string
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			return a.TrackIDsForAlbums(a0)
		},
		"TrackIDsForArtists": func(args []json.RawMessage) (interface{}, error) {
			var a0 []string
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			return a.TrackIDsForArtists(a0)
		},

		// ── METADATA ────────────────────────────────────────────────────────
		"GetEmbeddedCover": func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			return a.GetEmbeddedCover(a0)
		},
		"GetTrackCredits": func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			return a.GetTrackCredits(a0)
		},
		"GetEditableMetadata": func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			return a.GetEditableMetadata(a0)
		},
		"WriteTrackMetadata": func(args []json.RawMessage) (interface{}, error) {
			var a0 backend.TrackMeta
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			return nil, a.WriteTrackMetadata(a0)
		},
		"WriteBulkTrackMetadata": func(args []json.RawMessage) (interface{}, error) {
			var a0 []int64
			var a1 backend.BulkMeta
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			if err := json.Unmarshal(args[1], &a1); err != nil {
				return nil, err
			}
			return a.WriteBulkTrackMetadata(a0, a1)
		},
		"GetCommonMetadata": func(args []json.RawMessage) (interface{}, error) {
			var a0 []int64
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			return a.GetCommonMetadata(a0)
		},
		"GetImageInfo": func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			return a.GetImageInfo(a0)
		},
		"EmbedCoverFromSource": func(args []json.RawMessage) (interface{}, error) {
			var a0 []int64
			var a1 string
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			if err := json.Unmarshal(args[1], &a1); err != nil {
				return nil, err
			}
			return a.EmbedCoverFromSource(a0, a1)
		},
		"PreviewRenameFiles": func(args []json.RawMessage) (interface{}, error) {
			var a0 []string
			var a1 string
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			if err := json.Unmarshal(args[1], &a1); err != nil {
				return nil, err
			}
			return a.PreviewRenameFiles(a0, a1), nil
		},
		"PreviewLibraryOrganize": func(args []json.RawMessage) (interface{}, error) {
			var a0 int
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			return a.PreviewLibraryOrganize(a0)
		},
		"ReadFileMetadata": func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			return a.ReadFileMetadata(a0)
		},
		"ReadEmbeddedLyrics": func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			return a.ReadEmbeddedLyrics(a0)
		},
		"ExtractLyricsToLRC": func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			var a1 bool
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			if err := json.Unmarshal(args[1], &a1); err != nil {
				return nil, err
			}
			return a.ExtractLyricsToLRC(a0, a1)
		},
		"GetFlacInfoBatch": func(args []json.RawMessage) (interface{}, error) {
			var a0 []string
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			return a.GetFlacInfoBatch(a0), nil
		},
		"DecodeAudioForAnalysis": func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			return a.DecodeAudioForAnalysis(a0)
		},

		// ── ARTIST ──────────────────────────────────────────────────────────
		"GetArtistMeta": func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			return a.GetArtistMeta(a0)
		},
		"WriteArtistMetadata": func(args []json.RawMessage) (interface{}, error) {
			var a0, a1, a2 string
			var a3 []string
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			if err := json.Unmarshal(args[1], &a1); err != nil {
				return nil, err
			}
			if err := json.Unmarshal(args[2], &a2); err != nil {
				return nil, err
			}
			if err := json.Unmarshal(args[3], &a3); err != nil {
				return nil, err
			}
			return a.WriteArtistMetadata(a0, a1, a2, a3)
		},
		"GetArtistImage": func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			return a.GetArtistImage(a0)
		},
		"SetArtistImage": func(args []json.RawMessage) (interface{}, error) {
			var a0, a1 string
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			if err := json.Unmarshal(args[1], &a1); err != nil {
				return nil, err
			}
			return nil, a.SetArtistImage(a0, a1)
		},
		"GetArtistBanner": func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			return a.GetArtistBanner(a0)
		},
		"SetArtistBanner": func(args []json.RawMessage) (interface{}, error) {
			var a0, a1 string
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			if err := json.Unmarshal(args[1], &a1); err != nil {
				return nil, err
			}
			return nil, a.SetArtistBanner(a0, a1)
		},
		"SetArtistBio": func(args []json.RawMessage) (interface{}, error) {
			var a0, a1 string
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			if err := json.Unmarshal(args[1], &a1); err != nil {
				return nil, err
			}
			return nil, a.SetArtistBio(a0, a1)
		},
		"PurgeArtistArt": func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			a.PurgeArtistArt(a0)
			return nil, nil
		},
		"EnrichLibraryArtist": func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			return a.EnrichLibraryArtist(a0)
		},
		"SetArtistSpotifyMatch": func(args []json.RawMessage) (interface{}, error) {
			var a0, a1 string
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			if err := json.Unmarshal(args[1], &a1); err != nil {
				return nil, err
			}
			return a.SetArtistSpotifyMatch(a0, a1)
		},
		"SetArtistMatch": func(args []json.RawMessage) (interface{}, error) {
			var a0, a1, a2 string
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			if err := json.Unmarshal(args[1], &a1); err != nil {
				return nil, err
			}
			if err := json.Unmarshal(args[2], &a2); err != nil {
				return nil, err
			}
			return a.SetArtistMatch(a0, a1, a2)
		},
		"SearchArtistMatchCandidates": func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			return a.SearchArtistMatchCandidates(a0)
		},
		"GetArtistArtCandidates": func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			return a.GetArtistArtCandidates(a0)
		},
		"GetAlbumArtCandidates": func(args []json.RawMessage) (interface{}, error) {
			var a0, a1 string
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			if err := json.Unmarshal(args[1], &a1); err != nil {
				return nil, err
			}
			return a.GetAlbumArtCandidates(a0, a1)
		},
		"RefreshArtistMetadata": func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			return a.RefreshArtistMetadata(a0)
		},
		"LockArtistFields": func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			var a1 []string
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			if err := json.Unmarshal(args[1], &a1); err != nil {
				return nil, err
			}
			return nil, a.LockArtistFields(a0, a1)
		},
		"UnlockArtistFields": func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			return nil, a.UnlockArtistFields(a0)
		},
		"GetArtistLocks": func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			return a.GetArtistLocks(a0)
		},
		"ListArtistsNeedingEnrichment": func(args []json.RawMessage) (interface{}, error) {
			return a.ListArtistsNeedingEnrichment()
		},
		"GetArtistTopTracks": func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			return a.GetArtistTopTracks(a0)
		},
		"GetArtistNewReleases": func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			return a.GetArtistNewReleases(a0)
		},

		// ── PLAYLISTS ───────────────────────────────────────────────────────
		"CreatePlaylist": func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			return a.CreatePlaylist(a0)
		},
		"GetPlaylists": func(args []json.RawMessage) (interface{}, error) {
			return a.GetPlaylists()
		},
		"RenamePlaylist": func(args []json.RawMessage) (interface{}, error) {
			var a0 int64
			var a1 string
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			if err := json.Unmarshal(args[1], &a1); err != nil {
				return nil, err
			}
			return nil, a.RenamePlaylist(a0, a1)
		},
		"DeletePlaylist": func(args []json.RawMessage) (interface{}, error) {
			var a0 int64
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			return nil, a.DeletePlaylist(a0)
		},
		"AddTracksToPlaylist": func(args []json.RawMessage) (interface{}, error) {
			var a0 int64
			var a1 []int64
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			if err := json.Unmarshal(args[1], &a1); err != nil {
				return nil, err
			}
			return a.AddTracksToPlaylist(a0, a1)
		},
		"RemoveTrackFromPlaylist": func(args []json.RawMessage) (interface{}, error) {
			var a0, a1 int64
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			if err := json.Unmarshal(args[1], &a1); err != nil {
				return nil, err
			}
			return nil, a.RemoveTrackFromPlaylist(a0, a1)
		},
		"GetPlaylistTracks": func(args []json.RawMessage) (interface{}, error) {
			var a0 int64
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			return a.GetPlaylistTracks(a0)
		},

		// ── SPOTIFY SYNC ────────────────────────────────────────────────────
		"MatchSpotifyPlaylist": func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			return a.MatchSpotifyPlaylist(a0)
		},
		"SyncSpotifyPlaylist": func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			return a.SyncSpotifyPlaylist(a0)
		},
		"OpenSpotifyPlaylist": func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			return a.OpenSpotifyPlaylist(a0)
		},
		"SetPlaylistSynced": func(args []json.RawMessage) (interface{}, error) {
			var a0 int64
			var a1 bool
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			if err := json.Unmarshal(args[1], &a1); err != nil {
				return nil, err
			}
			return nil, a.SetPlaylistSynced(a0, a1)
		},
		"ListSyncedPlaylists": func(args []json.RawMessage) (interface{}, error) {
			return a.ListSyncedPlaylists()
		},
		"GetSyncedPlaylistDetail": func(args []json.RawMessage) (interface{}, error) {
			var a0 int64
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			return a.GetSyncedPlaylistDetail(a0)
		},
		"ResyncSyncedPlaylist": func(args []json.RawMessage) (interface{}, error) {
			var a0 int64
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			return a.ResyncSyncedPlaylist(a0)
		},
		"RemoveSyncedPlaylist": func(args []json.RawMessage) (interface{}, error) {
			var a0 int64
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			return nil, a.RemoveSyncedPlaylist(a0)
		},
		"SetTrackMatch": func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			var a1 int64
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			if err := json.Unmarshal(args[1], &a1); err != nil {
				return nil, err
			}
			return nil, a.SetTrackMatch(a0, a1)
		},
		"SearchSpotifyProfiles": func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			return a.SearchSpotifyProfiles(a0)
		},
		"GetUserPlaylists": func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			return a.GetUserPlaylists(a0)
		},
		"GetArtistSpotifyPlaylists": func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			return a.GetArtistSpotifyPlaylists(a0)
		},

		// ── LYRICS / COVERS ─────────────────────────────────────────────────
		"DownloadLyrics": func(args []json.RawMessage) (interface{}, error) {
			var a0 LyricsDownloadRequest
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			return a.DownloadLyrics(a0)
		},
		"DownloadLyricsForFile": func(args []json.RawMessage) (interface{}, error) {
			var a0, a1, a2, a3, a4 string
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			if err := json.Unmarshal(args[1], &a1); err != nil {
				return nil, err
			}
			if err := json.Unmarshal(args[2], &a2); err != nil {
				return nil, err
			}
			if err := json.Unmarshal(args[3], &a3); err != nil {
				return nil, err
			}
			if err := json.Unmarshal(args[4], &a4); err != nil {
				return nil, err
			}
			return a.DownloadLyricsForFile(a0, a1, a2, a3, a4)
		},
		"DownloadCover": func(args []json.RawMessage) (interface{}, error) {
			var a0 CoverDownloadRequest
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			return a.DownloadCover(a0)
		},
		"DownloadHeader": func(args []json.RawMessage) (interface{}, error) {
			var a0 HeaderDownloadRequest
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			return a.DownloadHeader(a0)
		},
		"DownloadGalleryImage": func(args []json.RawMessage) (interface{}, error) {
			var a0 GalleryImageDownloadRequest
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			return a.DownloadGalleryImage(a0)
		},
		"DownloadAvatar": func(args []json.RawMessage) (interface{}, error) {
			var a0 AvatarDownloadRequest
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			return a.DownloadAvatar(a0)
		},
		"SaveLyrics": func(args []json.RawMessage) (interface{}, error) {
			var a0, a1 string
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			if err := json.Unmarshal(args[1], &a1); err != nil {
				return nil, err
			}
			return a.SaveLyrics(a0, a1)
		},
		"ScanLyricsFolder": func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			return a.ScanLyricsFolder(a0)
		},

		// ── HISTORY ─────────────────────────────────────────────────────────
		"GetDownloadHistory": func(args []json.RawMessage) (interface{}, error) {
			return a.GetDownloadHistory()
		},
		"ClearDownloadHistory": func(args []json.RawMessage) (interface{}, error) {
			return nil, a.ClearDownloadHistory()
		},
		"DeleteDownloadHistoryItem": func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			return nil, a.DeleteDownloadHistoryItem(a0)
		},
		"GetFetchHistory": func(args []json.RawMessage) (interface{}, error) {
			return a.GetFetchHistory()
		},
		"AddFetchHistory": func(args []json.RawMessage) (interface{}, error) {
			var a0 backend.FetchHistoryItem
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			return nil, a.AddFetchHistory(a0)
		},
		"ClearFetchHistory": func(args []json.RawMessage) (interface{}, error) {
			return nil, a.ClearFetchHistory()
		},
		"DeleteFetchHistoryItem": func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			return nil, a.DeleteFetchHistoryItem(a0)
		},
		"ClearFetchHistoryByType": func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			return nil, a.ClearFetchHistoryByType(a0)
		},
		"GetRecentFetches": func(args []json.RawMessage) (interface{}, error) {
			return a.GetRecentFetches()
		},
		"SaveRecentFetches": func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			return nil, a.SaveRecentFetches(a0)
		},

		// ── SETTINGS ────────────────────────────────────────────────────────
		"SaveSettings": func(args []json.RawMessage) (interface{}, error) {
			var a0 map[string]interface{}
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			return nil, a.SaveSettings(a0)
		},
		"LoadSettings": func(args []json.RawMessage) (interface{}, error) {
			return a.LoadSettings()
		},
		"SaveFonts": func(args []json.RawMessage) (interface{}, error) {
			var a0 []map[string]interface{}
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			return nil, a.SaveFonts(a0)
		},
		"LoadFonts": func(args []json.RawMessage) (interface{}, error) {
			return a.LoadFonts()
		},
		"GetDefaults": func(args []json.RawMessage) (interface{}, error) {
			return a.GetDefaults(), nil
		},

		// ── STATUS ──────────────────────────────────────────────────────────
		"GetAppVersion": func(args []json.RawMessage) (interface{}, error) {
			return a.GetAppVersion(), nil
		},
		"GetCommunityBreakStatuses": func(args []json.RawMessage) (interface{}, error) {
			return a.GetCommunityBreakStatuses(), nil
		},
		"GetCurrentIPInfo": func(args []json.RawMessage) (interface{}, error) {
			return a.GetCurrentIPInfo()
		},
		"CheckAPIStatus": func(args []json.RawMessage) (interface{}, error) {
			var a0, a1 string
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			if err := json.Unmarshal(args[1], &a1); err != nil {
				return nil, err
			}
			return a.CheckAPIStatus(a0, a1), nil
		},
		"CheckAPIStatusReport": func(args []json.RawMessage) (interface{}, error) {
			var a0, a1 string
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			if err := json.Unmarshal(args[1], &a1); err != nil {
				return nil, err
			}
			return a.CheckAPIStatusReport(a0, a1), nil
		},
		"FetchKazooStatusPayload": func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			return a.FetchKazooStatusPayload(a0)
		},
		"CheckCustomTidalAPI": func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			return a.CheckCustomTidalAPI(a0), nil
		},
		"CheckCustomQobuzAPI": func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			return a.CheckCustomQobuzAPI(a0), nil
		},
		"LogStatusConsole": func(args []json.RawMessage) (interface{}, error) {
			var a0, a1 string
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			if err := json.Unmarshal(args[1], &a1); err != nil {
				return nil, err
			}
			a.LogStatusConsole(a0, a1)
			return nil, nil
		},
		"IsFFmpegInstalled": func(args []json.RawMessage) (interface{}, error) {
			return a.IsFFmpegInstalled()
		},
		"IsFFprobeInstalled": func(args []json.RawMessage) (interface{}, error) {
			return a.IsFFprobeInstalled()
		},
		"CheckFFmpegInstalled": func(args []json.RawMessage) (interface{}, error) {
			return a.CheckFFmpegInstalled()
		},
		"IsBrewFFmpegInstalled": func(args []json.RawMessage) (interface{}, error) {
			return a.IsBrewFFmpegInstalled()
		},

		// ── AUDIO ───────────────────────────────────────────────────────────
		"GetTrackWaveform": func(args []json.RawMessage) (interface{}, error) {
			var a0 int64
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			return a.GetTrackWaveform(a0)
		},
		"GetTrackAudioInfo": func(args []json.RawMessage) (interface{}, error) {
			var a0 int64
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			return a.GetTrackAudioInfo(a0)
		},
		"ConvertAudio": func(args []json.RawMessage) (interface{}, error) {
			var a0 ConvertAudioRequest
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			return a.ConvertAudio(a0)
		},
		"ResampleAudio": func(args []json.RawMessage) (interface{}, error) {
			var a0 ResampleAudioRequest
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			return a.ResampleAudio(a0)
		},

		// ── GENRE ───────────────────────────────────────────────────────────
		"AuditLibraryGenres": func(args []json.RawMessage) (interface{}, error) {
			return a.AuditLibraryGenres()
		},
		"ReconcileLibraryGenres": func(args []json.RawMessage) (interface{}, error) {
			return a.ReconcileLibraryGenres()
		},
		"RepairLibraryGenres": func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			return a.RepairLibraryGenres(a0)
		},

		// ── ORGANIZE ────────────────────────────────────────────────────────
		"OrganizeLibraryFolders": func(args []json.RawMessage) (interface{}, error) {
			return a.OrganizeLibraryFolders()
		},
		"SelectFolder": func(args []json.RawMessage) (interface{}, error) {
			var a0 string
			if err := json.Unmarshal(args[0], &a0); err != nil {
				return nil, err
			}
			return a.SelectFolder(a0)
		},
		"SelectFile": func(args []json.RawMessage) (interface{}, error) {
			return a.SelectFile()
		},
	}
}

// ---------------------------------------------------------------------------
// API request handler (replaces the reflective dispatcher)
// ---------------------------------------------------------------------------

func (a *App) serveAPI(allowlist map[string]apiHandler, token string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// Panic recovery — a handler crash must not kill the server.
		defer func() {
			if p := recover(); p != nil {
				backend.Dbgf("serve API panic on %s: %v\n", r.URL.Path, p)
				http.Error(w, "internal error", http.StatusInternalServerError)
			}
		}()

		// POST only.
		if r.Method != http.MethodPost {
			http.Error(w, "POST required", http.StatusMethodNotAllowed)
			return
		}

		// Content-Type must be JSON.
		ct := r.Header.Get("Content-Type")
		if !strings.HasPrefix(strings.ToLower(ct), "application/json") {
			http.Error(w, "Content-Type must be application/json", http.StatusUnsupportedMediaType)
			return
		}

		// Host must be loopback.
		if !isLoopbackHost(r.Host) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}

		// Origin must be loopback when present.
		if !validateOrigin(r) {
			http.Error(w, "forbidden origin", http.StatusForbidden)
			return
		}

		// Launch token — checked before any decoding.
		if r.Header.Get("X-Kazoo-Token") != token {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}

		// Method allowlist — unknown names never dispatch.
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
			http.Error(w, "request too large", http.StatusRequestEntityTooLarge)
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
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(result)
	}
}

// ---------------------------------------------------------------------------
// WebSocket events handler
// ---------------------------------------------------------------------------

func (a *App) serveEvents(token string) http.HandlerFunc {
	upgrader := websocket.Upgrader{
		CheckOrigin: func(r *http.Request) bool {
			// Token-based auth replaces origin checks. The token in the query
			// string is verified below before upgrade.
			return true
		},
	}

	return func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if p := recover(); p != nil {
				backend.Dbgf("serve events panic: %v\n", p)
				http.Error(w, "internal error", http.StatusInternalServerError)
			}
		}()

		// Host must be loopback.
		if !isLoopbackHost(r.Host) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}

		// Token in query string (WebSocket API cannot set custom headers
		// before the upgrade, so the token travels as ?token=...).
		if r.URL.Query().Get("token") != token {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}

		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		// Read-size limit on the WebSocket — the event channel is server→client.
		conn.SetReadLimit(4096)
		serveHub.mu.Lock()
		serveHub.conns[conn] = true
		serveHub.mu.Unlock()
		// Reader loop only to detect close.
		go func() {
			for {
				if _, _, err := conn.ReadMessage(); err != nil {
					serveHub.mu.Lock()
					delete(serveHub.conns, conn)
					serveHub.mu.Unlock()
					conn.Close()
					return
				}
			}
		}()
	}
}

// ---------------------------------------------------------------------------
// StartServe — the entry point for headless mode
// ---------------------------------------------------------------------------

// StartServe blocks, serving the API, event stream, media streamer and the
// shimmed frontend on addr. It generates a cryptographic launch token and
// prints it to stdout so the Android shell and browser QA can capture it.
func (a *App) StartServe(addr string) error {
	// Enforce loopback binding — a non-loopback address would expose the
	// server on the LAN without any network-level authentication.
	host, _, err := net.SplitHostPort(addr)
	if err == nil && !isLoopbackHost(host) {
		return fmt.Errorf("serve mode only binds to loopback addresses; got %q", addr)
	}

	token := generateToken()
	serveHub = &eventHub{conns: map[*websocket.Conn]bool{}}
	allowlist := a.buildAPIAllowlist()

	dist, err := fs.Sub(assets, "frontend/dist")
	if err != nil {
		return err
	}
	indexHTML, err := fs.ReadFile(dist, "index.html")
	if err != nil {
		return err
	}
	// The shim must define window.go/window.runtime before the app bundle
	// (a deferred module) executes — a plain head script guarantees that.
	shimURL := "/wails-shim.js?token=" + token
	patched := strings.Replace(string(indexHTML), "<head>", `<head><script src="`+shimURL+`"></script>`, 1)

	mux := http.NewServeMux()
	mux.HandleFunc("/api/", a.serveAPI(allowlist, token))
	mux.HandleFunc("/events", a.serveEvents(token))
	mux.HandleFunc("/wails-shim.js", func(w http.ResponseWriter, r *http.Request) {
		// Inject the token into the shim so the frontend passes it in
		// every API call and WebSocket connection automatically.
		w.Header().Set("Content-Type", "application/javascript")
		w.Write([]byte(buildWailsShimJS(token)))
	})
	media := backend.MediaHTTPHandler()
	mux.Handle("/media/", media)
	mux.Handle("/cover", media)
	mux.Handle("/artistart", media)
	fileServer := http.FileServer(http.FS(dist))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" || r.URL.Path == "/index.html" {
			w.Header().Set("Content-Type", "text/html")
			w.Write([]byte(patched))
			return
		}
		fileServer.ServeHTTP(w, r)
	})

	server := &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: httpReadHeaderTimeout,
		ReadTimeout:       httpReadTimeout,
		WriteTimeout:      httpWriteTimeout,
		IdleTimeout:       httpIdleTimeout,
	}

	backend.Dbgf("serve mode listening on %s\n", addr)
	// Print the token so the Android shell and browser QA can capture it.
	// The Android app reads stdout line-by-line and looks for this prefix.
	fmt.Printf("KAZOO_TOKEN=%s\n", token)
	fmt.Println("Kazoo serving on http://" + addr)
	return server.ListenAndServe()
}

// ---------------------------------------------------------------------------
// Wails shim — injected into <head> to impersonate the Wails bridge
// ---------------------------------------------------------------------------

func buildWailsShimJS(token string) string {
	return `(function () {
  var TOKEN = '` + token + `';
  var call = function (m, args) {
    return fetch('/api/' + m, {
      method: 'POST',
      headers: {
        'Content-Type': 'application/json',
        'X-Kazoo-Token': TOKEN,
      },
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
    Quit: function () {},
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

  function connect() {
    var proto = location.protocol === 'https:' ? 'wss://' : 'ws://';
    var ws = new WebSocket(proto + location.host + '/events?token=' + TOKEN);
    ws.onmessage = function (e) {
      try {
        var msg = JSON.parse(e.data);
        (listeners[msg.name] || []).slice().forEach(function (cb) {
          cb.apply(null, msg.data || []);
        });
      } catch (err) { /* ignore malformed frames */ }
    };
    ws.onclose = function () { setTimeout(connect, 1500); };
  }
  connect();
})();
`
}
