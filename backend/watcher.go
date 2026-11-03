package backend

// Real-time library watching (Plex-style "update automatically"). fsnotify
// gives native OS file events — no polling. Watches cover every directory
// under every library folder; events are debounced so a download writing in
// chunks triggers exactly one scan, and only the touched directories are
// scanned — never the whole library.
//
// A removal or rename names only the top of what moved: deleting or
// renaming an album folder produces one event for the folder, none for the
// tracks (or disc subfolders) inside it. So a removed/renamed path is
// recorded as a "gone" prefix and every indexed track at or beneath it is
// re-verified, not just the files directly inside its parent. The new name
// of a renamed or moved-in folder arrives as a Create and is scanned whole.

import (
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
	watcher    *fsnotify.Watcher
	watchDirty = map[string]struct{}{} // directories to rescan (direct children)
	// watchGone holds removed or renamed-away paths: every indexed track at
	// or beneath one is re-verified on disk.
	watchGone     = map[string]struct{}{}
	watchKick     = make(chan struct{}, 1)
	watchOnChange func(WatchChange)
)

// watchSet is the part of *fsnotify.Watcher the event handler uses; an
// interface so tests can drive the handler without OS events.
type watchSet interface {
	Add(name string) error
	Remove(name string) error
	WatchList() []string
}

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
	w, err := fsnotify.NewWatcher()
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

func watchEventLoop(w *fsnotify.Watcher) {
	for {
		select {
		case ev, ok := <-w.Events:
			if !ok {
				return
			}
			Dbgf("watcher: event %s %s\n", ev.Op, ev.Name)
			handleWatchEvent(w, ev)
		case _, ok := <-w.Errors:
			if !ok {
				return
			}
		}
	}
}

func handleWatchEvent(w watchSet, ev fsnotify.Event) {
	p := ev.Name
	if ev.Op.Has(fsnotify.Create) {
		if st, err := os.Stat(p); err == nil && st.IsDir() {
			// New directory (a freshly copied album, the new name of a
			// renamed one, or a folder moved in) — watch the whole subtree
			// and scan everything already inside it.
			filepath.WalkDir(p, func(sub string, d fs.DirEntry, err error) error {
				if err == nil && d.IsDir() {
					w.Add(sub)
					dirtyAdd(sub)
				}
				return nil
			})
			return
		}
	}
	// Removals/renames can't be stat'ed and carry no reliable extension info
	// for dirs — a directory rename shows up with its old name only. Drop
	// any watches at or under it and re-verify every track indexed beneath
	// it (a file, an album, or an artist with nested albums).
	if ev.Op.Has(fsnotify.Remove) || ev.Op.Has(fsnotify.Rename) {
		unwatchTree(w, p)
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

func kickWatchScan() {
	select {
	case watchKick <- struct{}{}:
	default:
	}
}

// takeWatchBatch empties the pending dirty and gone sets.
func takeWatchBatch() (dirs, gone []string) {
	watcherMu.Lock()
	defer watcherMu.Unlock()
	for d := range watchDirty {
		dirs = append(dirs, d)
	}
	for g := range watchGone {
		gone = append(gone, g)
	}
	watchDirty = map[string]struct{}{}
	watchGone = map[string]struct{}{}
	return dirs, gone
}

// watchScanLoop debounces event bursts, then scans only the dirty directories.
func watchScanLoop() {
	for range watchKick {
		for {
			// Let writes settle (downloads/copies arrive in chunks).
			time.Sleep(2 * time.Second)
			dirs, gone := takeWatchBatch()
			watcherMu.Lock()
			cb := watchOnChange
			watcherMu.Unlock()
			if len(dirs) == 0 && len(gone) == 0 {
				break
			}
			ch := scanWatchedChanges(dirs, gone)
			Dbgf("watcher: scanned %d dirs, %d gone paths → +%d ~%d -%d\n", len(dirs), len(gone), ch.Added, ch.Updated, ch.Removed)
			if cb != nil && (ch.Added+ch.Updated+ch.Removed) > 0 {
				cb(ch)
			}
			watcherMu.Lock()
			more := len(watchDirty) > 0 || len(watchGone) > 0
			watcherMu.Unlock()
			if !more {
				break
			}
		}
	}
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
