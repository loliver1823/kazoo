package backend

import (
	"context"
	"errors"
	"net/http"
	"os/exec"
	"sync"
	"time"
)

// --- Download cancellation ---------------------------------------------------
//
// Every queue item whose download flow is running is registered here with
// its own context. The contract for removing a row (RemoveDownloadItems,
// ClearAllDownloads):
//
//  1. Cancel the item's context. Network transfers (requests carry the
//     context), FFmpeg (DownloadCommand) and the waits between stages stop.
//  2. Wait until the flow has terminated: it has discarded its partial or
//     finished-but-uncommitted output and called its end func.
//  3. Only then remove the row.
//
// A flow publishes its result only through CommitItemDownload, which fails
// once the item is cancelled — so a download can never complete for a row
// that is gone. Once committed, cancellation no longer applies: the file is
// the library's and the row reports it.
//
// Downloads execute one at a time (the queue runner), so deep I/O code that
// has no item handle — ProgressWriter, the community-endpoint waits, the
// download HTTP requests and FFmpeg — uses ActiveDownloadContext, the
// context of the item currently executing.

var ErrDownloadCancelled = errors.New("download cancelled")

// ErrDownloadStillStopping reports that a cancelled download did not
// confirm termination in time; its row is kept and shows as cancelled.
var ErrDownloadStillStopping = errors.New("download is still stopping")

// downloadStopTimeout bounds how long a removal waits for a cancelled
// download to terminate.
var downloadStopTimeout = 20 * time.Second

type activeDownload struct {
	id        string
	ctx       context.Context
	cancel    context.CancelFunc
	done      chan struct{}
	refs      int
	cancelled bool
	committed bool
}

var downloadRegistry = struct {
	sync.Mutex
	items   map[string]*activeDownload
	current *activeDownload
}{items: map[string]*activeDownload{}}

// BeginItemDownload registers itemID's download flow and returns its
// context and an end func to call once the flow has fully stopped (I/O
// ended, partial files removed). A nested call for an id that is already
// registered (the queue runner, then DownloadTrack) shares that entry; the
// flow ends when the outermost end runs.
func BeginItemDownload(itemID string) (context.Context, func()) {
	downloadRegistry.Lock()
	defer downloadRegistry.Unlock()
	return beginItemDownloadLocked(itemID)
}

func beginItemDownloadLocked(itemID string) (context.Context, func()) {
	e := downloadRegistry.items[itemID]
	if e == nil {
		ctx, cancel := context.WithCancel(context.Background())
		e = &activeDownload{id: itemID, ctx: ctx, cancel: cancel, done: make(chan struct{})}
		downloadRegistry.items[itemID] = e
		downloadRegistry.current = e
	}
	e.refs++
	var once sync.Once
	return e.ctx, func() { once.Do(func() { endItemDownload(e) }) }
}

func endItemDownload(e *activeDownload) {
	downloadRegistry.Lock()
	defer downloadRegistry.Unlock()
	e.refs--
	if e.refs > 0 {
		return
	}
	e.cancel() // release the context's resources
	delete(downloadRegistry.items, e.id)
	if downloadRegistry.current == e {
		downloadRegistry.current = nil
		for _, other := range downloadRegistry.items {
			downloadRegistry.current = other
			break
		}
	}
	close(e.done)
}

// isItemDownloadActive reports whether itemID's flow is registered.
func isItemDownloadActive(itemID string) bool {
	downloadRegistry.Lock()
	defer downloadRegistry.Unlock()
	return downloadRegistry.items[itemID] != nil
}

// cancelItemDownload cancels itemID's flow unless it has already committed,
// and returns the channel closed when the flow ends (nil when not active).
func cancelItemDownload(itemID string) <-chan struct{} {
	downloadRegistry.Lock()
	defer downloadRegistry.Unlock()
	e := downloadRegistry.items[itemID]
	if e == nil {
		return nil
	}
	if !e.committed {
		e.cancelled = true
		e.cancel()
	}
	return e.done
}

// CommitItemDownload is the point of no return for a download's result: it
// returns false when the item was cancelled first, and the caller must then
// discard its output instead of reporting it.
func CommitItemDownload(itemID string) bool {
	downloadRegistry.Lock()
	defer downloadRegistry.Unlock()
	e := downloadRegistry.items[itemID]
	if e == nil {
		return true // not a registered flow; nothing can cancel it
	}
	if e.cancelled || e.ctx.Err() != nil {
		return false
	}
	e.committed = true
	return true
}

// waitDownloadsStopped waits for each channel up to downloadStopTimeout in
// total and returns the ids whose flows were still running.
func waitDownloadsStopped(waits map[string]<-chan struct{}) []string {
	deadline := time.NewTimer(downloadStopTimeout)
	defer deadline.Stop()
wait:
	for _, done := range waits {
		select {
		case <-done:
		case <-deadline.C:
			break wait
		}
	}
	var running []string
	for id, done := range waits {
		select {
		case <-done:
		default:
			running = append(running, id)
		}
	}
	return running
}

// ActiveDownloadContext is the context of the download currently executing
// (Background when none is).
func ActiveDownloadContext() context.Context {
	downloadRegistry.Lock()
	defer downloadRegistry.Unlock()
	if downloadRegistry.current == nil {
		return context.Background()
	}
	return downloadRegistry.current.ctx
}

// ForceStopActiveDownloads cancels every running download and marks queued
// and downloading rows as cancelled (the rows stay; nothing is removed).
func ForceStopActiveDownloads() {
	downloadRegistry.Lock()
	for _, e := range downloadRegistry.items {
		if !e.committed {
			e.cancelled = true
			e.cancel()
		}
	}
	downloadRegistry.Unlock()

	CancelQueuedAndDownloadingItems()
	SetDownloading(false)
}

func CheckDownloadCancelled() error {
	if ActiveDownloadContext().Err() != nil {
		return ErrDownloadCancelled
	}
	return nil
}

func SleepWithDownloadContext(delay time.Duration) error {
	if delay <= 0 {
		return CheckDownloadCancelled()
	}

	ctx := ActiveDownloadContext()
	timer := time.NewTimer(delay)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return ErrDownloadCancelled
	case <-timer.C:
		return nil
	}
}

// DownloadCommand builds an external command (FFmpeg transcode/remux) for
// the executing download; it is killed when that download is cancelled.
func DownloadCommand(name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ActiveDownloadContext(), name, args...)
	// After a kill, do not hang on output pipes a child may still hold.
	cmd.WaitDelay = 2 * time.Second
	return cmd
}

// newDownloadRequest builds the GET for a download transfer, bound to the
// executing download: cancelling it aborts the connection at once, even one
// that has stalled before sending any bytes.
func newDownloadRequest(rawURL string) (*http.Request, error) {
	req, err := NewRequestWithDefaultHeaders(http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	return req.WithContext(ActiveDownloadContext()), nil
}

func IsDownloadCancelledError(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, ErrDownloadCancelled) || errors.Is(err, context.Canceled)
}
