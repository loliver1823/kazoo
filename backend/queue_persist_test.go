package backend

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// isolateQueue points every queue read/write at a fresh temp directory and
// resets the in-memory queue. It never touches the real ~/.spindle: the home
// variables are redirected AND the queue path is pinned, and the cleanup
// drains pending background writes before either is restored.
func isolateQueue(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOME", home)
	dir := filepath.Join(home, ".spindle")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "queue.json")

	queueStatusMu.Lock()
	origDelay := queueRetryDelay
	queueStatusMu.Unlock()
	origPath, origWrite := queueFilePath, writeQueueFile
	queueFilePath = func() (string, error) { return path, nil }
	resetQueueState()
	t.Cleanup(func() {
		// Settle: whatever is pending becomes a no-op, so no write can
		// outlive this test's directory or redirected home.
		resetQueueState()
		atomicWriteHooks.afterTempSynced = nil
		queueFilePath, writeQueueFile = origPath, origWrite
		setQueueRetryDelay(origDelay)
	})
	return path
}

// setQueueRetryDelay changes the retry spacing under the lock the persister
// goroutine reads it under. It also forgets a retry an earlier test left armed:
// that one runs on the old delay, and no new one starts while it is pending.
func setQueueRetryDelay(d time.Duration) {
	queueStatusMu.Lock()
	queueRetryDelay = d
	queueRetryArmed = false
	queueStatusMu.Unlock()
}

func resetQueueState() {
	queueWriteMu.Lock()
	downloadQueueLock.Lock()
	downloadQueue = nil
	queueVersion = 0
	queueWrittenVersion = 0
	downloadQueueLock.Unlock()
	queueWriteMu.Unlock()
	queueStatusMu.Lock()
	queueWriteErr = nil
	queueLoadErr = nil
	queueStatusMu.Unlock()
	totalDownloadedLock.Lock()
	totalDownloaded = 0
	totalDownloadedLock.Unlock()
	sessionStartLock.Lock()
	sessionStartTime = 0
	sessionStartLock.Unlock()
	currentItemLock.Lock()
	currentItemID = ""
	currentItemLock.Unlock()
}

func readQueueJSON(t *testing.T, path string) []DownloadItem {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	var items []DownloadItem
	if err := json.Unmarshal(data, &items); err != nil {
		t.Fatalf("%s is not valid JSON: %v\n%s", path, err, data)
	}
	return items
}

func queueIDs(items []DownloadItem) []string {
	ids := make([]string, len(items))
	for i, it := range items {
		ids[i] = it.ID + ":" + string(it.Status)
	}
	return ids
}

func memoryQueue() []DownloadItem {
	downloadQueueLock.RLock()
	defer downloadQueueLock.RUnlock()
	out := make([]DownloadItem, len(downloadQueue))
	copy(out, downloadQueue)
	return out
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestWriteFileAtomicReplacesAndKeepsPreviousCopy(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	opts := AtomicWriteOptions{BackupPath: path + ".bak"}
	if err := WriteFileAtomic(path, []byte("one"), 0o644, opts); err != nil {
		t.Fatal(err)
	}
	if err := WriteFileAtomic(path, []byte("two"), 0o644, opts); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(path); string(got) != "two" {
		t.Fatalf("primary = %q, want two", got)
	}
	if got, _ := os.ReadFile(path + ".bak"); string(got) != "one" {
		t.Fatalf("backup = %q, want the replaced copy", got)
	}
	if m, _ := filepath.Glob(filepath.Join(dir, ".state.json.tmp-*")); len(m) != 0 {
		t.Fatalf("temporary files left behind: %v", m)
	}
}

// An interruption after the new bytes are written but before they replace
// the file must leave the previous file intact and no temp litter.
func TestWriteFileAtomicInterruptedKeepsOriginal(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	if err := WriteFileAtomic(path, []byte("original"), 0o644, AtomicWriteOptions{}); err != nil {
		t.Fatal(err)
	}
	crash := errors.New("simulated failure before rename")
	atomicWriteHooks.afterTempSynced = func(string) error { return crash }
	t.Cleanup(func() { atomicWriteHooks.afterTempSynced = nil })

	err := WriteFileAtomic(path, []byte("replacement that never lands"), 0o644, AtomicWriteOptions{BackupPath: path + ".bak"})
	if !errors.Is(err, crash) {
		t.Fatalf("err = %v, want the interruption reported", err)
	}
	if got, _ := os.ReadFile(path); string(got) != "original" {
		t.Fatalf("primary = %q, want untouched original", got)
	}
	if _, err := os.Stat(path + ".bak"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("backup rotated although the write never committed (stat err %v)", err)
	}
	if m, _ := filepath.Glob(filepath.Join(dir, ".state.json.tmp-*")); len(m) != 0 {
		t.Fatalf("temporary files left behind: %v", m)
	}
}

// The original defect: a snapshot taken before the writer lock could be
// written after a newer one. Here the first write is held inside the
// writer while the queue changes and a second save is requested; the file
// must end up with the newest state, and no write may ever carry an older
// state than the write before it.
func TestQueueWriteCannotBeOvertakenByOlderSnapshot(t *testing.T) {
	path := isolateQueue(t)

	var mu sync.Mutex
	var written [][]string
	firstEntered := make(chan struct{})
	releaseFirst := make(chan struct{})
	var once sync.Once
	writeQueueFile = func(p string, data []byte) error {
		blocking := false
		once.Do(func() { blocking = true })
		if blocking {
			close(firstEntered)
			<-releaseFirst
		}
		var items []DownloadItem
		if err := json.Unmarshal(data, &items); err != nil {
			return err
		}
		mu.Lock()
		written = append(written, queueIDs(items))
		mu.Unlock()
		return WriteFileAtomic(p, data, 0o644, AtomicWriteOptions{BackupPath: p + ".bak"})
	}

	AddToQueueEx(DownloadItem{ID: "a", TrackName: "A"})
	firstDone := make(chan error, 1)
	go func() { firstDone <- FlushDownloadQueue() }()
	<-firstEntered // the first writer holds an {a} snapshot

	AddToQueueEx(DownloadItem{ID: "b", TrackName: "B"})
	FailDownloadItem("a", "Download failed: boom")
	secondDone := make(chan error, 1)
	go func() { secondDone <- FlushDownloadQueue() }()

	close(releaseFirst)
	if err := <-firstDone; err != nil {
		t.Fatal(err)
	}
	if err := <-secondDone; err != nil {
		t.Fatal(err)
	}
	if err := FlushDownloadQueue(); err != nil {
		t.Fatal(err)
	}

	want := queueIDs(memoryQueue())
	if got := queueIDs(readQueueJSON(t, path)); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("queue.json = %v, want newest state %v", got, want)
	}
	mu.Lock()
	defer mu.Unlock()
	for i := 1; i < len(written); i++ {
		if len(written[i]) < len(written[i-1]) {
			t.Fatalf("write %d carried an older state %v after %v", i, written[i], written[i-1])
		}
	}
}

// Many concurrent mutations, background saves and explicit flushes, with a
// writer that stalls for random lengths of time. Items are only ever added
// or re-statused here, so a regression to an older state shows up as a
// shorter queue in a later write.
func TestQueuePersistenceUnderAdversarialScheduling(t *testing.T) {
	path := isolateQueue(t)

	var mu sync.Mutex
	lastLen := -1
	var regressions []string
	writeQueueFile = func(p string, data []byte) error {
		time.Sleep(time.Duration(rand.Intn(3)) * time.Millisecond)
		var items []DownloadItem
		if err := json.Unmarshal(data, &items); err != nil {
			return err
		}
		mu.Lock()
		if len(items) < lastLen {
			regressions = append(regressions, fmt.Sprintf("%d after %d", len(items), lastLen))
		}
		lastLen = len(items)
		mu.Unlock()
		return WriteFileAtomic(p, data, 0o644, AtomicWriteOptions{BackupPath: p + ".bak"})
	}

	var wg sync.WaitGroup
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < 25; i++ {
				id := fmt.Sprintf("w%d-%d", w, i)
				AddToQueueEx(DownloadItem{ID: id, TrackName: id})
				switch i % 4 {
				case 0:
					StartDownloadItem(id)
				case 1:
					CompleteDownloadItem(id, "", 1)
				case 2:
					SkipDownloadItemWithNote(id, "", "note")
				}
				if i%5 == 0 {
					if err := FlushDownloadQueue(); err != nil {
						t.Error(err)
					}
				}
			}
		}(w)
	}
	wg.Wait()
	if err := FlushDownloadQueue(); err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(regressions) > 0 {
		t.Fatalf("queue.json regressed to older states: %v", regressions)
	}
	want := queueIDs(memoryQueue())
	got := queueIDs(readQueueJSON(t, path))
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("final queue.json differs from memory:\n got %v\nwant %v", got, want)
	}
	if len(got) != 200 {
		t.Fatalf("queue.json has %d items, want 200", len(got))
	}
	if left := tempLeftovers(t, filepath.Dir(path)); len(left) != 0 {
		t.Fatalf("temporary files left behind: %v", left)
	}
}

// A failed save must be returned to the caller, reported in the queue info
// the UI polls, leave the last good file untouched, and clear once a save
// succeeds again.
func TestQueueDiskFailureIsReportedNotHidden(t *testing.T) {
	path := isolateQueue(t)
	AddToQueueEx(DownloadItem{ID: "keep", TrackName: "Keep"})
	AddToQueueEx(DownloadItem{ID: "drop", TrackName: "Drop"})
	if err := FlushDownloadQueue(); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(path)

	diskFull := errors.New("no space left on device")
	writeQueueFile = func(string, []byte) error { return diskFull }

	err := RemoveDownloadItems([]string{"drop"})
	if !errors.Is(err, diskFull) {
		t.Fatalf("RemoveDownloadItems err = %v, want the disk error", err)
	}
	if pe := GetDownloadQueue().PersistError; !strings.Contains(pe, diskFull.Error()) {
		t.Fatalf("PersistError = %q, want it to report the failure", pe)
	}
	if after, _ := os.ReadFile(path); string(after) != string(before) {
		t.Fatalf("failed save modified queue.json:\n%s", after)
	}
	for _, op := range []struct {
		name string
		fn   func() error
	}{
		{"RequeueDownloadItems", func() error { return RequeueDownloadItems([]string{"keep"}) }},
		{"ClearDownloadQueue", ClearDownloadQueue},
	} {
		if err := op.fn(); !errors.Is(err, diskFull) {
			t.Fatalf("%s err = %v, want the disk error", op.name, err)
		}
	}

	writeQueueFile = func(p string, data []byte) error {
		return WriteFileAtomic(p, data, 0o644, AtomicWriteOptions{BackupPath: p + ".bak"})
	}
	if err := FlushDownloadQueue(); err != nil {
		t.Fatal(err)
	}
	if pe := GetDownloadQueue().PersistError; pe != "" {
		t.Fatalf("PersistError = %q after a good save", pe)
	}
	if got := queueIDs(readQueueJSON(t, path)); strings.Join(got, ",") != "keep:queued" {
		t.Fatalf("queue.json = %v, want [keep:queued]", got)
	}
}

// Background saves (runner status changes) have no caller to return to:
// their failure must still surface, and be retried without another change.
func TestQueueBackgroundFailureSurfacesAndRetries(t *testing.T) {
	path := isolateQueue(t)
	setQueueRetryDelay(20 * time.Millisecond)

	var mu sync.Mutex
	failing := true
	writeQueueFile = func(p string, data []byte) error {
		mu.Lock()
		f := failing
		mu.Unlock()
		if f {
			return errors.New("device not ready")
		}
		return WriteFileAtomic(p, data, 0o644, AtomicWriteOptions{BackupPath: p + ".bak"})
	}

	AddToQueueEx(DownloadItem{ID: "bg", TrackName: "Background"})
	waitFor(t, "the background failure to be reported", func() bool {
		return strings.Contains(GetDownloadQueue().PersistError, "device not ready")
	})

	mu.Lock()
	failing = false
	mu.Unlock()
	waitFor(t, "the retry to save the queue", func() bool {
		if GetDownloadQueue().PersistError != "" {
			return false
		}
		data, err := os.ReadFile(path)
		return err == nil && strings.Contains(string(data), `"id":"bg"`)
	})
}

func writeRaw(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// A truncated queue.json (torn write by an older build, disk damage) must
// not cost the queue when the previous copy is intact, and must not be
// overwritten: it is kept aside for inspection.
func TestLoadDownloadQueueRecoversFromTruncation(t *testing.T) {
	path := isolateQueue(t)
	writeRaw(t, path, `[{"id":"new","track_name":"New","status":"queu`)
	writeRaw(t, path+".bak", `[{"id":"old","track_name":"Old","status":"downloading","progress":4.5,"speed":2}]`)

	if err := LoadDownloadQueue(); err != nil {
		t.Fatalf("LoadDownloadQueue: %v", err)
	}
	q := memoryQueue()
	if len(q) != 1 || q[0].ID != "old" || q[0].Status != StatusQueued || q[0].Progress != 0 || q[0].Speed != 0 {
		t.Fatalf("restored queue = %+v, want the backup with the in-flight item re-queued", q)
	}
	if got := queueIDs(readQueueJSON(t, path)); strings.Join(got, ",") != "old:queued" {
		t.Fatalf("primary not rebuilt from the recovered copy: %v", got)
	}
	aside, _ := filepath.Glob(path + ".corrupt-*")
	if len(aside) != 1 {
		t.Fatalf("damaged queue.json not kept aside: %v", aside)
	}
	if data, _ := os.ReadFile(aside[0]); !strings.Contains(string(data), `"id":"new"`) {
		t.Fatalf("kept-aside file does not hold the damaged bytes: %s", data)
	}
}

func TestLoadDownloadQueueUnrecoverableIsReported(t *testing.T) {
	path := isolateQueue(t)
	writeRaw(t, path, `{not json`)

	err := LoadDownloadQueue()
	if err == nil {
		t.Fatal("LoadDownloadQueue reported success for an unreadable queue with no backup")
	}
	if pe := GetDownloadQueue().PersistError; !strings.Contains(pe, "unreadable") {
		t.Fatalf("PersistError = %q, want the load failure surfaced", pe)
	}
	if len(memoryQueue()) != 0 {
		t.Fatal("expected an empty queue")
	}

	// The next save must not destroy the damaged file.
	AddToQueueEx(DownloadItem{ID: "fresh", TrackName: "Fresh"})
	if err := FlushDownloadQueue(); err != nil {
		t.Fatal(err)
	}
	aside, _ := filepath.Glob(path + ".corrupt-*")
	if len(aside) != 1 {
		t.Fatalf("damaged queue.json not kept aside: %v", aside)
	}
	if data, _ := os.ReadFile(aside[0]); string(data) != `{not json` {
		t.Fatalf("damaged file was altered: %q", data)
	}
}

// A write interrupted between its two renames leaves no primary but a
// complete backup; a write interrupted before its rename leaves a stray
// temp file. Startup must restore the backup and ignore (and remove) temps.
func TestLoadDownloadQueueAfterInterruptedWrite(t *testing.T) {
	path := isolateQueue(t)
	dir := filepath.Dir(path)
	writeRaw(t, path+".bak", `[{"id":"survivor","track_name":"S","status":"completed","file_path":"x.flac"}]`)
	writeRaw(t, filepath.Join(dir, ".queue.json.tmp-123"), `[{"id":"half`)

	if err := LoadDownloadQueue(); err != nil {
		t.Fatal(err)
	}
	if got := queueIDs(memoryQueue()); strings.Join(got, ",") != "survivor:completed" {
		t.Fatalf("restored %v, want the backup", got)
	}
	if left := tempLeftovers(t, dir); len(left) != 0 {
		t.Fatalf("stale temp files kept: %v", left)
	}
	if got := queueIDs(readQueueJSON(t, path)); strings.Join(got, ",") != "survivor:completed" {
		t.Fatalf("primary not rebuilt: %v", got)
	}
}

// queue.json written before playlist context existed (a bare array, no new
// fields) must keep loading; in-flight rows resume as queued.
func TestLoadDownloadQueueLegacyFormat(t *testing.T) {
	path := isolateQueue(t)
	writeRaw(t, path, `[
 {"id":"1","track_name":"T1","artist_name":"A","album_name":"Al","spotify_id":"sp1","status":"downloading","progress":3.2,"total_size":30,"speed":1.5,"start_time":1,"end_time":0,"error_message":"","file_path":"","apply_folder":true,"service":"tidal"},
 {"id":"2","track_name":"T2","artist_name":"A","album_name":"Al","spotify_id":"sp2","status":"completed","progress":30,"total_size":30,"speed":0,"start_time":1,"end_time":2,"error_message":"","file_path":"C:/m/T2.flac"}
]`)
	if err := LoadDownloadQueue(); err != nil {
		t.Fatal(err)
	}
	q := memoryQueue()
	if len(q) != 2 {
		t.Fatalf("loaded %d items, want 2", len(q))
	}
	if q[0].Status != StatusQueued || q[0].Progress != 0 || !q[0].ApplyFolder || q[0].Service != "tidal" {
		t.Fatalf("in-flight legacy item not restored as queued: %+v", q[0])
	}
	if q[1].Status != StatusCompleted || q[1].FilePath != "C:/m/T2.flac" {
		t.Fatalf("completed legacy item changed: %+v", q[1])
	}
	if pe := GetDownloadQueue().PersistError; pe != "" {
		t.Fatalf("PersistError = %q for a healthy load", pe)
	}
}
