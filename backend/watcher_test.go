package backend

import (
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"
)

// fakeWatches stands in for *fsnotify.Watcher: it records the watch set
// so tests can check that watches follow renames and removals.
type fakeWatches struct{ set map[string]bool }

func newFakeWatches() *fakeWatches { return &fakeWatches{set: map[string]bool{}} }

func (f *fakeWatches) Add(p string) error    { f.set[p] = true; return nil }
func (f *fakeWatches) Remove(p string) error { delete(f.set, p); return nil }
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

func newWatchFixture(t *testing.T) *watchFixture {
	t.Helper()
	openTestLibrary(t)
	takeWatchBatch() // start from an empty batch
	t.Cleanup(func() { takeWatchBatch() })
	f := &watchFixture{t: t, base: t.TempDir(), w: newFakeWatches()}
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
	filepath.WalkDir(f.root, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			f.w.Add(p)
		}
		return nil
	})
	f.playlst = newPlaylist(t)
	ids := TrackIDsForPaths([]string{filepath.Join(f.album, "CD2", "03.flac")})
	if _, err := AddTracksToPlaylist(f.playlst, ids); err != nil || len(ids) != 1 {
		t.Fatalf("playlist setup: %v %v", ids, err)
	}
	return f
}

func (f *watchFixture) event(op fsnotify.Op, p string) {
	handleWatchEvent(f.w, fsnotify.Event{Name: p, Op: op})
}

// flush runs one debounced batch synchronously (the scan loop minus the
// settle delay).
func (f *watchFixture) flush() WatchChange {
	dirs, gone := takeWatchBatch()
	return scanWatchedChanges(dirs, gone)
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
	if len(got) != len(want) {
		f.t.Fatalf("indexed = %v, want %v", got, want)
	}
	for i := range got {
		if got[i] != want[i] {
			f.t.Fatalf("indexed = %v, want %v", got, want)
		}
	}
	assertForeignKeysConsistent(f.t)
}

func (f *watchFixture) playlistLen() int {
	f.t.Helper()
	tracks, err := GetPlaylistTracks(f.playlst)
	if err != nil {
		f.t.Fatal(err)
	}
	return len(tracks)
}

func TestWatcherAlbumDeleteRemovesNestedTracks(t *testing.T) {
	f := newWatchFixture(t)
	if err := os.RemoveAll(f.album); err != nil {
		t.Fatal(err)
	}
	// The OS reports only the album folder itself, from its parent's watch.
	f.event(fsnotify.Remove, f.album)
	ch := f.flush()
	if ch.Removed != 3 {
		t.Fatalf("removed %d, want 3 (two tracks plus the CD2 subfolder's)", ch.Removed)
	}
	f.expect("Music/Other/Single/04.flac")
	if f.playlistLen() != 0 {
		t.Fatal("playlist still lists a track from the deleted album")
	}
	if f.w.watching(f.album) || f.w.watching(filepath.Join(f.album, "CD2")) {
		t.Fatal("watches on the deleted folders were not dropped")
	}
	if !f.w.watching(f.artist) {
		t.Fatal("the parent's watch was dropped")
	}
}

func TestWatcherAlbumRenameReindexesUnderNewName(t *testing.T) {
	f := newWatchFixture(t)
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
	if f.w.watching(f.album) || !f.w.watching(renamed) || !f.w.watching(filepath.Join(renamed, "CD2")) {
		t.Fatalf("watches did not follow the rename: %v", f.w.WatchList())
	}
}

func TestWatcherNestedArtistRename(t *testing.T) {
	f := newWatchFixture(t)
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
}

func TestWatcherMoveOutOfLibrary(t *testing.T) {
	f := newWatchFixture(t)
	if err := os.Rename(f.album, filepath.Join(f.base, "Elsewhere")); err != nil {
		t.Fatal(err)
	}
	// Moving out of the watched tree reports only the old name.
	f.event(fsnotify.Rename, f.album)
	if ch := f.flush(); ch.Removed != 3 || ch.Added != 0 {
		t.Fatalf("change = %+v, want 3 removed", ch)
	}
	f.expect("Music/Other/Single/04.flac")
}

func TestWatcherMoveIntoLibrary(t *testing.T) {
	f := newWatchFixture(t)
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
	if !f.w.watching(filepath.Join(dest, "Bonus")) {
		t.Fatal("moved-in subfolder is not watched")
	}
}

func TestWatcherSingleFileRemoval(t *testing.T) {
	f := newWatchFixture(t)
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
}

// A removal event whose files can't be stat'ed (locked, a share that
// stops answering) must not drop them: only "does not exist" prunes.
func TestWatcherTransientStatFailureKeepsTracks(t *testing.T) {
	f := newWatchFixture(t)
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
}

// When the library folder itself disappears (unplugged drive, offline
// share) every file reads as missing; nothing may be pruned.
func TestWatcherUnavailableRootKeepsTracks(t *testing.T) {
	f := newWatchFixture(t)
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
}

// A dirty directory that has itself disappeared is treated as gone, so its
// nested tracks are re-verified too.
func TestWatcherDirtyDirectoryThatVanished(t *testing.T) {
	f := newWatchFixture(t)
	if err := os.RemoveAll(f.album); err != nil {
		t.Fatal(err)
	}
	dirtyAdd(f.album) // e.g. a late Write event for a file in the album
	if ch := f.flush(); ch.Removed != 3 {
		t.Fatalf("removed %d, want 3", ch.Removed)
	}
	f.expect("Music/Other/Single/04.flac")
}

// convergeOnRealEvents watches the fixture with a real fsnotify watcher,
// applies change, then feeds whatever events this platform's backend
// produces through the handler until the index matches want.
func convergeOnRealEvents(t *testing.T, f *watchFixture, change func() error, want []string) {
	t.Helper()
	w, err := fsnotify.NewWatcher()
	if err != nil {
		t.Skipf("fsnotify unavailable: %v", err)
	}
	defer w.Close()
	for _, p := range f.w.WatchList() {
		if err := w.Add(p); err != nil {
			t.Fatalf("watch %s: %v", p, err)
		}
	}
	if err := change(); err != nil {
		t.Fatal(err)
	}
	sort.Strings(want)
	deadline := time.After(10 * time.Second)
	for {
		select {
		case ev := <-w.Events:
			handleWatchEvent(w, ev)
			continue
		case err := <-w.Errors:
			t.Fatalf("watch error: %v", err)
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

func TestWatcherRealEventsFolderRename(t *testing.T) {
	f := newWatchFixture(t)
	convergeOnRealEvents(t, f, func() error {
		return os.Rename(filepath.Join(f.album, "CD2"), filepath.Join(f.album, "Disc 2"))
	}, []string{
		"Music/Artist/Album/01.flac",
		"Music/Artist/Album/02.flac",
		"Music/Artist/Album/Disc 2/03.flac",
		"Music/Other/Single/04.flac",
	})
}

func TestWatcherRealEventsAlbumDelete(t *testing.T) {
	f := newWatchFixture(t)
	convergeOnRealEvents(t, f, func() error { return os.RemoveAll(f.album) },
		[]string{"Music/Other/Single/04.flac"})
}

// Renaming a folder whose subfolders are watched. On Windows the
// per-directory watch handles block exactly this rename ("Access is
// denied"), so it can only be exercised where the OS allows it.
func TestWatcherRealEventsAlbumRename(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows refuses to rename a folder while handles to its subfolders are open")
	}
	f := newWatchFixture(t)
	renamed := filepath.Join(f.artist, "Album (Remaster)")
	convergeOnRealEvents(t, f, func() error { return os.Rename(f.album, renamed) }, []string{
		"Music/Artist/Album (Remaster)/01.flac",
		"Music/Artist/Album (Remaster)/02.flac",
		"Music/Artist/Album (Remaster)/CD2/03.flac",
		"Music/Other/Single/04.flac",
	})
}

// Tracks outside every registered library folder are not the watcher's to
// prune, even if an event names a path above them.
func TestWatcherIgnoresRowsOutsideLibraryFolders(t *testing.T) {
	f := newWatchFixture(t)
	stray := filepath.Join(f.base, "Stray", "x.flac")
	mustExec(t, libDB, insertTrackSQL, stray, "x")
	f.event(fsnotify.Remove, filepath.Join(f.base, "Stray"))
	if ch := f.flush(); ch.Removed != 0 {
		t.Fatalf("removed %d rows outside the library folders", ch.Removed)
	}
}
