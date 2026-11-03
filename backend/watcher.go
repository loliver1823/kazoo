package backend

// Real-time library watching (Plex-style "update automatically"). Native OS
// file events — no polling. Events are debounced so a download writing in
// chunks triggers exactly one scan, and only the touched directories are
// scanned — never the whole library.
//
// Two watch backends (see newLibraryWatcher):
//   - Windows: ONE recursive ReadDirectoryChangesW watch per library folder
//     (watch_windows.go). Only the library folder's own handle is held, so
//     Explorer can still rename, move or recycle any folder inside it. One
//     handle per subdirectory (fsnotify's model) makes Windows refuse to
//     rename a folder while any of its subfolders is watched.
//   - Elsewhere: fsnotify with one watch per directory, added as directories
//     appear. inotify/kqueue watches don't block renames.
//
// A removal or rename names only the top of what moved: deleting or
// renaming an album folder produces one event for the folder, none for the
// tracks (or disc subfolders) inside it. So a removed/renamed path is
// recorded as a "gone" prefix and every indexed track at or beneath it is
// re-verified, not just the files directly inside its parent. The new name
// of a renamed or moved-in folder arrives as a Create and is scanned whole.
// When the OS drops notifications (buffer overflow on a huge burst), the
// affected library folder is rescanned in full.

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
)

type WatchChange struct {
	Added   int `json:"added"`
	Updated int `json:"updated"`
	Removed int `json:"removed"`
}

var (
	watcherMu  sync.Mutex
	watcher    libraryWatcher
	watchDirty = map[string]struct{}{} // directories to rescan (direct children)
	// watchGone holds removed or renamed-away paths: every indexed track at
	// or beneath one is re-verified on disk.
	watchGone = map[string]struct{}{}
	// watchRescan holds library folders whose notifications were lost
	// (overflow): they get a full incremental scan.
	watchRescan   = map[string]struct{}{}
	watchKick     = make(chan struct{}, 1)
	watchOnChange func(WatchChange)
)

// watchSet is the part of a watch backend the event handler uses; an
// interface so tests can drive the handler without OS events.
type watchSet interface {
	Add(name string) error
	Remove(name string) error
	WatchList() []string
	// Recursive reports whether one watch covers a whole tree (Windows)
	// rather than a single directory.
	Recursive() bool
}

// libraryWatcher is an OS watch backend: a watch set plus its streams.
type libraryWatcher interface {
	watchSet
	eventStream() <-chan fsnotify.Event
	errorStream() <-chan error
	Close() error
}

// watchOverflowError reports that the OS dropped change notifications for
// a watched library folder (its buffer overflowed during a burst); the
// folder has to be rescanned to catch up.
type watchOverflowError struct{ root string }

func (e *watchOverflowError) Error() string {
	return "change notifications overflowed under " + e.root
}

// dirWatcher is the per-directory backend: plain fsnotify.
type dirWatcher struct{ w *fsnotify.Watcher }

func newDirWatcher() (*dirWatcher, error) {
	w, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, err
	}
	return &dirWatcher{w: w}, nil
}

func (d *dirWatcher) Add(p string) error                 { return d.w.Add(p) }
func (d *dirWatcher) Remove(p string) error              { return d.w.Remove(p) }
func (d *dirWatcher) WatchList() []string                { return d.w.WatchList() }
func (d *dirWatcher) Recursive() bool                    { return false }
func (d *dirWatcher) eventStream() <-chan fsnotify.Event { return d.w.Events }
func (d *dirWatcher) errorStream() <-chan error          { return d.w.Errors }
func (d *dirWatcher) Close() error                       { return d.w.Close() }

// pruneStat is os.Stat; a variable so tests can simulate transient access
// failures (a locked file, a share that stops answering) on any platform.
var pruneStat = os.Stat

// StartLibraryWatcher begins watching all library folders and reports batched
// changes through onChange. Safe to call once at startup; no-ops thereafter.
func StartLibraryWatcher(onChange func(WatchChange)) error {
	watcherMu.Lock()
	if watcher != nil {
		watcherMu.Unlock()
		return nil
	}
	w, err := newLibraryWatcher()
	if err != nil {
		watcherMu.Unlock()
		return err
	}
	watcher = w
	watchOnChange = onChange
	watcherMu.Unlock()
	go watchEventLoop(w)
	go watchScanLoop()
	go RefreshLibraryWatcher()
	if w.Recursive() {
		go rewatchLoop(w)
	}
	return nil
}

// RefreshLibraryWatcher rebuilds the watch set from the current library
// folders. Called after scans and folder add/remove so coverage tracks the
// library exactly.
func RefreshLibraryWatcher() {
	watcherMu.Lock()
	w := watcher
	watcherMu.Unlock()
	if w == nil {
		return
	}
	refreshWatches(w)
}

func refreshWatches(w watchSet) {
	if w.Recursive() {
		refreshRecursiveWatches(w)
		Dbgf("watcher: %d recursive watches\n", len(w.WatchList()))
		return
	}
	for _, p := range w.WatchList() {
		w.Remove(p)
	}
	folders, err := GetLibraryFolders()
	if err != nil {
		Dbgf("watcher: folders err: %v\n", err)
		return
	}
	added := 0
	for _, f := range folders {
		filepath.WalkDir(f.Path, func(p string, d fs.DirEntry, err error) error {
			if err == nil && d.IsDir() {
				if aerr := w.Add(p); aerr != nil {
					Dbgf("watcher: add %s failed: %v\n", p, aerr)
				} else {
					added++
				}
			}
			return nil
		})
	}
	Dbgf("watcher: watching %d dirs across %d folders\n", added, len(folders))
}

// refreshRecursiveWatches makes the watch set exactly one recursive watch
// per library folder (a folder nested inside another is covered by the
// outer one), changing only what differs so existing watches keep running
// without a gap. Returns the folders it started watching.
func refreshRecursiveWatches(w watchSet) []string {
	paths, err := libraryFolderPaths()
	if err != nil {
		Dbgf("watcher: folders err: %v\n", err)
		return nil
	}
	want := map[string]string{}
	for _, p := range paths {
		if strings.TrimSpace(p) == "" {
			continue
		}
		nested := false
		for _, other := range paths {
			if strings.TrimSpace(other) != "" && !samePath(other, p) && pathWithin(other, p) {
				nested = true
				break
			}
		}
		if !nested {
			want[pathKey(p)] = p
		}
	}
	have := map[string]bool{}
	for _, p := range w.WatchList() {
		k := pathKey(p)
		if _, ok := want[k]; !ok {
			w.Remove(p)
			continue
		}
		have[k] = true
	}
	var added []string
	for k, p := range want {
		if have[k] {
			continue
		}
		if err := w.Add(p); err != nil {
			continue // unavailable right now (unplugged drive, offline share)
		}
		added = append(added, p)
	}
	return added
}

// rewatchInterval is how often the recursive backend retries library
// folders whose watch ended (unplugged drive, offline share, folder renamed
// away and back).
const rewatchInterval = 30 * time.Second

// rewatchLoop re-adds library folders whose recursive watch ended once they
// are reachable again, and rescans each so changes made while it was
// unwatched are picked up.
func rewatchLoop(w watchSet) {
	for range time.Tick(rewatchInterval) {
		for _, root := range refreshRecursiveWatches(w) {
			Dbgf("watcher: %s is watched again — rescanning it\n", root)
			rescanAdd(root)
		}
	}
}

func watchEventLoop(w libraryWatcher) {
	for {
		select {
		case ev, ok := <-w.eventStream():
			if !ok {
				return
			}
			Dbgf("watcher: event %s %s\n", ev.Op, ev.Name)
			handleWatchEvent(w, ev)
		case err, ok := <-w.errorStream():
			if !ok {
				return
			}
			handleWatchError(err)
		}
	}
}

// handleWatchError turns lost notifications into a full rescan of the
// folders they came from; anything else is only logged.
func handleWatchError(err error) {
	var ov *watchOverflowError
	switch {
	case errors.As(err, &ov):
		Dbgf("watcher: %v — rescanning it\n", err)
		rescanAdd(ov.root)
	case errors.Is(err, fsnotify.ErrEventOverflow):
		// The per-directory backends don't say where events were lost.
		Dbgf("watcher: %v — rescanning every library folder\n", err)
		roots, rerr := libraryFolderPaths()
		if rerr != nil {
			Dbgf("watcher: folders err: %v\n", rerr)
			return
		}
		for _, r := range roots {
			rescanAdd(r)
		}
	default:
		Dbgf("watcher: %v\n", err)
	}
}

func handleWatchEvent(w watchSet, ev fsnotify.Event) {
	p := ev.Name
	if ev.Op.Has(fsnotify.Create) {
		if st, err := os.Stat(p); err == nil && st.IsDir() {
			// New directory (a freshly copied album, the new name of a
			// renamed one, or a folder moved in) — scan everything already
			// inside it. A move reports only the folder itself, never its
			// contents. Per-directory backends must also watch each
			// subfolder; a recursive watch already covers them.
			recursive := w.Recursive()
			filepath.WalkDir(p, func(sub string, d fs.DirEntry, err error) error {
				if err == nil && d.IsDir() {
					if !recursive {
						w.Add(sub)
					}
					dirtyAdd(sub)
				}
				return nil
			})
			return
		}
	}
	// Removals/renames can't be stat'ed and carry no reliable extension info
	// for dirs — a directory rename shows up with its old name only, and the
	// OS doesn't say whether the name was a file or a folder. Re-verify
	// every track indexed at or beneath it (a file, an album, or an artist
	// with nested albums). Per-directory backends also drop the watches at
	// or under it; a recursive watch has none there to drop.
	if ev.Op.Has(fsnotify.Remove) || ev.Op.Has(fsnotify.Rename) {
		if !w.Recursive() {
			unwatchTree(w, p)
		}
		goneAdd(p)
		return
	}
	if audioExts[strings.ToLower(filepath.Ext(p))] {
		dirtyAdd(filepath.Dir(p))
	}
}

// unwatchTree removes the watches on p and every watched directory beneath
// it; their paths no longer exist under those names.
func unwatchTree(w watchSet, p string) {
	for _, wp := range w.WatchList() {
		if pathWithin(p, wp) {
			w.Remove(wp)
		}
	}
}

func dirtyAdd(dir string) {
	watcherMu.Lock()
	watchDirty[dir] = struct{}{}
	watcherMu.Unlock()
	kickWatchScan()
}

func goneAdd(p string) {
	watcherMu.Lock()
	watchGone[p] = struct{}{}
	watcherMu.Unlock()
	kickWatchScan()
}

func rescanAdd(root string) {
	watcherMu.Lock()
	watchRescan[root] = struct{}{}
	watcherMu.Unlock()
	kickWatchScan()
}

func kickWatchScan() {
	select {
	case watchKick <- struct{}{}:
	default:
	}
}

// watchBatch is one debounced batch of pending work.
type watchBatch struct {
	dirs, gone, rescan []string
}

func (b watchBatch) empty() bool {
	return len(b.dirs) == 0 && len(b.gone) == 0 && len(b.rescan) == 0
}

// takeWatchBatch empties the pending dirty, gone and rescan sets.
func takeWatchBatch() watchBatch {
	watcherMu.Lock()
	defer watcherMu.Unlock()
	var b watchBatch
	for d := range watchDirty {
		b.dirs = append(b.dirs, d)
	}
	for g := range watchGone {
		b.gone = append(b.gone, g)
	}
	for r := range watchRescan {
		b.rescan = append(b.rescan, r)
	}
	watchDirty = map[string]struct{}{}
	watchGone = map[string]struct{}{}
	watchRescan = map[string]struct{}{}
	return b
}

// watchScanLoop debounces event bursts, then scans only the dirty directories.
func watchScanLoop() {
	for range watchKick {
		for {
			// Let writes settle (downloads/copies arrive in chunks).
			time.Sleep(2 * time.Second)
			b := takeWatchBatch()
			watcherMu.Lock()
			cb := watchOnChange
			watcherMu.Unlock()
			if b.empty() {
				break
			}
			ch := scanWatchBatch(b)
			Dbgf("watcher: scanned %d dirs, %d gone paths, %d full rescans → +%d ~%d -%d\n",
				len(b.dirs), len(b.gone), len(b.rescan), ch.Added, ch.Updated, ch.Removed)
			if cb != nil && (ch.Added+ch.Updated+ch.Removed) > 0 {
				cb(ch)
			}
			watcherMu.Lock()
			more := len(watchDirty) > 0 || len(watchGone) > 0 || len(watchRescan) > 0
			watcherMu.Unlock()
			if !more {
				break
			}
		}
	}
}

// scanWatchBatch runs one batch: full rescans of folders whose
// notifications were lost, then the targeted directory/gone-path work.
func scanWatchBatch(b watchBatch) WatchChange {
	var ch WatchChange
	for _, root := range b.rescan {
		// The same incremental scan a manual rescan does: new files are
		// added, changed ones re-read, and only confirmed-missing files
		// pruned (never when the folder itself is unavailable).
		res, err := ScanLibraryFolder(root, false, nil)
		if err != nil {
			Dbgf("watcher: rescan %s failed: %v\n", root, err)
			continue
		}
		ch.Added += res.Added
		ch.Updated += res.Updated
		ch.Removed += res.Removed
	}
	t := scanWatchedChanges(b.dirs, b.gone)
	ch.Added += t.Added
	ch.Updated += t.Updated
	ch.Removed += t.Removed
	return ch
}

// scanWatchedChanges upserts the audio files directly inside each dirty
// directory, then prunes rows whose files are confirmed gone: rows directly
// inside a dirty directory, and rows at or beneath any gone path.
func scanWatchedChanges(dirs, gone []string) WatchChange {
	var ch WatchChange
	if libDB == nil {
		return ch
	}
	stmt, err := libDB.Prepare(trackUpsertSQL)
	if err != nil {
		return ch
	}
	defer stmt.Close()
	now := time.Now().Unix()
	var listed []string // dirty dirs whose direct children are known
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			if os.IsNotExist(err) {
				// The directory itself went away: everything beneath it
				// needs re-verifying, not only its direct children.
				gone = append(gone, dir)
			}
			// Any other error is transient as far as we know: leave its
			// rows alone until a later event or scan can see the folder.
			continue
		}
		listed = append(listed, dir)
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			p := filepath.Join(dir, e.Name())
			if !audioExts[strings.ToLower(filepath.Ext(p))] {
				continue
			}
			switch upsertTrackFile(stmt, p, now, false) {
			case fileAdded:
				ch.Added++
			case fileUpdated:
				ch.Updated++
			}
		}
	}
	n, err := pruneWatchedRows(listed, gone)
	if err != nil {
		Dbgf("watcher: prune failed: %v\n", err)
	}
	ch.Removed = n
	return ch
}

// pruneWatchedRows deletes indexed tracks whose files are confirmed missing
// among (a) the direct children of the listed directories and (b) every
// track at or beneath a gone path. A row is kept when its file can't be
// stat'ed for any reason other than "does not exist" (a lock, a share that
// stops answering), when it isn't inside a registered library folder, or
// when its library folder itself is unavailable — an unplugged drive or
// offline share reports every file as missing and must not empty the
// library. Deletion is one transaction; the AUD-007 cascades take each
// track's dependent rows with it.
func pruneWatchedRows(listed, gone []string) (int, error) {
	if len(listed) == 0 && len(gone) == 0 {
		return 0, nil
	}
	roots, err := libraryFolderPaths()
	if err != nil {
		return 0, err
	}
	rootKeys := make([]string, 0, len(roots))
	for _, r := range roots {
		if strings.TrimSpace(r) != "" {
			rootKeys = append(rootKeys, pathKey(r))
		}
	}
	listedKeys := map[string]bool{}
	for _, d := range listed {
		listedKeys[pathKey(d)] = true
	}
	var goneKeys []string
	for _, g := range gone {
		if strings.TrimSpace(g) != "" {
			goneKeys = append(goneKeys, pathKey(g))
		}
	}

	rows, err := libDB.Query("SELECT id, path FROM tracks")
	if err != nil {
		return 0, err
	}
	var cands []trackPathRow
	var candRoots []string
	for rows.Next() {
		var r trackPathRow
		if err := rows.Scan(&r.id, &r.path); err != nil {
			rows.Close()
			return 0, err
		}
		if strings.TrimSpace(r.path) == "" {
			continue
		}
		k := pathKey(r.path)
		hit := listedKeys[pathKey(filepath.Dir(r.path))]
		for _, g := range goneKeys {
			if hit {
				break
			}
			hit = keyWithin(g, k)
		}
		if !hit {
			continue
		}
		root := ""
		for _, rk := range rootKeys {
			if keyWithin(rk, k) && len(rk) > len(root) {
				root = rk
			}
		}
		if root == "" {
			continue // not inside any library folder: not the watcher's to prune
		}
		cands = append(cands, r)
		candRoots = append(candRoots, root)
	}
	rerr := rows.Err()
	rows.Close()
	if rerr != nil {
		return 0, rerr
	}

	available := map[string]bool{}
	var del []int64
	for i, c := range cands {
		rk := candRoots[i]
		ok, seen := available[rk]
		if !seen {
			ok = rootAvailable(roots, rk)
			available[rk] = ok
		}
		if !ok {
			continue
		}
		if _, err := pruneStat(c.path); os.IsNotExist(err) {
			del = append(del, c.id)
		}
	}
	return deleteTrackRows(del)
}

// rootAvailable reports whether the registered root with the given key is
// currently present as a directory.
func rootAvailable(roots []string, key string) bool {
	for _, r := range roots {
		if pathKey(r) != key {
			continue
		}
		st, err := pruneStat(r)
		return err == nil && st.IsDir()
	}
	return false
}
