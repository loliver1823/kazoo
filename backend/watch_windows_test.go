//go:build windows

package backend

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/fsnotify/fsnotify"
	"golang.org/x/sys/windows"
)

func startRecursiveWatch(t *testing.T, root string) *recursiveWatcher {
	t.Helper()
	w := newRecursiveWatcher()
	t.Cleanup(func() { w.Close() }) // runs before t.TempDir's removal
	if err := w.Add(root); err != nil {
		t.Fatalf("watch %s: %v", root, err)
	}
	return w
}

// collectEvents gathers events until none arrive for quiet. Directory
// Write events (a folder's timestamp changing because its entries did) are
// dropped: the handler ignores them anyway.
func collectEvents(t *testing.T, w *recursiveWatcher, quiet time.Duration) []string {
	t.Helper()
	var out []string
	for {
		select {
		case ev := <-w.eventStream():
			if ev.Op == fsnotify.Write {
				continue
			}
			out = append(out, ev.Op.String()+" "+ev.Name)
		case err := <-w.errorStream():
			t.Fatalf("watch error: %v", err)
		case <-time.After(quiet):
			return out
		}
	}
}

func expectEvents(t *testing.T, label string, got []string, want ...string) {
	t.Helper()
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("%s:\ngot\n  %s\nwant\n  %s", label, strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}

// What one recursive ReadDirectoryChangesW watch reports, as measured on
// NTFS. A folder rename or move reports only the folder (old name as
// Rename, new name as Create), never what is inside it; a move between
// folders is Remove + Create; moving in or out reports only the top
// folder. No entry says whether the name is a file or a folder.
func TestRecursiveWatchEventShapes(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "Music")
	for _, p := range []string{
		filepath.Join(root, "Artist", "Album", "01.flac"),
		filepath.Join(root, "Artist", "Album", "CD2", "02.flac"),
		filepath.Join(root, "Other", "x.txt"),
		filepath.Join(base, "Incoming", "Sub", "03.flac"),
	} {
		writeFakeTrack(t, p)
	}
	w := startRecursiveWatch(t, root)
	j := func(parts ...string) string { return filepath.Join(append([]string{root}, parts...)...) }
	quiet := 500 * time.Millisecond

	if err := os.Rename(j("Artist"), j("Artist 2")); err != nil {
		t.Fatalf("rename an artist folder with album subfolders: %v", err)
	}
	expectEvents(t, "folder rename", collectEvents(t, w, quiet),
		"RENAME "+j("Artist"), "CREATE "+j("Artist 2"))

	os.Rename(j("Artist 2", "Album", "01.flac"), j("Artist 2", "Album", "01 b.flac"))
	expectEvents(t, "file rename", collectEvents(t, w, quiet),
		"RENAME "+j("Artist 2", "Album", "01.flac"), "CREATE "+j("Artist 2", "Album", "01 b.flac"))

	os.Rename(j("Artist 2", "Album"), j("Other", "Album"))
	expectEvents(t, "move between folders", collectEvents(t, w, quiet),
		"REMOVE "+j("Artist 2", "Album"), "CREATE "+j("Other", "Album"))

	os.Rename(j("Other", "Album"), filepath.Join(base, "Album out"))
	expectEvents(t, "move out", collectEvents(t, w, quiet), "REMOVE "+j("Other", "Album"))

	os.Rename(filepath.Join(base, "Incoming"), j("Incoming"))
	expectEvents(t, "move in", collectEvents(t, w, quiet), "CREATE "+j("Incoming"))
}

// notifyEntry encodes one FILE_NOTIFY_INFORMATION record.
func notifyEntry(action uint32, name string, last bool) []byte {
	u := utf16.Encode([]rune(name))
	size := fileNotifyHeader + 2*len(u)
	padded := (size + 3) &^ 3
	b := make([]byte, padded)
	next := uint32(padded)
	if last {
		next = 0
	}
	binary.LittleEndian.PutUint32(b[0:], next)
	binary.LittleEndian.PutUint32(b[4:], action)
	binary.LittleEndian.PutUint32(b[8:], uint32(2*len(u)))
	for i, c := range u {
		binary.LittleEndian.PutUint16(b[fileNotifyHeader+2*i:], c)
	}
	return b
}

func TestParseDirectoryChanges(t *testing.T) {
	root := `C:\Music`
	var buf []byte
	for _, e := range []struct {
		action uint32
		name   string
	}{
		{windows.FILE_ACTION_ADDED, `Artist\Album\01.flac`},
		{windows.FILE_ACTION_REMOVED, `Artist\Old`},
		{windows.FILE_ACTION_MODIFIED, `Artist\Album\01.flac`},
		{windows.FILE_ACTION_RENAMED_OLD_NAME, `Bjork`},
		{windows.FILE_ACTION_RENAMED_NEW_NAME, `Björk`},
		{99, `unknown action is skipped`},
	} {
		buf = append(buf, notifyEntry(e.action, e.name, false)...)
	}
	buf = append(buf, notifyEntry(windows.FILE_ACTION_ADDED, `last.flac`, true)...)

	var got []string
	ok := parseDirectoryChanges(root, buf, func(ev fsnotify.Event) bool {
		got = append(got, ev.Op.String()+" "+ev.Name)
		return true
	})
	expectEvents(t, "parse", got,
		`CREATE C:\Music\Artist\Album\01.flac`,
		`REMOVE C:\Music\Artist\Old`,
		`WRITE C:\Music\Artist\Album\01.flac`,
		`RENAME C:\Music\Bjork`,
		`CREATE C:\Music\Björk`,
		`CREATE C:\Music\last.flac`,
	)
	if !ok {
		t.Fatal("parse reported a stop")
	}

	// A record whose name runs past the end of the data (truncated or
	// corrupt) ends the parse instead of reading out of bounds.
	bad := notifyEntry(windows.FILE_ACTION_ADDED, `ok.flac`, false)
	trunc := notifyEntry(windows.FILE_ACTION_ADDED, `cut-off-name.flac`, true)
	binary.LittleEndian.PutUint32(trunc[8:], 4096)
	got = nil
	parseDirectoryChanges(root, append(bad, trunc...), func(ev fsnotify.Event) bool {
		got = append(got, ev.Name)
		return true
	})
	expectEvents(t, "truncated", got, `C:\Music\ok.flac`)
	if !parseDirectoryChanges(root, []byte{1, 2, 3}, func(fsnotify.Event) bool { return true }) {
		t.Fatal("a short buffer must parse as empty")
	}

	// The consumer can stop the parse (watch shutting down).
	n := 0
	if parseDirectoryChanges(root, buf, func(fsnotify.Event) bool { n++; return false }) || n != 1 {
		t.Fatalf("stop: delivered %d events", n)
	}
}

// A burst bigger than the 64 KiB notification buffer, while the consumer
// is busy, is reported as an overflow for that library folder (which the
// watcher answers with a full rescan), and the watch keeps working after.
func TestRecursiveWatchOverflowIsReported(t *testing.T) {
	root := filepath.Join(t.TempDir(), "Music")
	burst := filepath.Join(root, "Burst")
	os.MkdirAll(burst, 0o755)
	w := startRecursiveWatch(t, root)

	// Nobody reads events yet: the reader fills its channel and stops
	// re-arming, so later changes pile up in the kernel buffer.
	long := strings.Repeat("x", 80)
	for i := 0; i < 3000; i++ {
		if err := os.WriteFile(filepath.Join(burst, fmt.Sprintf("%04d-%s.txt", i, long)), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	deadline := time.After(20 * time.Second)
	for overflowed := false; !overflowed; {
		select {
		case <-w.eventStream():
		case err := <-w.errorStream():
			var ov *watchOverflowError
			if !errors.As(err, &ov) {
				t.Fatalf("unexpected watch error: %v", err)
			}
			if !samePath(ov.root, root) {
				t.Fatalf("overflow reported for %s, want %s", ov.root, root)
			}
			overflowed = true
		case <-deadline:
			t.Fatal("no overflow reported for a burst far larger than the buffer")
		}
	}
	// Drain the rest. One burst can overflow the buffer more than once.
	for drained := false; !drained; {
		select {
		case <-w.eventStream():
		case err := <-w.errorStream():
			var ov *watchOverflowError
			if !errors.As(err, &ov) {
				t.Fatalf("unexpected watch error: %v", err)
			}
		case <-time.After(time.Second):
			drained = true
		}
	}

	after := filepath.Join(root, "after.flac")
	writeFakeTrack(t, after)
	got := collectEvents(t, w, 500*time.Millisecond)
	if len(got) == 0 || got[0] != "CREATE "+after {
		t.Fatalf("watch did not keep working after the overflow: %v", got)
	}
}

// Renaming the library folder itself is not reported by Windows, but the
// open handle follows the folder. The watch must end at the next change
// (rather than report paths under a name that no longer exists), and the
// rewatch pass must re-add it once the folder is back, so it can be
// rescanned.
func TestRecursiveWatchRootRenamedAwayAndBack(t *testing.T) {
	openTestLibrary(t)
	root := filepath.Join(t.TempDir(), "Music")
	os.MkdirAll(filepath.Join(root, "Artist"), 0o755)
	mustExec(t, libDB, "INSERT INTO library_folders(path, added_at) VALUES(?, 0)", root)
	w := newRecursiveWatcher()
	t.Cleanup(func() { w.Close() })
	if added := refreshRecursiveWatches(w); len(added) != 1 || !samePath(added[0], root) {
		t.Fatalf("first refresh added %v", added)
	}

	away := root + " (moved)"
	if err := os.Rename(root, away); err != nil {
		t.Fatalf("rename the watched library folder itself: %v", err)
	}
	writeFakeTrack(t, filepath.Join(away, "Artist", "01.flac"))
	deadline := time.After(10 * time.Second)
	for ended := false; !ended; {
		select {
		case ev := <-w.eventStream():
			t.Fatalf("event reported under the stale folder name: %v", ev)
		case err := <-w.errorStream():
			if !strings.Contains(err.Error(), "ended") {
				t.Fatalf("unexpected error: %v", err)
			}
			ended = true
		case <-deadline:
			t.Fatal("the watch did not notice its folder was renamed away")
		}
	}
	if l := w.WatchList(); len(l) != 0 {
		t.Fatalf("watch list after the folder left = %v", l)
	}
	if added := refreshRecursiveWatches(w); len(added) != 0 {
		t.Fatalf("re-added a folder that isn't there: %v", added)
	}

	if err := os.Rename(away, root); err != nil {
		t.Fatal(err)
	}
	if added := refreshRecursiveWatches(w); len(added) != 1 || !samePath(added[0], root) {
		t.Fatalf("rewatch added %v, want the returning folder", added)
	}
	p := filepath.Join(root, "Artist", "02.flac")
	writeFakeTrack(t, p)
	if got := collectEvents(t, w, 500*time.Millisecond); len(got) == 0 || got[0] != "CREATE "+p {
		t.Fatalf("events after rewatch = %v", got)
	}
}

func TestRecursiveWatcherAddRemoveClose(t *testing.T) {
	base := t.TempDir()
	a, b := filepath.Join(base, "A"), filepath.Join(base, "B")
	os.MkdirAll(a, 0o755)
	os.MkdirAll(b, 0o755)
	w := newRecursiveWatcher()
	if err := w.Add(filepath.Join(base, "missing")); err == nil {
		t.Error("watching a missing folder must fail")
	}
	writeFakeTrack(t, filepath.Join(base, "file.flac"))
	if err := w.Add(filepath.Join(base, "file.flac")); err == nil {
		t.Error("watching a file must fail")
	}
	for _, p := range []string{a, b, a} {
		if err := w.Add(p); err != nil {
			t.Fatal(err)
		}
	}
	if l := w.WatchList(); len(l) != 2 {
		t.Fatalf("watch list = %v, want A and B once each", l)
	}
	if err := w.Remove(a); err != nil {
		t.Fatal(err)
	}
	if err := w.Remove(a); !errors.Is(err, fsnotify.ErrNonExistentWatch) {
		t.Fatalf("second Remove err = %v", err)
	}
	done := make(chan struct{})
	go func() { w.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Close hung")
	}
	if err := w.Add(a); err == nil {
		t.Fatal("Add after Close must fail")
	}
	// Every handle is released: the folders can be removed outright.
	if err := os.RemoveAll(base); err != nil {
		t.Fatalf("folders still held after Close: %v", err)
	}
}

// A library folder configured through an 8.3 short name keeps that spelling
// in every event, so renamed folders stay inside the library.
func TestRecursiveWatchShortNameRoot(t *testing.T) {
	long := filepath.Join(t.TempDir(), "Long Library Folder")
	writeFakeTrack(t, filepath.Join(long, "Artist", "01.flac"))
	u, err := windows.UTF16FromString(long)
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]uint16, windows.MAX_LONG_PATH)
	n, err := windows.GetShortPathName(&u[0], &buf[0], uint32(len(buf)))
	if err != nil || n == 0 || int(n) > len(buf) {
		t.Skipf("no short name for %s: %v", long, err)
	}
	root := windows.UTF16ToString(buf[:n])
	if !strings.Contains(filepath.Base(root), "~") {
		t.Skip("8.3 short names are off on this drive")
	}
	w := startRecursiveWatch(t, root)
	if err := os.Rename(filepath.Join(root, "Artist"), filepath.Join(root, "Artist Renamed")); err != nil {
		t.Fatal(err)
	}
	expectEvents(t, "rename under a short-name root", collectEvents(t, w, 500*time.Millisecond),
		"RENAME "+filepath.Join(root, "Artist"), "CREATE "+filepath.Join(root, "Artist Renamed"))
}
