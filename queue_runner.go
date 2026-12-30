package main

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"kazoo/backend"
)

// The download queue runner: a single backend worker that consumes queued
// items one at a time. The frontend only enqueues (and renders queue state) —
// closing the app mid-batch is safe, and restarts resume automatically.

type runnerSettings struct {
	downloader            string
	autoOrder             []string
	downloadPath          string
	folderTemplate        string
	filenameTemplate      string
	albumFilenameTemplate string
	useSeparateAlbumFile  bool
	trackNumber           bool
	useFirstArtistOnly    bool
	useSingleGenre        bool
	embedGenre            bool
	embedLyrics           bool
	embedMaxQualityCover  bool
	saveCover             bool
	autoDownloadLyrics    bool
	// Playlist downloads: own folder at the root, and whether its name
	// carries the owner ("Road Trip, alice").
	createPlaylistFolder    bool
	playlistOwnerFolderName bool
	customTidalAPI          string
	customQobuzAPI          string
}

func settingsString(m map[string]interface{}, key, def string) string {
	if v, ok := m[key].(string); ok && strings.TrimSpace(v) != "" {
		return v
	}
	return def
}

func settingsBool(m map[string]interface{}, key string, def bool) bool {
	if v, ok := m[key].(bool); ok {
		return v
	}
	return def
}

func sanitizeOrder(order string) []string {
	allowed := map[string]bool{"tidal": true, "qobuz": true, "amazon": true}
	seen := map[string]bool{}
	out := []string{}
	for _, p := range strings.Split(strings.ToLower(order), "-") {
		p = strings.TrimSpace(p)
		if allowed[p] && !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	if len(out) == 0 {
		return []string{"tidal", "qobuz", "amazon"}
	}
	return out
}

func (a *App) loadRunnerSettings() runnerSettings {
	m, err := a.LoadSettings()
	if err != nil || m == nil {
		// Sanitizing an empty map fills the naming defaults, so a missing or
		// unreadable config still files downloads into the library layout.
		m = backend.SanitizeSettingsMap(map[string]interface{}{})
	}
	rs := runnerSettings{
		downloader:   settingsString(m, "downloader", "auto"),
		autoOrder:    sanitizeOrder(settingsString(m, "autoOrder", "tidal-qobuz-amazon")),
		downloadPath: settingsString(m, "downloadPath", ""),
		// Absent keys were filled by SanitizeSettingsMap; a stored "" is a
		// deliberate "no subfolder" and must not be replaced by the default.
		folderTemplate:        settingsString(m, "folderTemplate", ""),
		filenameTemplate:      settingsString(m, "filenameTemplate", backend.DefaultFilenameTemplate),
		albumFilenameTemplate: settingsString(m, "albumFilenameTemplate", backend.DefaultAlbumFilenameTemplate),
		useSeparateAlbumFile:  settingsBool(m, "useSeparateAlbumFilename", false),
		trackNumber:           settingsBool(m, "trackNumber", false),
		useFirstArtistOnly:    settingsBool(m, "useFirstArtistOnly", false),
		useSingleGenre:        settingsBool(m, "useSingleGenre", false),
		embedGenre:            settingsBool(m, "embedGenre", len(m) == 0), // on for new installs, as in settings.ts
		embedLyrics:           settingsBool(m, "embedLyrics", false),
		embedMaxQualityCover:  settingsBool(m, "embedMaxQualityCover", false),
		saveCover:             settingsBool(m, "saveCover", false),
		autoDownloadLyrics:    settingsBool(m, "autoDownloadLyrics", true),
		// Defaults match the frontend's (lib/settings.ts).
		createPlaylistFolder:    settingsBool(m, "createPlaylistFolder", true),
		playlistOwnerFolderName: settingsBool(m, "playlistOwnerFolderName", false),
	}
	if v := settingsString(m, "customTidalApi", ""); strings.HasPrefix(strings.TrimSpace(v), "https://") {
		rs.customTidalAPI = strings.TrimRight(strings.TrimSpace(v), "/")
	}
	if v := settingsString(m, "customQobuzApi", ""); strings.HasPrefix(strings.TrimSpace(v), "https://") {
		rs.customQobuzAPI = strings.TrimRight(strings.TrimSpace(v), "/")
	}
	return rs
}

// firstArtist returns the primary (first) credited artist. Only ";" splits a
// multi-artist field — real band names contain commas ("Chunk! No, Captain
// Chunk!"), ampersands and slashes, so splitting on those mangles them.
// It is backend.GetFirstArtist, so folders (here) and file names (the
// downloaders) can never pick different primary artists.
func firstArtist(artists string) string {
	return backend.GetFirstArtist(artists)
}

// isExplicitSourcePin reports whether the source was chosen outright, in
// which case no other source is tried. Two cases qualify: the Source
// dropdown pinning a service, and a Qobuz-native search result (qobuz_
// pseudo-ISRC), which has no Spotify ID to look up anywhere else.
//
// A service stamped from the quality badge is deliberately NOT a pin — it
// is the preferred first attempt, so "best quality" never turns into "no
// download" when that source can't actually serve the track.
func isExplicitSourcePin(itemService, itemISRC, configuredDownloader string) bool {
	if strings.HasPrefix(strings.ToLower(itemISRC), "qobuz_") {
		return true
	}
	return itemService == "" && configuredDownloader != "auto"
}

// deliveryNote says how a successful download relates to the quality badge
// (AUD-006: auto mode falls back, but says so). preferred is the badge's
// source ("" when there was no badge), delivered the source that produced
// the file, badgeErr why the badge source could not deliver. A fallback
// returns the badge source and that reason; otherwise both are empty.
func deliveryNote(preferred, delivered, badgeErr string) (fallbackFrom, reason string) {
	if preferred == "" || strings.EqualFold(preferred, delivered) {
		return "", ""
	}
	if strings.TrimSpace(badgeErr) == "" {
		badgeErr = "not available from that source"
	}
	return strings.ToLower(preferred), badgeErr
}

// buildSourceOrder puts the preferred source (the one the quality badge
// showed) first, then the configured order with that source removed so
// nothing is attempted twice. Best quality leads; the rest are the safety
// net for when it can't actually deliver the track.
func buildSourceOrder(preferred string, autoOrder []string) []string {
	order := make([]string, 0, len(autoOrder)+1)
	if preferred != "" {
		order = append(order, preferred)
	}
	for _, svc := range autoOrder {
		if !strings.EqualFold(svc, preferred) {
			order = append(order, svc)
		}
	}
	return order
}

func categoryLabel(albumType string) string {
	switch strings.ToLower(strings.TrimSpace(albumType)) {
	case "single":
		return "Singles"
	case "compilation":
		return "Compilations"
	case "ep":
		return "EPs"
	default:
		return "Albums"
	}
}

// renderFolderTemplate ports the frontend template: {artist} {artists} {album}
// {album_artist} {title} {isrc} {track} {total_tracks} {total_discs} {year}
// {date} {playlist}. Slashes inside values become spaces; each rendered
// segment is sanitized for the filesystem.
// reEmptyBrackets: leftovers when a token rendered empty — "[] Album" from
// "[{year}] {album}" with no year.
var reEmptyBrackets = regexp.MustCompile(`\[\s*\]|\(\s*\)|\{\s*\}`)

func renderFolderTemplate(tpl string, values map[string]string) []string {
	if strings.TrimSpace(tpl) == "" {
		return nil
	}
	out := tpl
	for k, v := range values {
		// Folders belong to the PRIMARY artist. A collaboration credited to
		// "A; B" must land in A's folder, not a combined "A; B" folder —
		// the library still knows both own the release. ({artists} stays
		// full for anyone who explicitly wants every name.)
		if k == "artist" || k == "album_artist" {
			v = firstArtist(v)
		}
		// Fold Unicode punctuation so tag-spelling variants (blink‐182 vs
		// blink-182) can't split one artist across look-alike folders.
		v = backend.FoldPunctuation(v)
		out = strings.ReplaceAll(out, "{"+k+"}", strings.ReplaceAll(v, "/", " "))
	}
	segs := []string{}
	for _, part := range strings.Split(out, "/") {
		part = strings.TrimSpace(reEmptyBrackets.ReplaceAllString(part, ""))
		if part == "" {
			continue
		}
		segs = append(segs, backend.SanitizeFilename(part))
	}
	return segs
}

// backfillItemMetadata fills gaps from a single-track Spotify fetch so the
// folder template and tags always have album artist / release date / number.
func (a *App) backfillItemMetadata(parent context.Context, item *backend.DownloadItem) {
	if item.SpotifyID == "" {
		return
	}
	// A missing disc count matters too: it decides whether {disc} shows,
	// and the existence check must use the same count the download will.
	if item.ReleaseDate != "" && item.TrackNo > 0 && item.AlbumArtist != "" && item.Category != "" && item.TotalDiscs > 0 {
		return
	}
	ctx, cancel := context.WithTimeout(parent, 15*time.Second)
	defer cancel()
	// Semicolon-joined: these strings feed firstArtist (folders) and the tag
	// writer, both of which split on ";" only.
	data, err := backend.GetFilteredSpotifyData(ctx, "https://open.spotify.com/track/"+item.SpotifyID, false, 0, backend.ArtistFieldSeparator, nil)
	if err != nil {
		return
	}
	var resp struct {
		Track struct {
			AlbumName   string `json:"album_name"`
			AlbumArtist string `json:"album_artist"`
			AlbumType   string `json:"album_type"`
			ReleaseDate string `json:"release_date"`
			TrackNumber int    `json:"track_number"`
			DiscNumber  int    `json:"disc_number"`
			TotalTracks int    `json:"total_tracks"`
			TotalDiscs  int    `json:"total_discs"`
			Images      string `json:"images"`
			UPC         string `json:"upc"`
			Copyright   string `json:"copyright"`
			Publisher   string `json:"publisher"`
			Artists     string `json:"artists"`
			DurationMs  int    `json:"duration_ms"`
		} `json:"track"`
	}
	raw, err := json.Marshal(data)
	if err != nil || json.Unmarshal(raw, &resp) != nil {
		return
	}
	t := resp.Track
	if item.AlbumName == "" && t.AlbumName != "" {
		item.AlbumName = t.AlbumName
	}
	if item.AlbumArtist == "" && t.AlbumArtist != "" {
		item.AlbumArtist = t.AlbumArtist
	}
	if item.ReleaseDate == "" && t.ReleaseDate != "" {
		item.ReleaseDate = t.ReleaseDate
	}
	if item.TrackNo == 0 && t.TrackNumber > 0 {
		item.TrackNo = t.TrackNumber
	}
	if item.DiscNo == 0 && t.DiscNumber > 0 {
		item.DiscNo = t.DiscNumber
	}
	if item.TotalTracks == 0 && t.TotalTracks > 0 {
		item.TotalTracks = t.TotalTracks
	}
	if item.TotalDiscs == 0 && t.TotalDiscs > 0 {
		item.TotalDiscs = t.TotalDiscs
	}
	if item.CoverURL == "" && t.Images != "" {
		item.CoverURL = t.Images
	}
	if item.UPC == "" && t.UPC != "" {
		item.UPC = t.UPC
	}
	if item.Copyright == "" && t.Copyright != "" {
		item.Copyright = t.Copyright
	}
	if item.Publisher == "" && t.Publisher != "" {
		item.Publisher = t.Publisher
	}
	if item.Artists == "" && t.Artists != "" {
		item.Artists = t.Artists
	}
	if item.DurationMs == 0 && t.DurationMs > 0 {
		item.DurationMs = t.DurationMs
	}
	if item.Category == "" && t.AlbumType != "" {
		item.Category = categoryLabel(t.AlbumType)
	}
}

// playlistFolderName is the name a playlist's downloads file under and the
// value of the {playlist} token: the playlist name, plus ", <owner>" when
// the owner setting is on and the owner differs from the name. Mirrors
// buildPlaylistFolderName in frontend/src/lib/playlist.ts.
func playlistFolderName(name, owner string, includeOwner bool) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return ""
	}
	owner = strings.TrimSpace(owner)
	if !includeOwner || owner == "" || strings.EqualFold(owner, name) {
		return name
	}
	return name + ", " + owner
}

// folderTemplateOrganizes reports whether the folder template already files
// downloads into folders of their own.
func folderTemplateOrganizes(tpl string) bool {
	for _, tok := range []string{"{album}", "{album_artist}", "{artist}", "{playlist}"} {
		if strings.Contains(tpl, tok) {
			return true
		}
	}
	return false
}

// playlistGetsOwnFolder is the folder-precedence rule for playlist
// downloads, shared with the cover and lyrics downloads
// (playlistGetsOwnFolder in frontend/src/lib/playlist.ts; one table of
// cases pins both): "<root>/<playlist>" when "Create playlist folder" is on
// and the folder template does not organize the files itself.
func playlistGetsOwnFolder(createPlaylistFolder bool, folderTemplate, playlistFolder string) bool {
	return createPlaylistFolder && playlistFolder != "" && !folderTemplateOrganizes(folderTemplate)
}

// resolveItemOutputDir computes the destination folder from settings + item.
//
// Folder precedence, the single definition for queued audio:
//  1. the download root;
//  2. the playlist's own folder, when playlistGetsOwnFolder says so;
//  3. the folder template, with {playlist} = the playlist folder name.
func resolveItemOutputDir(rs runnerSettings, item *backend.DownloadItem, displayArtist, displayAlbumArtist string) (outputDir string, trackForTemplate int) {
	outputDir = rs.downloadPath
	// Everything files into its template folder — nothing lands loose at the
	// download root just because it was queued as a single.
	hasSubfolder := strings.TrimSpace(rs.folderTemplate) != ""
	trackForTemplate = item.Position
	if hasSubfolder && item.TrackNo > 0 {
		trackForTemplate = item.TrackNo
	}
	playlist := playlistFolderName(item.PlaylistName, item.PlaylistOwner, rs.playlistOwnerFolderName)
	if playlistGetsOwnFolder(rs.createPlaylistFolder, rs.folderTemplate, playlist) {
		outputDir = filepath.Join(outputDir, backend.SanitizeFilename(strings.ReplaceAll(playlist, "/", " ")))
	}
	if !hasSubfolder {
		return outputDir, trackForTemplate
	}
	year := ""
	if len(item.ReleaseDate) >= 4 {
		year = item.ReleaseDate[:4]
	}
	albumArtist := displayAlbumArtist
	if albumArtist == "" {
		albumArtist = displayArtist
	}
	values := map[string]string{
		"artist":       displayArtist,
		"artists":      item.Artists,
		"album":        item.AlbumName,
		"album_artist": albumArtist,
		"title":        item.TrackName,
		"isrc":         item.ISRC,
		"track":        fmt.Sprintf("%02d", trackForTemplate),
		"total_tracks": fmt.Sprintf("%d", item.TotalTracks),
		"total_discs":  fmt.Sprintf("%d", item.TotalDiscs),
		"year":         year,
		"date":         item.ReleaseDate,
		"playlist":     playlist,
	}
	for _, seg := range renderFolderTemplate(rs.folderTemplate, values) {
		outputDir = filepath.Join(outputDir, seg)
	}
	return outputDir, trackForTemplate
}

// The two network lookups of the source walk. Variables so tests can run the
// walk without the network.
var (
	probeTrackQuality = backend.GetBestTrackQuality
	lookUpSourceURLs  = func(ctx context.Context, spotifyID string) *backend.SongLinkURLs {
		u, err := backend.NewSongLinkClientContext(ctx).GetAllURLsFromSpotify(spotifyID, "")
		if err != nil {
			return nil
		}
		return u
	}
)

// runDownloadQueue is the worker loop. Started once at app startup.
func (a *App) runDownloadQueue() {
	ahead := newDownloadPreparer()
	for {
		// A home library has its own queue; this PC's waits until disconnect.
		if backend.IsQueuePaused() || a.home.Load() != nil {
			time.Sleep(1500 * time.Millisecond)
			continue
		}
		item, ctx, end, ok := backend.ClaimNextQueued()
		if !ok {
			time.Sleep(1200 * time.Millisecond)
			continue
		}
		ahead.prepare(append([]backend.DownloadItem{item}, backend.PeekQueued(lookAhead)...), a.prepareDownload)
		a.processQueueItem(ctx, item)
		if path, people := backend.QueueItemResult(item.ID); path != "" && len(people) > 0 {
			a.libraryJob(func() {
				if err := backend.SaveDownloadedTrack(people, path); err != nil {
					backend.Dbgf("My library: %v\n", err)
					return
				}
				a.emit("library:changed", map[string]any{"kind": "saved"})
			})
		}
		// Only now is the item's flow over: a removal waiting on it may
		// drop the row.
		end()
	}
}

// lookAhead is how many waiting songs have their lookups done while the current
// one downloads. Songs still download one at a time; most of a song's time
// used to be lookups that every other song sat waiting for.
const lookAhead = 3

// downloadPreparer runs the lookups of upcoming songs, two at a time and once
// per song. Only the queue runner uses it.
type downloadPreparer struct {
	started map[string]bool
	slots   chan struct{}
	last    chan struct{} // closed once the genre of the song started last is in
}

func newDownloadPreparer() *downloadPreparer {
	return &downloadPreparer{started: map[string]bool{}, slots: make(chan struct{}, 2)}
}

// prepare starts run for each item not started yet. The first item is the one
// about to download, so it does not wait for a slot. The genre lookups run
// returns go one after the other in queue order, or later songs would hold up
// the current one.
func (p *downloadPreparer) prepare(items []backend.DownloadItem, run func(backend.DownloadItem) (genre func())) {
	started := map[string]bool{}
	for i, item := range items {
		started[item.ID] = true
		if p.started[item.ID] {
			continue
		}
		before, done := p.last, make(chan struct{})
		p.last = done
		go func() {
			defer close(done)
			if i > 0 {
				p.slots <- struct{}{}
			}
			genre := run(item)
			if i > 0 {
				<-p.slots
			}
			if before != nil {
				<-before
			}
			if genre != nil {
				genre()
			}
		}()
	}
	p.started = started // songs that left the window are forgotten
}

// prepareDownload does the lookups processQueueItem and the downloaders will
// need for item. It changes nothing: the answers are remembered in the backend
// (recentLookups), and anything that fails here is simply asked again. It
// returns the genre lookup, if there is one to make.
func (a *App) prepareDownload(item backend.DownloadItem) (genre func()) {
	rs := a.loadRunnerSettings()
	qobuzOnly := strings.HasPrefix(strings.ToLower(item.ISRC), "qobuz_")
	if item.SpotifyID == "" && !qobuzOnly {
		return nil
	}
	isrc := strings.TrimSpace(item.ISRC)
	if isrc == "" {
		isrc = backend.ResolveTrackISRC(item.SpotifyID)
	}
	if !qobuzOnly && item.AlbumID != "" && backend.FindTrackByISRC(isrc) != nil {
		return nil // copied from the library instead
	}
	var wg sync.WaitGroup
	wg.Go(func() { backend.PrepareCover(item.CoverURL, rs.embedMaxQualityCover) })
	wg.Go(func() {
		if !qobuzOnly {
			if rs.downloader != "auto" && rs.downloader != "qobuz" {
				return
			}
			if q, err := probeTrackQuality(item.SpotifyID); err != nil || !strings.EqualFold(q.Source, "qobuz") {
				return
			}
		}
		artist, _, _ := itemArtists(rs, item)
		genre = backend.PrepareQobuzDownload(isrc, item.TrackName, artist, item.AlbumName, item.DurationMs/1000, rs.useSingleGenre, rs.embedGenre)
	})
	if item.SpotifyID != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_, _ = backend.GetFilteredSpotifyData(ctx, "https://open.spotify.com/track/"+item.SpotifyID, false, 0, backend.ArtistFieldSeparator, nil)
	}
	wg.Wait()
	return genre
}

// itemArtists returns the artist a song files under, all its artists and its
// album artist, as the settings want them written.
func itemArtists(rs runnerSettings, item backend.DownloadItem) (artist, all, albumArtist string) {
	artist, all, albumArtist = item.ArtistName, item.Artists, item.AlbumArtist
	if artist == "" {
		artist = item.Artists
	}
	if all == "" {
		all = item.ArtistName
	}
	if rs.useFirstArtistOnly {
		artist = firstArtist(artist)
		if albumArtist != "" {
			albumArtist = firstArtist(albumArtist)
		}
	}
	return artist, all, albumArtist
}

// firstLine keeps a failure reason to one readable line in the phase log.
func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexAny(s, "\r\n"); i >= 0 {
		s = s[:i]
	}
	// The downloaders' generic wrappers say nothing a queue note needs and
	// push the actual reason past the cut ("Download failed: failed to get
	// download URL: zarz verification failed: …").
	for trimmed := true; trimmed; {
		trimmed = false
		for _, prefix := range []string{"Download failed: ", "failed to get download URL: "} {
			if len(s) > len(prefix) && strings.EqualFold(s[:len(prefix)], prefix) {
				s, trimmed = strings.TrimSpace(s[len(prefix):]), true
			}
		}
	}
	if s == "" {
		return "no reason given"
	}
	// Cut by characters, not bytes, so a multi-byte character ("—") is never
	// split into invalid UTF-8.
	if runes := []rune(s); len(runes) > 120 {
		s = string(runes[:117]) + "..."
	}
	return s
}

// processQueueItem runs one claimed item. ctx is cancelled when the row is
// removed (see backend/download_cancel.go); the flow then stops without
// producing or reporting a file.
func (a *App) processQueueItem(ctx context.Context, item backend.DownloadItem) {
	// Phase timings: "preparing" stalls are invisible without them.
	// KAZOO_DEBUG=1 to see where an item's startup latency goes.
	phaseStart := time.Now()
	lastPhase := phaseStart
	phase := func(name string) {
		now := time.Now()
		backend.Dbgf("queue[%s] %s: %dms (total %dms)\n", item.TrackName, name,
			now.Sub(lastPhase).Milliseconds(), now.Sub(phaseStart).Milliseconds())
		lastPhase = now
	}

	if ctx.Err() != nil {
		return // removed before it started
	}
	// Shown as the current song from here on, lookups included.
	backend.StartDownloadItem(item.ID)

	// Cross-album recording dedup: if this exact recording (same ISRC) is
	// already in the library, copy that file into this album and retag the
	// copy rather than downloading it a second time. The download is what's
	// expensive (rate limits, scheduled breaks) — the bytes are already on
	// disk. Copying keeps every album folder self-contained, so the library
	// reads correctly in other players too, not just in Kazoo. Different
	// versions (remix/live/re-record) carry different ISRCs and never dedupe.
	if item.AlbumID != "" {
		isrc := strings.TrimSpace(item.ISRC)
		if !strings.HasPrefix(strings.ToLower(isrc), "qobuz_") {
			if isrc == "" && item.SpotifyID != "" {
				isrc = backend.ResolveTrackISRC(item.SpotifyID)
			}
			if t := backend.FindTrackByISRC(isrc); t != nil && ctx.Err() == nil {
				// Record the membership first: it carries this album's
				// track/disc position, which the copy is retagged from.
				backend.AddAlbumRef(item.AlbumID, item.AlbumName, item.AlbumArtist, item.ReleaseDate, item.TrackNo, item.DiscNo, t.ID)
				from := t.Album
				if from == "" {
					from = "another album"
				}
				if path, err := a.MaterializeAlbumRef(backend.AlbumKeyFor(item.AlbumArtist, item.AlbumName), t.ID); err == nil {
					backend.SkipDownloadItemWithNote(item.ID, path,
						"Already in library on “"+from+"” — copied here instead of downloading again")
				} else {
					// Copy failed (permissions, disk, name clash): the link
					// still stands, so the track shows up in the album.
					backend.Dbgf("dedup copy failed, keeping link: %v\n", err)
					backend.SkipDownloadItemWithNote(item.ID, t.Path,
						"Already in library on “"+from+"” — linked to this album")
				}
				a.emit("library:changed", map[string]any{"kind": "albumref"})
				return
			}
		}
	}
	phase("dedup-check")
	rs := a.loadRunnerSettings()
	a.backfillItemMetadata(ctx, &item)
	phase("metadata-backfill")
	if ctx.Err() != nil {
		return // removed while preparing; nothing was produced
	}

	displayArtist, fullArtists, displayAlbumArtist := itemArtists(rs, item)

	outputDir, trackForTemplate := resolveItemOutputDir(rs, &item, displayArtist, displayAlbumArtist)
	playlistName := playlistFolderName(item.PlaylistName, item.PlaylistOwner, rs.playlistOwnerFolderName)
	// Everything files into its template folder — nothing lands loose at the
	// download root just because it was queued as a single.
	hasSubfolder := strings.TrimSpace(rs.folderTemplate) != ""
	filenameFormat := rs.filenameTemplate
	if item.ApplyFolder && rs.useSeparateAlbumFile && strings.TrimSpace(rs.albumFilenameTemplate) != "" {
		filenameFormat = rs.albumFilenameTemplate
	}

	// Already in the library? Mark skipped without downloading.
	if item.TrackName != "" && displayArtist != "" {
		checks := a.CheckFilesExistence(outputDir, rs.downloadPath, []CheckFileExistenceRequest{{
			SpotifyID:           item.SpotifyID,
			TrackName:           item.TrackName,
			ArtistName:          displayArtist,
			Artists:             fullArtists,
			AlbumName:           item.AlbumName,
			AlbumArtist:         displayAlbumArtist,
			Category:            item.Category,
			UPC:                 item.UPC,
			ReleaseDate:         item.ReleaseDate,
			ISRC:                item.ISRC,
			TrackNumber:         item.TrackNo,
			DiscNumber:          item.DiscNo,
			TotalTracks:         item.TotalTracks,
			TotalDiscs:          item.TotalDiscs,
			Position:            trackForTemplate,
			UseAlbumTrackNumber: hasSubfolder,
			FilenameFormat:      filenameFormat,
			IncludeTrackNumber:  rs.trackNumber,
			AudioFormat:         "flac",
			PlaylistName:        playlistName,
			PlaylistOwner:       item.PlaylistOwner,
		}})
		phase("exists-check")
		if len(checks) > 0 && checks[0].Exists {
			backend.SkipDownloadItem(item.ID, checks[0].FilePath)
			return
		}
	}

	baseReq := DownloadRequest{
		TrackName:            item.TrackName,
		ArtistName:           displayArtist,
		AlbumName:            item.AlbumName,
		AlbumArtist:          displayAlbumArtist,
		ReleaseDate:          item.ReleaseDate,
		CoverURL:             item.CoverURL,
		OutputDir:            outputDir,
		FilenameFormat:       filenameFormat,
		Artists:              fullArtists,
		Category:             item.Category,
		UPC:                  item.UPC,
		TrackNumber:          rs.trackNumber,
		Position:             trackForTemplate,
		UseAlbumTrackNumber:  hasSubfolder,
		SpotifyID:            item.SpotifyID,
		EmbedLyrics:          rs.embedLyrics,
		EmbedMaxQualityCover: rs.embedMaxQualityCover,
		Duration:             item.DurationMs / 1000,
		ItemID:               item.ID,
		SpotifyTrackNumber:   item.TrackNo,
		SpotifyDiscNumber:    item.DiscNo,
		SpotifyTotalTracks:   item.TotalTracks,
		SpotifyTotalDiscs:    item.TotalDiscs,
		ISRC:                 item.ISRC,
		Copyright:            item.Copyright,
		Publisher:            item.Publisher,
		UseFirstArtistOnly:   rs.useFirstArtistOnly,
		UseSingleGenre:       rs.useSingleGenre,
		EmbedGenre:           rs.embedGenre,
		SaveCover:            rs.saveCover,
		TidalAPIURL:          rs.customTidalAPI,
		QobuzAPIURL:          rs.customQobuzAPI,
		// Filename tokens only ({playlist}, {creator}): the folder is
		// already decided by resolveItemOutputDir.
		PlaylistName:  playlistName,
		PlaylistOwner: item.PlaylistOwner,
	}
	if item.TrackName != "" && displayArtist != "" {
		baseReq.Query = item.TrackName + " " + displayArtist
	}

	service := item.Service
	if service == "" {
		service = rs.downloader
	}

	tryService := func(svc, serviceURL string) DownloadResponse {
		phase("start-download:" + svc)
		req := baseReq
		req.Service = svc
		req.ServiceURL = serviceURL
		req.QueueAttempt = true // the runner sets the final status
		resp, err := a.DownloadTrack(req)
		if err != nil && resp.Error == "" {
			resp.Error = err.Error()
		}
		// Say which happened. A single "download-done" on both paths makes a
		// failed track read as a success in the log, which is how a whole
		// batch lost to a server break looked like a clean run.
		if resp.Success {
			phase("download-ok:" + svc)
		} else {
			phase("download-failed:" + svc + " (" + firstLine(resp.Error) + ")")
		}
		return resp
	}

	// Set when a source couldn't be asked because it is on a break. The other
	// sources are still tried; the track only waits if none delivers.
	onBreak := false
	var breakWait time.Duration // until the first of those sources is back
	var breakReason string      // what that source said
	noteBreak := func(svc, msg string) {
		wait, ok := backend.SourceBreakWait(svc, msg)
		if ok && (!onBreak || wait < breakWait) {
			onBreak, breakWait, breakReason = true, wait, msg
		}
	}

	finish := func(resp DownloadResponse, lastErr string, tried int) {
		if resp.Success {
			if rs.autoDownloadLyrics && resp.File != "" && item.SpotifyID != "" && !resp.AlreadyExists {
				go func() {
					client := backend.NewLyricsClient()
					client.DownloadLyricsForFile(resp.File, item.SpotifyID, item.TrackName, displayArtist, item.AlbumName)
				}()
			}
			return
		}
		if resp.Cancelled {
			return // already marked skipped/cancelled downstream
		}
		msg := lastErr
		if msg == "" {
			msg = "Download failed"
		}
		if tried > 1 {
			msg = fmt.Sprintf("%s (%d sources tried)", msg, tried)
		}
		if onBreak {
			// Another try is worth it once the source is back.
			backend.ParkDownloadItem(item.ID, breakWait, breakReason, msg)
			return
		}
		backend.FailDownloadItem(item.ID, msg)
	}

	explicitPin := isExplicitSourcePin(item.Service, item.ISRC, rs.downloader)
	if explicitPin && service != "auto" {
		resp := tryService(service, "")
		if resp.Success && !resp.AlreadyExists {
			backend.SetItemDelivery(item.ID, strings.ToLower(service), "", "")
		}
		if !resp.Success {
			noteBreak(service, resp.Error)
		}
		finish(resp, resp.Error, 1)
		return
	}
	// Otherwise the stamped service is the quality badge's source — a
	// preference, not a pin. It goes first (that's the quality you were
	// shown, and it costs no probe), but a source that fails must never
	// sink the download while another one has the track.
	preferred := ""
	if service != "auto" {
		preferred = strings.ToLower(service)
	}

	// Auto: walk the source order; songlink URLs fetched lazily only when a
	// tidal/amazon leg is actually reached.
	var urls *backend.SongLinkURLs
	urlsFetched := false
	ensureURLs := func() {
		if urlsFetched || item.SpotifyID == "" {
			return
		}
		urlsFetched = true
		urls = lookUpSourceURLs(ctx, item.SpotifyID) // stops if the row is removed
	}

	// Auto downloads from the source the quality badge showed — what you see
	// is what you get. A different source is only used when the user picks
	// one in the download screen's dropdown (item.Service, handled above),
	// or when there's no badge to honor (probe found nothing) — then the
	// configured source order decides.
	if item.SpotifyID != "" {
		// Time-boxed: a slow Spotify/Qobuz probe must not pin the item in
		// "preparing" — past the deadline the source-order walk takes over.
		// (Usually instant: the download page's badge probe warmed the cache.)
		type probeResult struct {
			q   backend.TrackQuality
			err error
		}
		probeCh := make(chan probeResult, 1)
		go func() {
			q, err := probeTrackQuality(item.SpotifyID)
			probeCh <- probeResult{q, err}
		}()
		var probe probeResult
		probed := false
		select {
		case probe = <-probeCh:
			probed = true
		case <-time.After(12 * time.Second):
			backend.Dbgln("badge-source probe timed out, using source order")
		case <-ctx.Done():
			return // removed while probing
		}
		phase("badge-probe")
		if probed && probe.err == nil && probe.q.Found && probe.q.Source != "" {
			backend.Dbgf("auto: badge source %s (%s)\n", probe.q.Source, probe.q.Label)
			preferred = strings.ToLower(probe.q.Source)
		}
	}

	order := buildSourceOrder(preferred, rs.autoOrder)

	lastErr := ""
	badgeErr := ""        // why the badge's source could not deliver (AUD-006)
	var attempts []string // "source: reason" for each failed source, in order
	tried := 0
	var lastResp DownloadResponse
	for _, svc := range order {
		serviceURL := ""
		switch svc {
		case "tidal", "amazon":
			// A songlink URL saves a lookup, but its absence doesn't mean
			// the source lacks the track — each downloader can resolve a
			// Spotify ID itself (Amazon via its own ISRC search, which finds
			// releases songlink doesn't map). Skipping on a missing URL made
			// a source look exhausted when it was never asked.
			ensureURLs()
			if urls != nil {
				if svc == "tidal" {
					serviceURL = urls.TidalURL
				} else {
					serviceURL = urls.AmazonURL
				}
			}
			if serviceURL == "" && item.SpotifyID == "" {
				if strings.EqualFold(svc, preferred) {
					badgeErr = "no link to that source for this track"
				}
				continue // nothing to resolve from
			}
		}
		tried++
		resp := tryService(svc, serviceURL)
		lastResp = resp
		if resp.Success || resp.Cancelled {
			if resp.Success && !resp.AlreadyExists {
				fallbackFrom, reason := deliveryNote(preferred, svc, badgeErr)
				if fallbackFrom != "" {
					phase("fallback:" + fallbackFrom + "->" + svc)
				}
				backend.SetItemDelivery(item.ID, svc, fallbackFrom, reason)
			}
			finish(resp, "", tried)
			return
		}
		lastErr = resp.Error
		if lastErr == "" {
			lastErr = resp.Message
		}
		if strings.EqualFold(svc, preferred) {
			badgeErr = firstLine(lastErr)
		}
		attempts = append(attempts, svc+": "+firstLine(lastErr))
		noteBreak(svc, lastErr)
	}
	if tried == 0 {
		lastResp = DownloadResponse{Success: false}
		lastErr = "No matching sources found"
	}
	if len(attempts) > 1 {
		// Every source's reason, not just the last one: "tidal: preview
		// download" says more than the final "amazon: 404" alone.
		lastErr = strings.Join(attempts, " · ")
	}
	finish(lastResp, lastErr, tried)
}
