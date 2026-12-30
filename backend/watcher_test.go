package backend

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"
)

// fakeWatches stands in for a watch backend: it records the watch set so
// tests can check that watches follow renames and removals. recursive
// selects the Windows model (one watch per library folder) over the
// per-directory one.
type fakeWatches struct {
	set       map[string]bool
	recursive bool
}

func newFakeWatches(recursive bool) *fakeWatches {
	return &fakeWatches{set: map[string]bool{}, recursive: recursive}
}

func (f *fakeWatches) Add(p string) error    { f.set[p] = true; return nil }
func (f *fakeWatches) Remove(p string) error { delete(f.set, p); return nil }
func (f *fakeWatches) Recursive() bool       { return f.recursive }
func (f *fakeWatches) WatchList() []string {
	out := []string{}
	for p := range f.set {
		out = append(out, p)
	}
	return out
}

func (f *fakeWatches) watching(p string) bool {
	for w := range f.set {
		if samePath(w, p) {
			return true
		}
	}
	return false
}

// watchFixture is a scanned library root with a nested layout:
//
//	Music/Artist/Album/01.flac
//	Music/Artist/Album/02.flac
//	Music/Artist/Album/CD2/03.flac
//	Music/Other/Single/04.flac
type watchFixture struct {
	t       *testing.T
	base    string
	root    string
	artist  string
	album   string
	w       *fakeWatches
	playlst int64
}

func newWatchFixture(t *testing.T, recursive bool) *watchFixture {
	t.Helper()
	openTestLibrary(t)
	takeWatchBatch() // start from an empty batch
	t.Cleanup(func() { takeWatchBatch() })
	f := &watchFixture{t: t, base: t.TempDir(), w: newFakeWatches(recursive)}
	f.root = filepath.Join(f.base, "Music")
	f.artist = filepath.Join(f.root, "Artist")
	f.album = filepath.Join(f.artist, "Album")
	for _, p := range []string{
		filepath.Join(f.album, "01.flac"),
		filepath.Join(f.album, "02.flac"),
		filepath.Join(f.album, "CD2", "03.flac"),
		filepath.Join(f.root, "Other", "Single", "04.flac"),
	} {
		writeFakeTrack(t, p)
	}
	if res, err := ScanLibraryFolder(f.root, false, nil); err != nil || res.Added != 4 {
		t.Fatalf("fixture scan = %+v, %v", res, err)
	}
	refreshWatches(f.w)
	f.playlst = newPlaylist(t)
	ids := TrackIDsForPaths([]string{filepath.Join(f.album, "CD2", "03.flac")})
	if _, err := AddTracksToPlaylist(LocalPerson, f.playlst, ids); err != nil || len(ids) != 1 {
		t.Fatalf("playlist setup: %v %v", ids, err)
	}
	return f
}

// bothModes runs an event-handling test against the per-directory and the
// recursive watch models.
func bothModes(t *testing.T, fn func(t *testing.T, f *watchFixture)) {
	for _, recursive := range []bool{false, true} {
		name := "per-directory"
		if recursive {
			name = "recursive"
		}
		t.Run(name, func(t *testing.T) { fn(t, newWatchFixture(t, recursive)) })
	}
}

func (f *watchFixture) event(op fsnotify.Op, p string) {
	handleWatchEvent(f.w, fsnotify.Event{Name: p, Op: op})
}

// flush runs one debounced batch synchronously (the scan loop minus the
// settle delay).
func (f *watchFixture) flush() WatchChange {
	return scanWatchBatch(takeWatchBatch())
}

func (f *watchFixture) indexed() []string {
	f.t.Helper()
	rows, err := libDB.Query("SELECT path FROM tracks")
	if err != nil {
		f.t.Fatal(err)
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var p string
		rows.Scan(&p)
		rel, err := filepath.Rel(f.base, p)
		if err != nil {
			rel = p
		}
		out = append(out, filepath.ToSlash(rel))
	}
	sort.Strings(out)
	return out
}

func (f *watchFixture) expect(want ...string) {
	f.t.Helper()
	sort.Strings(want)
	got := f.indexed()
	if strings.Join(got, "|") != strings.Join(want, "|") {
		f.t.Fatalf("indexed = %v, want %v", got, want)
	}
	assertForeignKeysConsistent(f.t)
}

// expectWatches checks the watch set after an event. Per-directory: the
// named paths are watched / no longer watched. Recursive: the set is still
// exactly the one library-folder watch, whatever happened inside it.
func (f *watchFixture) expectWatches(watched, unwatched []string) {
	f.t.Helper()
	if f.w.recursive {
		if l := f.w.WatchList(); len(l) != 1 || !samePath(l[0], f.root) {
			f.t.Fatalf("recursive watch set = %v, want only %s", l, f.root)
		}
		return
	}
	for _, p := range watched {
		if !f.w.watching(p) {
			f.t.Errorf("%s is not watched", p)
		}
	}
	for _, p := range unwatched {
		if f.w.watching(p) {
			f.t.Errorf("%s is still watched", p)
		}
	}
}

func (f *watchFixture) playlistLen() int {
	f.t.Helper()
	tracks, err := GetPlaylistTracks(LocalPerson, f.playlst)
	if err != nil {
		f.t.Fatal(err)
	}
	return len(tracks)
}

func TestWatcherAlbumDeleteRemovesNestedTracks(t *testing.T) {
	bothModes(t, func(t *testing.T, f *watchFixture) {
		if err := os.RemoveAll(f.album); err != nil {
			t.Fatal(err)
		}
		// Only the album folder itself is reported.
		f.event(fsnotify.Remove, f.album)
		ch := f.flush()
		if ch.Removed != 3 {
			t.Fatalf("removed %d, want 3 (two tracks plus the CD2 subfolder's)", ch.Removed)
		}
		f.expect("Music/Other/Single/04.flac")
		if f.playlistLen() != 0 {
			t.Fatal("playlist still lists a track from the deleted album")
		}
		f.expectWatches([]string{f.artist}, []string{f.album, filepath.Join(f.album, "CD2")})
	})
}

func TestWatcherAlbumRenameReindexesUnderNewName(t *testing.T) {
	bothModes(t, func(t *testing.T, f *watchFixture) {
		renamed := filepath.Join(f.artist, "Album (Deluxe)")
		if err := os.Rename(f.album, renamed); err != nil {
			t.Fatal(err)
		}
		f.event(fsnotify.Rename, f.album)
		f.event(fsnotify.Create, renamed)
		ch := f.flush()
		if ch.Removed != 3 || ch.Added != 3 {
			t.Fatalf("change = %+v, want 3 removed and 3 added", ch)
		}
		f.expect(
			"Music/Artist/Album (Deluxe)/01.flac",
			"Music/Artist/Album (Deluxe)/02.flac",
			"Music/Artist/Album (Deluxe)/CD2/03.flac",
			"Music/Other/Single/04.flac",
		)
		f.expectWatches([]string{renamed, filepath.Join(renamed, "CD2")}, []string{f.album})
	})
}

func TestWatcherNestedArtistRename(t *testing.T) {
	bothModes(t, func(t *testing.T, f *watchFixture) {
		renamed := filepath.Join(f.root, "Artist, The")
		if err := os.Rename(f.artist, renamed); err != nil {
			t.Fatal(err)
		}
		f.event(fsnotify.Rename, f.artist)
		f.event(fsnotify.Create, renamed)
		f.flush()
		f.expect(
			"Music/Artist, The/Album/01.flac",
			"Music/Artist, The/Album/02.flac",
			"Music/Artist, The/Album/CD2/03.flac",
			"Music/Other/Single/04.flac",
		)
		f.expectWatches([]string{filepath.Join(renamed, "Album", "CD2")}, []string{f.artist, f.album})
	})
}

func TestWatcherMoveOutOfLibrary(t *testing.T) {
	bothModes(t, func(t *testing.T, f *watchFixture) {
		if err := os.Rename(f.album, filepath.Join(f.base, "Elsewhere")); err != nil {
			t.Fatal(err)
		}
		// Moving out of the watched tree reports only the old name (as a
		// Rename per-directory, as a Remove from a recursive watch).
		op := fsnotify.Rename
		if f.w.recursive {
			op = fsnotify.Remove
		}
		f.event(op, f.album)
		if ch := f.flush(); ch.Removed != 3 || ch.Added != 0 {
			t.Fatalf("change = %+v, want 3 removed", ch)
		}
		f.expect("Music/Other/Single/04.flac")
	})
}

func TestWatcherMoveIntoLibrary(t *testing.T) {
	bothModes(t, func(t *testing.T, f *watchFixture) {
		outside := filepath.Join(f.base, "Incoming", "New Album")
		writeFakeTrack(t, filepath.Join(outside, "01.flac"))
		writeFakeTrack(t, filepath.Join(outside, "Bonus", "02.flac"))
		dest := filepath.Join(f.artist, "New Album")
		if err := os.Rename(outside, dest); err != nil {
			t.Fatal(err)
		}
		f.event(fsnotify.Create, dest)
		if ch := f.flush(); ch.Added != 2 || ch.Removed != 0 {
			t.Fatalf("change = %+v, want 2 added", ch)
		}
		f.expect(
			"Music/Artist/Album/01.flac",
			"Music/Artist/Album/02.flac",
			"Music/Artist/Album/CD2/03.flac",
			"Music/Artist/New Album/01.flac",
			"Music/Artist/New Album/Bonus/02.flac",
			"Music/Other/Single/04.flac",
		)
		f.expectWatches([]string{dest, filepath.Join(dest, "Bonus")}, nil)
	})
}

func TestWatcherSingleFileRemoval(t *testing.T) {
	bothModes(t, func(t *testing.T, f *watchFixture) {
		gone := filepath.Join(f.album, "02.flac")
		os.Remove(gone)
		f.event(fsnotify.Remove, gone)
		if ch := f.flush(); ch.Removed != 1 {
			t.Fatalf("change = %+v, want 1 removed", ch)
		}
		f.expect(
			"Music/Artist/Album/01.flac",
			"Music/Artist/Album/CD2/03.flac",
			"Music/Other/Single/04.flac",
		)
	})
}

// A removal event whose files can't be stat'ed (locked, a share that
// stops answering) must not drop them: only "does not exist" prunes.
func TestWatcherTransientStatFailureKeepsTracks(t *testing.T) {
	bothModes(t, func(t *testing.T, f *watchFixture) {
		if err := os.RemoveAll(f.album); err != nil {
			t.Fatal(err)
		}
		prev := pruneStat
		pruneStat = func(p string) (os.FileInfo, error) {
			if pathWithin(f.album, p) {
				return nil, &fs.PathError{Op: "stat", Path: p, Err: fs.ErrPermission}
			}
			return os.Stat(p)
		}
		t.Cleanup(func() { pruneStat = prev })
		f.event(fsnotify.Remove, f.album)
		if ch := f.flush(); ch.Removed != 0 {
			t.Fatalf("removed %d tracks on a transient failure", ch.Removed)
		}
		f.expect(
			"Music/Artist/Album/01.flac",
			"Music/Artist/Album/02.flac",
			"Music/Artist/Album/CD2/03.flac",
			"Music/Other/Single/04.flac",
		)
		// Once the files can be checked, the same event prunes them.
		pruneStat = prev
		f.event(fsnotify.Remove, f.album)
		if ch := f.flush(); ch.Removed != 3 {
			t.Fatalf("removed %d after recovery, want 3", ch.Removed)
		}
	})
}

// When the library folder itself disappears (unplugged drive, offline
// share) every file reads as missing; nothing may be pruned.
func TestWatcherUnavailableRootKeepsTracks(t *testing.T) {
	bothModes(t, func(t *testing.T, f *watchFixture) {
		if err := os.Rename(f.root, f.root+".offline"); err != nil {
			t.Fatal(err)
		}
		f.event(fsnotify.Remove, f.album)
		f.event(fsnotify.Remove, f.root)
		if ch := f.flush(); ch.Removed != 0 {
			t.Fatalf("removed %d tracks while the library folder was unavailable", ch.Removed)
		}
		if n := len(f.indexed()); n != 4 {
			t.Fatalf("%d tracks indexed, want all 4 kept", n)
		}
	})
}

// A dirty directory that has itself disappeared is treated as gone, so its
// nested tracks are re-verified too.
func TestWatcherDirtyDirectoryThatVanished(t *testing.T) {
	bothModes(t, func(t *testing.T, f *watchFixture) {
		if err := os.RemoveAll(f.album); err != nil {
			t.Fatal(err)
		}
		dirtyAdd(f.album) // e.g. a late Write event for a file in the album
		if ch := f.flush(); ch.Removed != 3 {
			t.Fatalf("removed %d, want 3", ch.Removed)
		}
		f.expect("Music/Other/Single/04.flac")
	})
}

// Tracks outside every registered library folder are not the watcher's to
// prune, even if an event names a path above them.
func TestWatcherIgnoresRowsOutsideLibraryFolders(t *testing.T) {
	bothModes(t, func(t *testing.T, f *watchFixture) {
		stray := filepath.Join(f.base, "Stray", "x.flac")
		mustExec(t, libDB, insertTrackSQL, stray, "x")
		f.event(fsnotify.Remove, filepath.Join(f.base, "Stray"))
		if ch := f.flush(); ch.Removed != 0 {
			t.Fatalf("removed %d rows outside the library folders", ch.Removed)
		}
	})
}

// Lost notifications (a buffer overflow during a huge burst) turn into a
// full incremental rescan of the folder they came from, which adds what
// appeared, prunes only what is confirmed missing, and keeps everything
// when the folder itself is unavailable.
func TestWatcherOverflowRescansFolder(t *testing.T) {
	bothModes(t, func(t *testing.T, f *watchFixture) {
		// Changes whose events were all lost.
		writeFakeTrack(t, filepath.Join(f.artist, "Silent", "05.flac"))
		os.Remove(filepath.Join(f.album, "02.flac"))

		handleWatchError(&watchOverflowError{root: f.root})
		ch := f.flush()
		if ch.Added != 1 || ch.Removed != 1 {
			t.Fatalf("change = %+v, want 1 added and 1 removed", ch)
		}
		f.expect(
			"Music/Artist/Album/01.flac",
			"Music/Artist/Album/CD2/03.flac",
			"Music/Artist/Silent/05.flac",
			"Music/Other/Single/04.flac",
		)

		// fsnotify's own overflow doesn't say where: every folder is
		// rescanned.
		writeFakeTrack(t, filepath.Join(f.root, "Other", "06.flac"))
		handleWatchError(fmt.Errorf("read: %w", fsnotify.ErrEventOverflow))
		if ch := f.flush(); ch.Added != 1 {
			t.Fatalf("change after fsnotify overflow = %+v, want 1 added", ch)
		}

		// An overflow for a folder that has gone offline must not prune.
		os.Rename(f.root, f.root+".offline")
		handleWatchError(&watchOverflowError{root: f.root})
		if ch := f.flush(); ch.Removed != 0 {
			t.Fatalf("removed %d tracks while the folder was unavailable", ch.Removed)
		}
		if n := len(f.indexed()); n != 5 {
			t.Fatalf("%d tracks indexed, want 5 kept", n)
		}
	})
}

// --- Real OS events, through this platform's watch backend --------------

// realWatcher starts this platform's backend (recursive on Windows,
// per-directory elsewhere) on the fixture's library folder, the way
// StartLibraryWatcher does.
func realWatcher(t *testing.T) libraryWatcher {
	t.Helper()
	w, err := newLibraryWatcher()
	if err != nil {
		t.Skipf("file watching unavailable: %v", err)
	}
	t.Cleanup(func() { w.Close() }) // before t.TempDir's removal (LIFO)
	refreshWatches(w)
	if len(w.WatchList()) == 0 {
		t.Fatal("no watches were added")
	}
	return w
}

// convergeOnRealEvents applies change under the real backend, then feeds
// whatever events and errors this platform produces through the handlers
// until the index matches want.
func convergeOnRealEvents(t *testing.T, f *watchFixture, w libraryWatcher, change func() error, want []string) {
	t.Helper()
	if err := change(); err != nil {
		t.Fatal(err)
	}
	sort.Strings(want)
	deadline := time.After(10 * time.Second)
	for {
		select {
		case ev := <-w.eventStream():
			handleWatchEvent(w, ev)
			continue
		case err := <-w.errorStream():
			handleWatchError(err)
			continue
		case <-time.After(300 * time.Millisecond):
		case <-deadline:
			t.Fatalf("index never converged: %v, want %v", f.indexed(), want)
		}
		f.flush()
		if strings.Join(f.indexed(), "|") == strings.Join(want, "|") {
			break
		}
	}
	assertForeignKeysConsistent(t)
}

func newRealFixture(t *testing.T) (*watchFixture, libraryWatcher) {
	t.Helper()
	f := newWatchFixture(t, false)
	return f, realWatcher(t)
}

func TestWatcherRealEventsFolderRename(t *testing.T) {
	f, w := newRealFixture(t)
	convergeOnRealEvents(t, f, w, func() error {
		return os.Rename(filepath.Join(f.album, "CD2"), filepath.Join(f.album, "Disc 2"))
	}, []string{
		"Music/Artist/Album/01.flac",
		"Music/Artist/Album/02.flac",
		"Music/Artist/Album/Disc 2/03.flac",
		"Music/Other/Single/04.flac",
	})
}

func TestWatcherRealEventsAlbumDelete(t *testing.T) {
	f, w := newRealFixture(t)
	convergeOnRealEvents(t, f, w, func() error { return os.RemoveAll(f.album) },
		[]string{"Music/Other/Single/04.flac"})
}

func TestWatcherRealEventsAlbumRename(t *testing.T) {
	f, w := newRealFixture(t)
	renamed := filepath.Join(f.artist, "Album (Remaster)")
	convergeOnRealEvents(t, f, w, func() error { return os.Rename(f.album, renamed) }, []string{
		"Music/Artist/Album (Remaster)/01.flac",
		"Music/Artist/Album (Remaster)/02.flac",
		"Music/Artist/Album (Remaster)/CD2/03.flac",
		"Music/Other/Single/04.flac",
	})
}

func TestWatcherRealEventsMoveOutAndBackIn(t *testing.T) {
	f, w := newRealFixture(t)
	parked := filepath.Join(f.base, "Parked Album")
	convergeOnRealEvents(t, f, w, func() error { return os.Rename(f.album, parked) },
		[]string{"Music/Other/Single/04.flac"})
	back := filepath.Join(f.root, "Other", "Album")
	convergeOnRealEvents(t, f, w, func() error { return os.Rename(parked, back) }, []string{
		"Music/Other/Album/01.flac",
		"Music/Other/Album/02.flac",
		"Music/Other/Album/CD2/03.flac",
		"Music/Other/Single/04.flac",
	})
}

// Regression for the Windows folder lock: with the library watcher
// running, folders that contain subfolders can be renamed and moved —
// an artist folder holding albums, and an album holding a disc folder.
// (With one fsnotify handle per subdirectory, Windows refused both with
// "Access is denied".) The index follows each change.
func TestWatcherDoesNotLockFoldersWithSubfolders(t *testing.T) {
	f, w := newRealFixture(t)
	writeFakeTrack(t, filepath.Join(f.artist, "Second Album", "Disc 1", "05.flac"))
	convergeOnRealEvents(t, f, w, func() error { return nil }, []string{
		"Music/Artist/Album/01.flac",
		"Music/Artist/Album/02.flac",
		"Music/Artist/Album/CD2/03.flac",
		"Music/Artist/Second Album/Disc 1/05.flac",
		"Music/Other/Single/04.flac",
	})

	artist2 := filepath.Join(f.root, "The Artist")
	convergeOnRealEvents(t, f, w, func() error {
		if err := os.Rename(f.artist, artist2); err != nil {
			return fmt.Errorf("renaming an artist folder with album subfolders while watched: %w", err)
		}
		return nil
	}, []string{
		"Music/Other/Single/04.flac",
		"Music/The Artist/Album/01.flac",
		"Music/The Artist/Album/02.flac",
		"Music/The Artist/Album/CD2/03.flac",
		"Music/The Artist/Second Album/Disc 1/05.flac",
	})

	moved := filepath.Join(f.root, "Other", "Album")
	convergeOnRealEvents(t, f, w, func() error {
		if err := os.Rename(filepath.Join(artist2, "Album"), moved); err != nil {
			return fmt.Errorf("moving an album with a disc subfolder while watched: %w", err)
		}
		return nil
	}, []string{
		"Music/Other/Album/01.flac",
		"Music/Other/Album/02.flac",
		"Music/Other/Album/CD2/03.flac",
		"Music/Other/Single/04.flac",
		"Music/The Artist/Second Album/Disc 1/05.flac",
	})
}

// handleWatchError must not treat ordinary errors as overflows.
func TestHandleWatchErrorIgnoresOtherErrors(t *testing.T) {
	takeWatchBatch()
	handleWatchError(errors.New("some transient watch error"))
	if b := takeWatchBatch(); !b.empty() {
		t.Fatalf("an ordinary error queued work: %+v", b)
	}
}
