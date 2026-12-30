//go:build windows

package backend

// Recursive library watching for Windows: one ReadDirectoryChangesW watch
// (bWatchSubtree) per library folder. Only the library folder's own handle
// is open, opened with FILE_SHARE_DELETE, so Explorer can rename, move or
// recycle any folder beneath it. fsnotify's Windows backend opens a handle
// per watched directory, and Windows refuses to rename a folder while a
// handle to any folder beneath it is open ("Access is denied"); fsnotify
// v1.10.1 keeps its own recursive mode switched off (enableRecurse is false
// outside its tests, so "<root>\..." becomes a NON-recursive watch whose
// event paths contain a literal "\...\").
//
// Events are delivered as fsnotify.Event values so the shared handler in
// watcher.go treats both backends alike. ReadDirectoryChangesW reports, per
// entry, a path relative to the watched folder and an action:
//
//	FILE_ACTION_ADDED            -> Create  (also: a folder moved in)
//	FILE_ACTION_REMOVED          -> Remove  (also: a folder moved out)
//	FILE_ACTION_MODIFIED         -> Write
//	FILE_ACTION_RENAMED_OLD_NAME -> Rename  (the old name)
//	FILE_ACTION_RENAMED_NEW_NAME -> Create  (the new name)
//
// It does not say whether the name is a file or a folder, and renaming or
// moving a folder reports only the folder, not what is inside it.

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"unsafe"

	"github.com/fsnotify/fsnotify"
	"golang.org/x/sys/windows"
)

func newLibraryWatcher() (libraryWatcher, error) { return newRecursiveWatcher(), nil }

// recursiveWatchBufSize is the notification buffer per library folder.
// 64 KiB is the most ReadDirectoryChangesW accepts for a folder on a
// network share. A burst that doesn't fit is reported by Windows as an
// overflow (an empty result or ERROR_NOTIFY_ENUM_DIR); the watcher turns
// that into a full rescan of the folder.
const recursiveWatchBufSize = 64 * 1024

const recursiveWatchMask = windows.FILE_NOTIFY_CHANGE_FILE_NAME |
	windows.FILE_NOTIFY_CHANGE_DIR_NAME |
	windows.FILE_NOTIFY_CHANGE_SIZE |
	windows.FILE_NOTIFY_CHANGE_LAST_WRITE

type recursiveWatcher struct {
	mu     sync.Mutex
	roots  map[string]*rootWatch // by pathKey
	closed bool
	events chan fsnotify.Event
	errs   chan error
}

type rootWatch struct {
	path   string
	handle windows.Handle
	ioDone windows.Handle // signalled when the pending read completes
	wake   windows.Handle // signalled to stop the reader
	stop   chan struct{}
	done   chan struct{}
	armed  chan struct{} // closed once the first read has been issued
	once   sync.Once
	// The kernel writes ov and buf while a read is pending. They live in
	// this heap object, which stays referenced until the reader has
	// finished (shutdown waits for it), and Go's heap does not move.
	ov  windows.Overlapped
	buf []byte
}

func newRecursiveWatcher() *recursiveWatcher {
	return &recursiveWatcher{
		roots:  map[string]*rootWatch{},
		events: make(chan fsnotify.Event, 256),
		errs:   make(chan error, 16),
	}
}

func (w *recursiveWatcher) Recursive() bool                    { return true }
func (w *recursiveWatcher) eventStream() <-chan fsnotify.Event { return w.events }
func (w *recursiveWatcher) errorStream() <-chan error          { return w.errs }

// Add starts a recursive watch on a library folder.
func (w *recursiveWatcher) Add(root string) error {
	root = filepath.Clean(root)
	st, err := os.Stat(root)
	if err != nil {
		return err
	}
	if !st.IsDir() {
		return fmt.Errorf("watch %s: not a folder", root)
	}
	key := pathKey(root)
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return fmt.Errorf("watch %s: watcher closed", root)
	}
	if _, ok := w.roots[key]; ok {
		return nil
	}
	rw, err := openRootWatch(root)
	if err != nil {
		return err
	}
	w.roots[key] = rw
	go w.read(rw)
	// Windows records changes from the first read on. Waiting for it means a
	// file created right after Add returns is reported.
	<-rw.armed
	return nil
}

// Remove stops the watch on a library folder.
func (w *recursiveWatcher) Remove(root string) error {
	key := pathKey(root)
	w.mu.Lock()
	rw, ok := w.roots[key]
	delete(w.roots, key)
	w.mu.Unlock()
	if !ok {
		return fmt.Errorf("%w: %s", fsnotify.ErrNonExistentWatch, root)
	}
	rw.shutdown()
	return nil
}

func (w *recursiveWatcher) WatchList() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := make([]string, 0, len(w.roots))
	for _, rw := range w.roots {
		out = append(out, rw.path)
	}
	return out
}

func (w *recursiveWatcher) Close() error {
	w.mu.Lock()
	w.closed = true
	roots := w.roots
	w.roots = map[string]*rootWatch{}
	w.mu.Unlock()
	for _, rw := range roots {
		rw.shutdown()
	}
	return nil
}

func openRootWatch(root string) (*rootWatch, error) {
	p, err := windows.UTF16PtrFromString(root)
	if err != nil {
		return nil, err
	}
	h, err := windows.CreateFile(p, windows.FILE_LIST_DIRECTORY,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OVERLAPPED, 0)
	if err != nil {
		return nil, &os.PathError{Op: "watch", Path: root, Err: err}
	}
	ioDone, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		windows.CloseHandle(h)
		return nil, os.NewSyscallError("CreateEvent", err)
	}
	wake, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		windows.CloseHandle(ioDone)
		windows.CloseHandle(h)
		return nil, os.NewSyscallError("CreateEvent", err)
	}
	return &rootWatch{
		path:   root,
		handle: h,
		ioDone: ioDone,
		wake:   wake,
		stop:   make(chan struct{}),
		done:   make(chan struct{}),
		armed:  make(chan struct{}),
		buf:    make([]byte, recursiveWatchBufSize),
	}, nil
}

// shutdown stops the reader, waits until the kernel has released the
// buffer, then closes the handles. Safe to call more than once.
func (rw *rootWatch) shutdown() {
	rw.once.Do(func() {
		close(rw.stop)
		windows.SetEvent(rw.wake)
		<-rw.done
		windows.CloseHandle(rw.handle)
		windows.CloseHandle(rw.ioDone)
		windows.CloseHandle(rw.wake)
	})
}

// read is the reader goroutine for one library folder.
func (w *recursiveWatcher) read(rw *rootWatch) {
	defer close(rw.done)
	for first := true; ; first = false {
		rw.ov = windows.Overlapped{HEvent: rw.ioDone}
		windows.ResetEvent(rw.ioDone)
		err := windows.ReadDirectoryChanges(rw.handle, &rw.buf[0], uint32(len(rw.buf)),
			true, recursiveWatchMask, nil, &rw.ov, 0)
		if first {
			close(rw.armed) // before lost, which needs the lock Add holds
		}
		if err != nil {
			// ERROR_ACCESS_DENIED: the folder itself was deleted (it is
			// delete-pending until this handle closes). Other errors: its
			// drive or share went away.
			w.lost(rw, err)
			return
		}
		which, werr := windows.WaitForMultipleObjects([]windows.Handle{rw.ioDone, rw.wake}, false, windows.INFINITE)
		if werr != nil || which != windows.WAIT_OBJECT_0 {
			// Stopping: cancel the read and wait for the kernel to finish
			// with buf and ov before returning.
			windows.CancelIoEx(rw.handle, &rw.ov)
			var n uint32
			windows.GetOverlappedResult(rw.handle, &rw.ov, &n, true)
			return
		}
		var n uint32
		err = windows.GetOverlappedResult(rw.handle, &rw.ov, &n, false)
		switch {
		case err == windows.ERROR_NOTIFY_ENUM_DIR || (err == nil && n == 0):
			// More changes than the buffer holds: they were dropped.
			if !w.sendErr(rw, &watchOverflowError{root: rw.path}) {
				return
			}
			continue
		case err == windows.ERROR_OPERATION_ABORTED:
			return
		case err != nil:
			w.lost(rw, err)
			return
		}
		// Renaming or moving the library folder itself is not reported, but
		// the handle follows the folder, so these events would carry paths
		// under a name that no longer exists. End the watch instead; the
		// rewatch loop re-adds the folder if it comes back under its name.
		if _, err := os.Stat(rw.path); os.IsNotExist(err) {
			w.lost(rw, err)
			return
		}
		ok := parseDirectoryChanges(rw.path, rw.buf[:n], func(ev fsnotify.Event) bool {
			if ev.Op&(fsnotify.Create|fsnotify.Write) != 0 {
				ev.Name = longPathUnder(rw.path, ev.Name)
			}
			return w.send(rw, ev)
		})
		if !ok {
			return
		}
	}
}

// lost ends a watch whose folder disappeared (deleted, renamed, drive or
// share gone); rewatchLoop re-adds it, with a catch-up rescan, once the
// folder is back.
func (w *recursiveWatcher) lost(rw *rootWatch, err error) {
	key := pathKey(rw.path)
	w.mu.Lock()
	if cur, ok := w.roots[key]; ok && cur == rw {
		delete(w.roots, key)
	}
	w.mu.Unlock()
	w.sendErr(rw, fmt.Errorf("watch on %s ended: %w", rw.path, err))
	go rw.shutdown() // closes the handles once read has returned
}

func (w *recursiveWatcher) send(rw *rootWatch, ev fsnotify.Event) bool {
	select {
	case w.events <- ev:
		return true
	case <-rw.stop:
		return false
	}
}

func (w *recursiveWatcher) sendErr(rw *rootWatch, err error) bool {
	select {
	case w.errs <- err:
		return true
	case <-rw.stop:
		return false
	}
}

// fileNotifyHeader is the size of FILE_NOTIFY_INFORMATION before FileName.
const fileNotifyHeader = 12

// parseDirectoryChanges decodes a ReadDirectoryChangesW result into events
// with absolute paths under root, stopping early if emit returns false.
// Malformed or truncated entries end the parse instead of reading past buf.
func parseDirectoryChanges(root string, buf []byte, emit func(fsnotify.Event) bool) bool {
	for off := 0; off+fileNotifyHeader <= len(buf); {
		info := (*windows.FileNotifyInformation)(unsafe.Pointer(&buf[off]))
		nameBytes := int(info.FileNameLength)
		if nameBytes%2 != 0 || off+fileNotifyHeader+nameBytes > len(buf) {
			return true
		}
		name := windows.UTF16ToString(unsafe.Slice(&info.FileName, nameBytes/2))
		var op fsnotify.Op
		switch info.Action {
		case windows.FILE_ACTION_ADDED, windows.FILE_ACTION_RENAMED_NEW_NAME:
			op = fsnotify.Create
		case windows.FILE_ACTION_REMOVED:
			op = fsnotify.Remove
		case windows.FILE_ACTION_MODIFIED:
			op = fsnotify.Write
		case windows.FILE_ACTION_RENAMED_OLD_NAME:
			op = fsnotify.Rename
		}
		if op != 0 && name != "" {
			if !emit(fsnotify.Event{Name: filepath.Join(root, name), Op: op}) {
				return false
			}
		}
		if info.NextEntryOffset == 0 {
			return true
		}
		off += int(info.NextEntryOffset)
	}
	return true
}

// longPathUnder expands 8.3 short components of p below root and keeps root
// spelled as it was configured. A library folder can itself be configured
// through a short name (C:\Users\RUNNER~1\Music); expanding that part too
// would give the event a path outside the library folder.
func longPathUnder(root, p string) string {
	longRoot, long := longPath(root), longPath(p)
	if len(long) <= len(longRoot) || !strings.EqualFold(long[:len(longRoot)], longRoot) {
		return p
	}
	return root + long[len(longRoot):]
}

// longPath expands 8.3 short components (ALBUM~1) of an existing path, which
// ReadDirectoryChangesW may report instead of the long name. Paths that no
// longer exist (removed, renamed away) can't be expanded and are returned
// unchanged.
func longPath(p string) string {
	if !strings.Contains(p, "~") {
		return p
	}
	u, err := windows.UTF16FromString(p)
	if err != nil {
		return p
	}
	buf := make([]uint16, windows.MAX_LONG_PATH)
	n, err := windows.GetLongPathName(&u[0], &buf[0], uint32(len(buf)))
	if err != nil || n == 0 || int(n) > len(buf) {
		return p
	}
	return windows.UTF16ToString(buf[:n])
}
