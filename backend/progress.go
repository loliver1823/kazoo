package backend

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

type DownloadStatus string

const (
	StatusQueued      DownloadStatus = "queued"
	StatusDownloading DownloadStatus = "downloading"
	StatusCompleted   DownloadStatus = "completed"
	StatusFailed      DownloadStatus = "failed"
	StatusSkipped     DownloadStatus = "skipped"
)

type DownloadItem struct {
	ID           string         `json:"id"`
	TrackName    string         `json:"track_name"`
	ArtistName   string         `json:"artist_name"`
	AlbumName    string         `json:"album_name"`
	SpotifyID    string         `json:"spotify_id"`
	Status       DownloadStatus `json:"status"`
	Progress     float64        `json:"progress"`
	TotalSize    float64        `json:"total_size"`
	Speed        float64        `json:"speed"`
	StartTime    int64          `json:"start_time"`
	EndTime      int64          `json:"end_time"`
	ErrorMessage string         `json:"error_message"`
	FilePath     string         `json:"file_path"`
	// Track metadata captured at enqueue time so the backend queue runner can
	// download without the frontend — and so restarts resume with everything.
	Artists     string `json:"artists,omitempty"`
	AlbumArtist string `json:"album_artist,omitempty"`
	ReleaseDate string `json:"release_date,omitempty"`
	CoverURL    string `json:"cover_url,omitempty"`
	DurationMs  int    `json:"duration_ms,omitempty"`
	TrackNo     int    `json:"track_no,omitempty"`
	DiscNo      int    `json:"disc_no,omitempty"`
	TotalTracks int    `json:"total_tracks,omitempty"`
	TotalDiscs  int    `json:"total_discs,omitempty"`
	Copyright   string `json:"copyright,omitempty"`
	Publisher   string `json:"publisher,omitempty"`
	ISRC        string `json:"isrc,omitempty"`
	AlbumID     string `json:"album_id,omitempty"`
	Category    string `json:"category,omitempty"`
	UPC         string `json:"upc,omitempty"`
	Position    int    `json:"position,omitempty"`
	// Service pin: "" = follow settings; "qobuz" = Qobuz-direct search result.
	Service string `json:"service,omitempty"`
	// ApplyFolder: this item is part of an album/playlist batch. Folder
	// filing no longer depends on it (a set folder template always applies);
	// it still selects the album filename template for batch tracks.
	ApplyFolder bool `json:"apply_folder,omitempty"`
	// Playlist context: set when the track was queued from a playlist. It is
	// persisted with the item so a restarted queue files the audio exactly
	// like the playlist's covers, lyrics and M3U (see resolveItemOutputDir).
	PlaylistName  string `json:"playlist_name,omitempty"`
	PlaylistOwner string `json:"playlist_owner,omitempty"`

	// Source is the service that delivered the file. When auto mode had to
	// fall back from the quality badge's source (AUD-006), FallbackFrom
	// names that source and FallbackReason says why it could not deliver,
	// so the queue shows where the file really came from.
	Source         string `json:"source,omitempty"`
	FallbackFrom   string `json:"fallback_from,omitempty"`
	FallbackReason string `json:"fallback_reason,omitempty"`

	// Note says what a song that is taking long is waiting for.
	Note string `json:"note,omitempty"`

	// RetryAt is when a failed song is tried again by itself (Unix seconds,
	// 0 = not any more); Retries counts those tries (queue_retry.go).
	RetryAt int64 `json:"retry_at,omitempty"`
	Retries int   `json:"retries,omitempty"`

	// People asked for this download on a home server; it goes into their
	// "My library" when it is done.
	People []PersonID `json:"people,omitempty"`
}

var (
	currentProgress     float64
	currentProgressLock sync.RWMutex
	isDownloading       bool
	downloadingLock     sync.RWMutex
	currentSpeed        float64
	speedLock           sync.RWMutex

	rateLimitUntilMs int64
	rateLimitLock    sync.RWMutex

	// Cooldowns are tracked per source service — community endpoints take
	// their breaks on independent schedules, and a single shared clock made
	// the countdown bounce whenever a different service's 503 overwrote it.
	// Readers report the soonest-ending active entry: when the next source
	// comes back.
	cooldownByService = map[string]serviceCooldown{}
	cooldownEventID   int64
	cooldownLock      sync.RWMutex

	downloadQueue       []DownloadItem
	downloadQueueLock   sync.RWMutex
	queuePaused         bool
	queuePausedLock     sync.RWMutex
	currentItemID       string
	currentItemLock     sync.RWMutex
	totalDownloaded     float64
	totalDownloadedLock sync.RWMutex
	sessionStartTime    int64
	sessionStartLock    sync.RWMutex
)

type ProgressInfo struct {
	IsDownloading   bool    `json:"is_downloading"`
	MBDownloaded    float64 `json:"mb_downloaded"`
	SpeedMBps       float64 `json:"speed_mbps"`
	RateLimited     bool    `json:"rate_limited"`
	RateLimitSecs   int     `json:"rate_limit_secs"`
	Cooldown        bool    `json:"cooldown"`
	CooldownSecs    int     `json:"cooldown_secs"`
	CooldownMessage string  `json:"cooldown_message"`
	CooldownEventID int64   `json:"cooldown_event_id"`
	// NeedsPerson: a song waits for a check that only opens when someone is
	// there (home server), and asking for one now makes sense.
	NeedsPerson bool `json:"needs_person"`
	// PassWorked: the last check brought songs, so another one will too.
	PassWorked bool `json:"pass_worked"`
}

type DownloadQueueInfo struct {
	IsDownloading    bool           `json:"is_downloading"`
	Queue            []DownloadItem `json:"queue"`
	CurrentSpeed     float64        `json:"current_speed"`
	TotalDownloaded  float64        `json:"total_downloaded"`
	SessionStartTime int64          `json:"session_start_time"`
	QueuedCount      int            `json:"queued_count"`
	CompletedCount   int            `json:"completed_count"`
	FailedCount      int            `json:"failed_count"`
	SkippedCount     int            `json:"skipped_count"`
	// Community-server cooldown ("scheduled break") — the queue waits this
	// out instead of failing items.
	Cooldown        bool   `json:"cooldown"`
	CooldownSecs    int    `json:"cooldown_secs"`
	CooldownMessage string `json:"cooldown_message"`
	// NeedsCheck: the queue waits for a browser check, not for a break.
	NeedsCheck bool `json:"needs_check"`
	// Limits: what the services still allow (service_limits.go).
	Limits ServiceLimits `json:"limits"`
	// Set by GetDownloadQueueChanges only (queue_changes.go).
	Version   string         `json:"version,omitempty"`
	Unchanged bool           `json:"unchanged,omitempty"`
	Active    []DownloadItem `json:"active,omitempty"`
	// Paused: downloads hold between tracks until resumed.
	Paused bool `json:"paused"`
	// PersistError: why queue.json may not match this view ("" when it
	// does) — failed saves are reported, never shown as success.
	PersistError string `json:"persist_error,omitempty"`
}

// SetQueuePaused pauses/resumes the download queue (takes effect between
// tracks; the current file finishes).
func SetQueuePaused(paused bool) {
	queuePausedLock.Lock()
	queuePaused = paused
	queuePausedLock.Unlock()
}

func IsQueuePaused() bool {
	queuePausedLock.RLock()
	defer queuePausedLock.RUnlock()
	return queuePaused
}

// GetQueueItemStatus returns an item's current status ("" if it was removed
// from the queue) — batch loops check this so removing an upcoming track
// actually stops it from downloading.
func GetQueueItemStatus(id string) string {
	downloadQueueLock.RLock()
	defer downloadQueueLock.RUnlock()
	for i := range downloadQueue {
		if downloadQueue[i].ID == id {
			return string(downloadQueue[i].Status)
		}
	}
	return ""
}

// RemoveDownloadItems deletes the given rows. A row whose download is
// running is cancelled first and removed only after that download has
// terminated (see download_cancel.go), so no file can complete for a row
// that no longer exists. A download that does not confirm termination
// within downloadStopTimeout keeps its row (shown as cancelled) and
// ErrDownloadStillStopping is returned. Save failures are returned too.
func RemoveDownloadItems(ids []string) error {
	want := map[string]bool{}
	for _, id := range ids {
		want[id] = true
	}
	return removeQueueRows(func(item DownloadItem) bool { return want[item.ID] })
}

func removeQueueRows(sel func(DownloadItem) bool) error {
	_, err := removeQueueRowsReporting(sel)
	return err
}

// removeQueueRowsReporting removes the rows matching sel under the
// cancellation contract above and returns the ids it actually removed.
func removeQueueRowsReporting(sel func(DownloadItem) bool) (map[string]bool, error) {
	removed := map[string]bool{}
	waits := map[string]<-chan struct{}{}

	// Under the queue lock, so a claim (which registers the item under the
	// same lock) cannot slip between the active check and the removal.
	downloadQueueLock.Lock()
	kept := downloadQueue[:0]
	for _, item := range downloadQueue {
		if !sel(item) {
			kept = append(kept, item)
			continue
		}
		if done := cancelItemDownload(item.ID); done != nil {
			waits[item.ID] = done
			kept = append(kept, item) // removed once its download has stopped
			continue
		}
		removed[item.ID] = true
	}
	downloadQueue = kept
	markQueueChangedLocked()
	downloadQueueLock.Unlock()

	var stopErr error
	if len(waits) > 0 {
		running := waitDownloadsStopped(waits)
		stillRunning := map[string]bool{}
		for _, id := range running {
			stillRunning[id] = true
		}
		downloadQueueLock.Lock()
		kept := downloadQueue[:0]
		for _, item := range downloadQueue {
			if _, waited := waits[item.ID]; waited && !stillRunning[item.ID] {
				removed[item.ID] = true
				continue
			}
			kept = append(kept, item)
		}
		downloadQueue = kept
		markQueueChangedLocked()
		downloadQueueLock.Unlock()
		if len(running) > 0 {
			stopErr = fmt.Errorf("%w: %d item(s) kept as cancelled; remove them again once stopped", ErrDownloadStillStopping, len(running))
		}
	}
	return removed, errors.Join(stopErr, FlushDownloadQueue())
}

// RequeueDownloadItems puts failed/skipped items back to "queued". The
// returned error reports a failure to save the change.
func RequeueDownloadItems(ids []string) error {
	want := map[string]bool{}
	for _, id := range ids {
		want[id] = true
	}
	downloadQueueLock.Lock()
	for i := range downloadQueue {
		if want[downloadQueue[i].ID] && downloadQueue[i].Status != StatusDownloading {
			downloadQueue[i].Status = StatusQueued
			downloadQueue[i].ErrorMessage = ""
			downloadQueue[i].Progress = 0
			downloadQueue[i].Speed = 0
			downloadQueue[i].RetryAt, downloadQueue[i].Retries = 0, 0
		}
	}
	markQueueChangedLocked()
	downloadQueueLock.Unlock()
	return FlushDownloadQueue()
}

func GetDownloadProgress() ProgressInfo {
	downloadingLock.RLock()
	downloading := isDownloading
	downloadingLock.RUnlock()

	currentProgressLock.RLock()
	progress := currentProgress
	currentProgressLock.RUnlock()

	speedLock.RLock()
	speed := currentSpeed
	speedLock.RUnlock()

	rateLimitLock.RLock()
	untilMs := rateLimitUntilMs
	rateLimitLock.RUnlock()

	rateLimited := false
	rateLimitSecs := 0
	if untilMs > 0 {
		remainingMs := untilMs - getCurrentTimeMillis()
		if remainingMs > 0 {
			rateLimited = true
			rateLimitSecs = int((remainingMs + 999) / 1000)
		}
	}

	now := getCurrentTimeMillis()
	downloadQueueLock.RLock()
	cdUntilMs, cdMessage := queueWaitLocked(now)
	needsPerson := needsPersonLocked(now)
	downloadQueueLock.RUnlock()
	cooldownLock.RLock()
	cdEventID := cooldownEventID
	cooldownLock.RUnlock()

	cooldown := false
	cooldownSecs := 0
	if cdUntilMs > 0 {
		cooldown = true
		cooldownSecs = int((cdUntilMs - now + 999) / 1000)
	}

	return ProgressInfo{
		NeedsPerson:     needsPerson,
		PassWorked:      zarzSession.given.Load() > 0,
		IsDownloading:   downloading,
		MBDownloaded:    progress,
		SpeedMBps:       speed,
		RateLimited:     rateLimited,
		RateLimitSecs:   rateLimitSecs,
		Cooldown:        cooldown,
		CooldownSecs:    cooldownSecs,
		CooldownMessage: cdMessage,
		CooldownEventID: cdEventID,
	}
}

func SetRateLimitCooldown(seconds float64) {
	rateLimitLock.Lock()
	if seconds <= 0 {
		rateLimitUntilMs = 0
	} else {
		rateLimitUntilMs = getCurrentTimeMillis() + int64(seconds*1000)
	}
	rateLimitLock.Unlock()
}

func ClearRateLimitCooldown() {
	rateLimitLock.Lock()
	rateLimitUntilMs = 0
	rateLimitLock.Unlock()
}

type serviceCooldown struct {
	untilMs int64
	message string
}

// ServiceCooldownRemaining reports how long a source's recorded break has left.
func ServiceCooldownRemaining(service string) time.Duration {
	cooldownLock.RLock()
	defer cooldownLock.RUnlock()
	left := cooldownByService[strings.ToLower(service)].untilMs - getCurrentTimeMillis()
	return time.Duration(max(0, left)) * time.Millisecond
}

func serviceCooldownMessage(service string) string {
	cooldownLock.RLock()
	defer cooldownLock.RUnlock()
	return cooldownByService[strings.ToLower(service)].message
}

// SetServiceCooldown records a scheduled break for one source service.
// seconds <= 0 clears that service's entry.
func SetServiceCooldown(service string, seconds float64, message string) {
	service = strings.ToLower(service)
	cooldownLock.Lock()
	if seconds <= 0 {
		delete(cooldownByService, service)
	} else {
		cooldownByService[service] = serviceCooldown{
			untilMs: getCurrentTimeMillis() + int64(seconds*1000),
			message: message,
		}
		cooldownEventID++
	}
	cooldownLock.Unlock()
}

func ClearServiceCooldown(service string) {
	SetServiceCooldown(service, 0, "")
}

func SetDownloadSpeed(mbps float64) {
	speedLock.Lock()
	currentSpeed = mbps
	speedLock.Unlock()
}

func SetDownloadProgress(mbDownloaded float64) {
	currentProgressLock.Lock()
	currentProgress = mbDownloaded
	currentProgressLock.Unlock()
}

func SetDownloading(downloading bool) {
	downloadingLock.Lock()
	isDownloading = downloading
	downloadingLock.Unlock()

	if !downloading {

		SetDownloadProgress(0)
		SetDownloadSpeed(0)
		ClearRateLimitCooldown()
	}
}

type ProgressWriter struct {
	writer      io.Writer
	total       int64
	lastPrinted int64
	startTime   int64
	lastTime    int64
	lastBytes   int64
	itemID      string
	totalBytes  int64
}

func NewProgressWriter(writer io.Writer) *ProgressWriter {
	now := getCurrentTimeMillis()
	return &ProgressWriter{
		writer:      writer,
		total:       0,
		lastPrinted: 0,
		startTime:   now,
		lastTime:    now,
		lastBytes:   0,
		// Attribute progress to whichever queue item is being downloaded —
		// this is what drives the per-track progress bar.
		itemID: GetCurrentItemID(),
	}
}

// SetTotalBytes records the expected file size (from Content-Length) so the
// queue can show a percentage bar instead of a raw MB counter.
func (pw *ProgressWriter) SetTotalBytes(n int64) {
	if n > 0 {
		pw.totalBytes = n
	}
}

func getCurrentTimeMillis() int64 {
	return time.Now().UnixMilli()
}

func (pw *ProgressWriter) Write(p []byte) (int, error) {
	if err := CheckDownloadCancelled(); err != nil {
		return 0, err
	}

	n, err := pw.writer.Write(p)
	pw.total += int64(n)

	if pw.total-pw.lastPrinted >= 256*1024 {
		mbDownloaded := float64(pw.total) / (1024 * 1024)

		now := getCurrentTimeMillis()
		timeDiff := float64(now-pw.lastTime) / 1000.0
		bytesDiff := float64(pw.total - pw.lastBytes)

		var speedMBps float64
		if timeDiff > 0 {
			speedMBps = (bytesDiff / (1024 * 1024)) / timeDiff
			SetDownloadSpeed(speedMBps)
			Dbgf("\rDownloaded: %.2f MB (%.2f MB/s)", mbDownloaded, speedMBps)
		} else {
			Dbgf("\rDownloaded: %.2f MB", mbDownloaded)
		}

		SetDownloadProgress(mbDownloaded)

		if pw.itemID != "" {
			UpdateItemProgressEx(pw.itemID, mbDownloaded, speedMBps, float64(pw.totalBytes)/(1024*1024))
		}

		pw.lastPrinted = pw.total
		pw.lastTime = now
		pw.lastBytes = pw.total
	}

	return n, err
}

func (pw *ProgressWriter) GetTotal() int64 {
	return pw.total
}

func AddToQueue(id, trackName, artistName, albumName, spotifyID string) {
	downloadQueueLock.Lock()
	defer downloadQueueLock.Unlock()

	item := DownloadItem{
		ID:         id,
		TrackName:  trackName,
		ArtistName: artistName,
		AlbumName:  albumName,
		SpotifyID:  spotifyID,
		Status:     StatusQueued,
		Progress:   0,
		TotalSize:  0,
		Speed:      0,
		StartTime:  0,
		EndTime:    0,
	}

	downloadQueue = append(downloadQueue, item)
	markQueueChangedLocked()

	sessionStartLock.Lock()
	if sessionStartTime == 0 {
		sessionStartTime = time.Now().Unix()
	}
	sessionStartLock.Unlock()

	requestQueuePersist()
}

// AddToQueueEx enqueues a metadata-rich item for the backend queue runner.
// Returns the item's ID (assigned when empty).
func AddToQueueEx(item DownloadItem) string {
	// The same track queued or downloading already covers this request —
	// return its ID so callers can track it instead of double-queueing.
	if item.SpotifyID != "" {
		downloadQueueLock.Lock()
		for i := range downloadQueue {
			q := &downloadQueue[i]
			if q.SpotifyID == item.SpotifyID && (q.Status == StatusQueued || q.Status == StatusDownloading) {
				id := q.ID
				for _, person := range item.People {
					if !slices.Contains(q.People, person) {
						// A new slice: copies of this row may still be in use.
						q.People = append(slices.Clone(q.People), person)
						markQueueChangedLocked()
					}
				}
				downloadQueueLock.Unlock()
				requestQueuePersist()
				return id
			}
		}
		downloadQueueLock.Unlock()
	}
	if item.ID == "" {
		base := item.SpotifyID
		if base == "" {
			base = item.TrackName + "-" + item.ArtistName
		}
		item.ID = base + "-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	}
	item.Status = StatusQueued
	item.Progress = 0
	item.TotalSize = 0
	item.Speed = 0
	item.StartTime = 0
	item.EndTime = 0
	item.ErrorMessage = ""
	item.FilePath = ""
	item.RetryAt, item.Retries = 0, 0

	unparkItem(item.ID)
	downloadQueueLock.Lock()
	downloadQueue = append(downloadQueue, item)
	markQueueChangedLocked()
	downloadQueueLock.Unlock()

	sessionStartLock.Lock()
	if sessionStartTime == 0 {
		sessionStartTime = time.Now().Unix()
	}
	sessionStartLock.Unlock()

	requestQueuePersist()
	return item.ID
}

// ClaimNextQueued returns a copy of the oldest queued item that isn't waiting
// out a break (queue_park.go), without changing
// its status (the download flow flips it to downloading itself) and
// registers its download flow: ctx is cancelled if the row is removed, and
// end must be called once the flow has stopped. The registration happens
// under the queue lock, so a row removed before the claim is never
// returned and a row removed after it is cancelled and waited for.
func ClaimNextQueued() (item DownloadItem, ctx context.Context, end func(), ok bool) {
	nowMs := getCurrentTimeMillis()
	downloadQueueLock.RLock()
	defer downloadQueueLock.RUnlock()
	for i := range downloadQueue {
		if downloadQueue[i].Status != StatusQueued || isItemDownloadActive(downloadQueue[i].ID) || parkedUntil(downloadQueue[i].ID, nowMs) > 0 {
			continue
		}
		ctx, end = BeginItemDownload(downloadQueue[i].ID)
		return downloadQueue[i], ctx, end, true
	}
	return DownloadItem{}, nil, nil, false
}

// PeekQueued returns copies of the next n waiting items, without claiming them.
func PeekQueued(n int) []DownloadItem {
	nowMs := getCurrentTimeMillis()
	downloadQueueLock.RLock()
	defer downloadQueueLock.RUnlock()
	var next []DownloadItem
	for i := range downloadQueue {
		if len(next) == n {
			break
		}
		if downloadQueue[i].Status != StatusQueued || isItemDownloadActive(downloadQueue[i].ID) || parkedUntil(downloadQueue[i].ID, nowMs) > 0 {
			continue
		}
		next = append(next, downloadQueue[i])
	}
	return next
}

// QueueItemResult returns the file a finished item ended up as ("" if it has
// none) and who asked for it.
func QueueItemResult(id string) (path string, people []PersonID) {
	downloadQueueLock.RLock()
	defer downloadQueueLock.RUnlock()
	for i := range downloadQueue {
		if q := &downloadQueue[i]; q.ID == id && (q.Status == StatusCompleted || q.Status == StatusSkipped) {
			return q.FilePath, q.People
		}
	}
	return "", nil
}

// QueueItemExists reports whether a row with this id is in the queue.
func QueueItemExists(id string) bool {
	return GetQueueItemStatus(id) != ""
}

func StartDownloadItem(id string) {
	downloadQueueLock.Lock()
	defer downloadQueueLock.Unlock()

	for i := range downloadQueue {
		if downloadQueue[i].ID == id {
			downloadQueue[i].Status = StatusDownloading
			downloadQueue[i].StartTime = time.Now().Unix()
			downloadQueue[i].Progress = 0
			downloadQueue[i].Note = ""
			markQueueChangedLocked()
			break
		}
	}

	currentItemLock.Lock()
	currentItemID = id
	currentItemLock.Unlock()

	requestQueuePersist()
}

func UpdateItemProgressEx(id string, progress, speed, totalMB float64) {
	downloadQueueLock.Lock()
	defer downloadQueueLock.Unlock()

	for i := range downloadQueue {
		if downloadQueue[i].ID == id {
			downloadQueue[i].Progress = progress
			downloadQueue[i].Speed = speed
			downloadQueue[i].Note = ""
			if totalMB > 0 {
				downloadQueue[i].TotalSize = totalMB
			}
			break
		}
	}
}

// SetCurrentItemNote says what the current song is waiting for. The note goes
// once its file starts to arrive.
func SetCurrentItemNote(note string) {
	id := GetCurrentItemID()
	if id == "" {
		return
	}
	downloadQueueLock.Lock()
	defer downloadQueueLock.Unlock()
	for i := range downloadQueue {
		if downloadQueue[i].ID == id && downloadQueue[i].Status == StatusDownloading {
			downloadQueue[i].Note = note
			markQueueChangedLocked()
			break
		}
	}
}

func GetCurrentItemID() string {
	currentItemLock.RLock()
	defer currentItemLock.RUnlock()
	return currentItemID
}

func CompleteDownloadItem(id, filePath string, finalSize float64) {
	downloadQueueLock.Lock()
	for i := range downloadQueue {
		if downloadQueue[i].ID == id {
			downloadQueue[i].Status = StatusCompleted
			downloadQueue[i].EndTime = time.Now().Unix()
			downloadQueue[i].FilePath = filePath
			downloadQueue[i].Progress = finalSize
			downloadQueue[i].TotalSize = finalSize

			totalDownloadedLock.Lock()
			totalDownloaded += finalSize
			totalDownloadedLock.Unlock()
			markQueueChangedLocked()
			break
		}
	}
	downloadQueueLock.Unlock()
	requestQueuePersist()
}

func FailDownloadItem(id, errorMsg string) {
	downloadQueueLock.Lock()

	// A user cancel is not a failure either — show it as skipped/"Cancelled".
	lower := strings.ToLower(errorMsg)
	if strings.Contains(lower, "cancelled") || strings.Contains(lower, "canceled") {
		for i := range downloadQueue {
			if downloadQueue[i].ID == id {
				downloadQueue[i].Status = StatusSkipped
				downloadQueue[i].EndTime = time.Now().Unix()
				downloadQueue[i].ErrorMessage = "Cancelled"
				break
			}
		}
		markQueueChangedLocked()
		downloadQueueLock.Unlock()
		requestQueuePersist()
		return
	}

	// A community-server break is not a failure: park the item back in the
	// queue so it resumes when the break ends, instead of painting it red.
	if IsBreakMessage(lower) {
		downloadQueueLock.Unlock()
		ParkDownloadItem(id, breakWait(lower), errorMsg, errorMsg)
		return
	}

	unparkItem(id)
	for i := range downloadQueue {
		if downloadQueue[i].ID == id {
			markFailedLocked(&downloadQueue[i], errorMsg)
			break
		}
	}
	markQueueChangedLocked()
	downloadQueueLock.Unlock()
	requestQueuePersist()
}

func SkipDownloadItem(id, filePath string) {
	SkipDownloadItemWithNote(id, filePath, "")
}

// SetItemDelivery records which source delivered an item and, after an auto
// fallback, which badge source could not and why (AUD-006).
func SetItemDelivery(id, source, fallbackFrom, fallbackReason string) {
	downloadQueueLock.Lock()
	for i := range downloadQueue {
		if downloadQueue[i].ID == id {
			downloadQueue[i].Source = source
			downloadQueue[i].FallbackFrom = fallbackFrom
			downloadQueue[i].FallbackReason = fallbackReason
			break
		}
	}
	markQueueChangedLocked()
	downloadQueueLock.Unlock()
	requestQueuePersist()
}

// SkipDownloadItemWithNote marks an item skipped with an explanation shown in
// the queue (e.g. which album already carries the recording).
func SkipDownloadItemWithNote(id, filePath, note string) {
	downloadQueueLock.Lock()
	for i := range downloadQueue {
		if downloadQueue[i].ID == id {
			downloadQueue[i].Status = StatusSkipped
			downloadQueue[i].EndTime = time.Now().Unix()
			downloadQueue[i].FilePath = filePath
			downloadQueue[i].ErrorMessage = note
			break
		}
	}
	markQueueChangedLocked()
	downloadQueueLock.Unlock()
	requestQueuePersist()
}

func GetDownloadQueue() DownloadQueueInfo {

	ResetSessionIfComplete()

	downloadQueueLock.RLock()
	defer downloadQueueLock.RUnlock()

	downloadingLock.RLock()
	downloading := isDownloading
	downloadingLock.RUnlock()

	speedLock.RLock()
	speed := currentSpeed
	speedLock.RUnlock()

	totalDownloadedLock.RLock()
	total := totalDownloaded
	totalDownloadedLock.RUnlock()

	sessionStartLock.RLock()
	sessionStart := sessionStartTime
	sessionStartLock.RUnlock()

	var queued, completed, failed, skipped int
	for _, item := range downloadQueue {
		switch item.Status {
		case StatusQueued:
			queued++
		case StatusCompleted:
			completed++
		case StatusFailed:
			failed++
		case StatusSkipped:
			skipped++
		}
	}

	queueCopy := make([]DownloadItem, len(downloadQueue))
	copy(queueCopy, downloadQueue)

	nowMs := getCurrentTimeMillis()
	cdUntilMs, cdMessage := queueWaitLocked(nowMs)
	cd := false
	cdSecs := 0
	if cdUntilMs > 0 {
		cd = true
		cdSecs = int((cdUntilMs - nowMs + 999) / 1000)
	}

	return DownloadQueueInfo{
		IsDownloading:    downloading,
		Queue:            queueCopy,
		CurrentSpeed:     speed,
		TotalDownloaded:  total,
		SessionStartTime: sessionStart,
		QueuedCount:      queued,
		CompletedCount:   completed,
		FailedCount:      failed,
		SkippedCount:     skipped,
		Cooldown:         cd,
		CooldownSecs:     cdSecs,
		CooldownMessage:  cdMessage,
		NeedsCheck:       cdMessage == parkCheckMessage || cdMessage == parkPersonMessage,
		Limits:           GetServiceLimits(time.Now()),
		Paused:           IsQueuePaused(),
		PersistError:     QueuePersistError(),
	}
}

// GetDownloadQueueCounts returns just the badge numbers so background
// pollers don't marshal the whole queue every couple of seconds.
func GetDownloadQueueCounts() (queued int, downloading int) {
	downloadQueueLock.Lock()
	defer downloadQueueLock.Unlock()
	for _, item := range downloadQueue {
		switch item.Status {
		case StatusQueued:
			queued++
		case StatusDownloading:
			downloading++
		}
	}
	return
}

// ClearDownloadQueue drops finished rows (completed, failed, skipped). The
// returned error reports a failure to save the change.
func ClearDownloadQueue() error {
	downloadQueueLock.Lock()
	newQueue := make([]DownloadItem, 0)
	for _, item := range downloadQueue {
		if item.Status == StatusQueued || item.Status == StatusDownloading {
			newQueue = append(newQueue, item)
		}
	}
	downloadQueue = newQueue
	markQueueChangedLocked()
	downloadQueueLock.Unlock()
	return FlushDownloadQueue()
}

// ClearAllDownloads empties the queue and resets the session counters.
// Queued rows are dropped at once (nothing can start them any more); the
// running download is cancelled and its row removed once it has stopped;
// only then are the counters reset. Rows enqueued meanwhile are kept. The
// error reports a download that did not stop in time or a failed save.
func ClearAllDownloads() error {
	downloadQueueLock.RLock()
	present := make(map[string]bool, len(downloadQueue))
	for _, item := range downloadQueue {
		present[item.ID] = true
	}
	downloadQueueLock.RUnlock()

	removed, err := removeQueueRowsReporting(func(item DownloadItem) bool { return present[item.ID] })

	totalDownloadedLock.Lock()
	totalDownloaded = 0
	totalDownloadedLock.Unlock()

	sessionStartLock.Lock()
	sessionStartTime = 0
	sessionStartLock.Unlock()

	currentItemLock.Lock()
	if removed[currentItemID] {
		currentItemID = ""
	}
	currentItemLock.Unlock()

	SetDownloadProgress(0)
	SetDownloadSpeed(0)
	return err
}

func CancelAllQueuedItems() {
	downloadQueueLock.Lock()
	for i := range downloadQueue {
		if downloadQueue[i].Status == StatusQueued {
			downloadQueue[i].Status = StatusSkipped
			downloadQueue[i].EndTime = time.Now().Unix()
			downloadQueue[i].ErrorMessage = "Cancelled"
		}
	}
	markQueueChangedLocked()
	downloadQueueLock.Unlock()
	requestQueuePersist()
}

func CancelQueuedAndDownloadingItems() {
	downloadQueueLock.Lock()
	for i := range downloadQueue {
		if downloadQueue[i].Status == StatusQueued || downloadQueue[i].Status == StatusDownloading {
			downloadQueue[i].Status = StatusSkipped
			downloadQueue[i].EndTime = time.Now().Unix()
			downloadQueue[i].ErrorMessage = "Cancelled"
		}
	}
	markQueueChangedLocked()
	downloadQueueLock.Unlock()
	requestQueuePersist()

	currentItemLock.Lock()
	currentItemID = ""
	currentItemLock.Unlock()

	SetDownloadProgress(0)
	SetDownloadSpeed(0)
}

func ResetSessionIfComplete() {
	downloadQueueLock.RLock()
	hasActiveOrQueued := false
	for _, item := range downloadQueue {
		if item.Status == StatusQueued || item.Status == StatusDownloading {
			hasActiveOrQueued = true
			break
		}
	}
	downloadQueueLock.RUnlock()

	if !hasActiveOrQueued {
		sessionStartLock.Lock()
		sessionStartTime = 0
		sessionStartLock.Unlock()

		totalDownloadedLock.Lock()
		totalDownloaded = 0
		totalDownloadedLock.Unlock()
	}
}
