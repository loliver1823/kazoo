package backend

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// claimItem enqueues and claims one item the way the queue runner does.
func claimItem(t *testing.T, id string) (DownloadItem, func() bool, func()) {
	t.Helper()
	AddToQueueEx(DownloadItem{ID: id, TrackName: id})
	item, ctx, end, ok := ClaimNextQueued()
	if !ok || item.ID != id {
		t.Fatalf("claim = %q, %v; want %q", item.ID, ok, id)
	}
	return item, func() bool { return ctx.Err() != nil }, end
}

// Removing an active row cancels the download, waits for it to stop, and
// only then removes the row.
func TestRemoveActiveWaitsForTermination(t *testing.T) {
	isolateQueue(t)
	_, cancelled, end := claimItem(t, "active")
	AddToQueueEx(DownloadItem{ID: "other", TrackName: "other"})

	var flowEnded atomic.Bool
	go func() {
		pollUntil(cancelled)
		time.Sleep(50 * time.Millisecond) // cleanup takes a moment
		flowEnded.Store(true)
		end()
	}()

	if err := RemoveDownloadItems([]string{"active"}); err != nil {
		t.Fatalf("RemoveDownloadItems: %v", err)
	}
	if !flowEnded.Load() {
		t.Fatal("RemoveDownloadItems returned before the download stopped")
	}
	if QueueItemExists("active") {
		t.Fatal("row still present after its download stopped")
	}
	if !QueueItemExists("other") {
		t.Fatal("an unrelated row was removed")
	}
}

// A row removed before the runner claims it must never be handed out.
func TestRemovedRowIsNeverClaimed(t *testing.T) {
	isolateQueue(t)
	AddToQueueEx(DownloadItem{ID: "gone", TrackName: "gone"})
	if err := RemoveDownloadItems([]string{"gone"}); err != nil {
		t.Fatal(err)
	}
	if item, _, _, ok := ClaimNextQueued(); ok {
		t.Fatalf("claimed removed row %q", item.ID)
	}
}

// Once cancelled, a flow cannot publish its result; once committed, the
// result stands and removal just waits for the flow to finish.
func TestCommitPointOrdersCancellation(t *testing.T) {
	isolateQueue(t)

	_, cancelledA, endA := claimItem(t, "cancel-first")
	removedA := make(chan error, 1)
	go func() { removedA <- RemoveDownloadItems([]string{"cancel-first"}) }()
	waitFor(t, "the removal to cancel the item", cancelledA)
	if CommitItemDownload("cancel-first") {
		t.Fatal("a cancelled download committed its result")
	}
	endA()
	if err := <-removedA; err != nil {
		t.Fatal(err)
	}

	_, cancelled, endB := claimItem(t, "commit-first")
	if !CommitItemDownload("commit-first") {
		t.Fatal("commit refused although nothing cancelled the item")
	}
	CompleteDownloadItem("commit-first", "x.flac", 1)
	var cancelledBeforeEnd atomic.Bool
	go func() {
		time.Sleep(30 * time.Millisecond) // the removal is waiting by now
		cancelledBeforeEnd.Store(cancelled())
		endB()
	}()
	if err := RemoveDownloadItems([]string{"commit-first"}); err != nil {
		t.Fatal(err)
	}
	if cancelledBeforeEnd.Load() {
		t.Fatal("a committed download was cancelled")
	}
	if QueueItemExists("commit-first") {
		t.Fatal("row kept after its committed download finished")
	}
}

// A download that does not confirm termination in time keeps its row and
// the removal says so rather than pretending success.
func TestRemoveReportsDownloadThatWillNotStop(t *testing.T) {
	isolateQueue(t)
	orig := downloadStopTimeout
	downloadStopTimeout = 50 * time.Millisecond
	t.Cleanup(func() { downloadStopTimeout = orig })

	_, cancelled, end := claimItem(t, "stuck")
	err := RemoveDownloadItems([]string{"stuck"})
	if !errors.Is(err, ErrDownloadStillStopping) {
		t.Fatalf("err = %v, want ErrDownloadStillStopping", err)
	}
	if !cancelled() {
		t.Fatal("the stuck download was not cancelled")
	}
	if !QueueItemExists("stuck") {
		t.Fatal("row removed although its download had not stopped")
	}

	end()
	if err := RemoveDownloadItems([]string{"stuck"}); err != nil {
		t.Fatalf("second removal: %v", err)
	}
	if QueueItemExists("stuck") {
		t.Fatal("row kept after the download stopped")
	}
}

// Clear All stops queued and active work first, and resets the counters
// only after the active download has stopped.
func TestClearAllStopsWorkBeforeResettingCounters(t *testing.T) {
	isolateQueue(t)
	_, cancelled, end := claimItem(t, "running")
	for _, id := range []string{"q1", "q2"} {
		AddToQueueEx(DownloadItem{ID: id, TrackName: id})
	}
	AddToQueueEx(DownloadItem{ID: "done", TrackName: "done"})
	CompleteDownloadItem("done", "done.flac", 3)

	var countersAtStop atomic.Value
	var claimedDuringWait atomic.Bool
	go func() {
		pollUntil(cancelled)
		if _, _, _, ok := ClaimNextQueued(); ok {
			claimedDuringWait.Store(true)
		}
		totalDownloadedLock.RLock()
		countersAtStop.Store(totalDownloaded)
		totalDownloadedLock.RUnlock()
		end()
	}()

	if err := ClearAllDownloads(); err != nil {
		t.Fatal(err)
	}
	if claimedDuringWait.Load() {
		t.Fatal("queued work was still claimable while Clear All waited")
	}
	if v, _ := countersAtStop.Load().(float64); v != 3 {
		t.Fatalf("counters were reset before the active download stopped (total %v at stop)", v)
	}
	info := GetDownloadQueue()
	if len(info.Queue) != 0 || info.TotalDownloaded != 0 || info.SessionStartTime != 0 {
		t.Fatalf("after Clear All: %d rows, total %v, session %v", len(info.Queue), info.TotalDownloaded, info.SessionStartTime)
	}
}

// Network stage: a transfer that has stalled before sending any bytes, and
// one that stalls mid-body, both abort at once when the item is removed,
// and leave no partial file.
func TestRemoveAbortsStalledTransfer(t *testing.T) {
	for _, mode := range []string{"before-headers", "mid-body"} {
		t.Run(mode, func(t *testing.T) {
			isolateQueue(t)
			aborted := make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if mode == "mid-body" {
					w.Header().Set("Content-Length", "10000000")
					w.WriteHeader(http.StatusOK)
					w.Write(make([]byte, 300*1024))
					w.(http.Flusher).Flush()
				}
				<-r.Context().Done()
				close(aborted)
			}))
			t.Cleanup(srv.Close)

			_, _, end := claimItem(t, "net")
			out := filepath.Join(t.TempDir(), "track.flac")
			result := make(chan error, 1)
			go func() {
				err := NewTidalDownloader("").DownloadFile(srv.URL, out, "LOSSLESS")
				end()
				result <- err
			}()
			if mode == "mid-body" {
				waitFor(t, "the partial file", func() bool {
					fi, err := os.Stat(out)
					return err == nil && fi.Size() > 0
				})
			} else {
				time.Sleep(100 * time.Millisecond)
			}

			start := time.Now()
			if err := RemoveDownloadItems([]string{"net"}); err != nil {
				t.Fatalf("RemoveDownloadItems: %v", err)
			}
			if d := time.Since(start); d > 3*time.Second {
				t.Fatalf("removal took %v; the stalled transfer was not aborted", d)
			}
			if err := <-result; !IsDownloadCancelledError(err) {
				t.Fatalf("transfer error = %v, want a cancellation", err)
			}
			select {
			case <-aborted:
			case <-time.After(3 * time.Second):
				t.Fatal("the server never saw the connection close")
			}
			if _, err := os.Stat(out); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("partial file left behind (stat err %v)", err)
			}
		})
	}
}

// Transcode stage: FFmpeg started through DownloadCommand is killed when its
// item is removed instead of running on after the row is gone.
func TestRemoveKillsTranscode(t *testing.T) {
	isolateQueue(t)
	_, _, end := claimItem(t, "transcode")

	marker := filepath.Join(t.TempDir(), "started")
	cmd := DownloadCommand(os.Args[0], "-test.run=^TestHelperLongProcess$")
	cmd.Env = append(os.Environ(), "KAZOO_HELPER_LONG_PROCESS="+marker)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan error, 1)
	go func() {
		err := cmd.Wait()
		end()
		exited <- err
	}()
	waitFor(t, "the transcode to be running", func() bool {
		_, err := os.Stat(marker)
		return err == nil
	})

	start := time.Now()
	if err := RemoveDownloadItems([]string{"transcode"}); err != nil {
		t.Fatalf("RemoveDownloadItems: %v", err)
	}
	if err := <-exited; err == nil {
		t.Fatal("the transcode exited cleanly; it should have been killed")
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("transcode ran on for %v after removal", d)
	}
}

// TestHelperLongProcess stands in for a long FFmpeg run when re-executed
// by TestRemoveKillsTranscode; on its own it does nothing.
func TestHelperLongProcess(t *testing.T) {
	marker := os.Getenv("KAZOO_HELPER_LONG_PROCESS")
	if marker == "" {
		return
	}
	_ = os.WriteFile(marker, nil, 0o644)
	time.Sleep(60 * time.Second)
}

// pollUntil waits (bounded) for cond from a helper goroutine, where
// t.Fatal is not allowed; the test itself asserts the outcome.
func pollUntil(cond func() bool) {
	deadline := time.Now().Add(5 * time.Second)
	for !cond() && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
}

// ForceStop cancels the running download and marks rows cancelled but
// removes nothing.
func TestForceStopCancelsWithoutRemoving(t *testing.T) {
	isolateQueue(t)
	_, cancelled, end := claimItem(t, "a")
	AddToQueueEx(DownloadItem{ID: "b", TrackName: "b"})
	StartDownloadItem("a")
	ForceStopActiveDownloads()
	end()
	if !cancelled() {
		t.Fatal("running download not cancelled")
	}
	for _, it := range GetDownloadQueue().Queue {
		if it.Status != StatusSkipped || !strings.EqualFold(it.ErrorMessage, "Cancelled") {
			t.Fatalf("row %s = %s/%q, want skipped/Cancelled", it.ID, it.Status, it.ErrorMessage)
		}
	}
}
