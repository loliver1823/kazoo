//go:build !windows

package backend

// newLibraryWatcher outside Windows: fsnotify with one watch per directory.
// inotify and kqueue watches don't stop folders from being renamed or moved.
func newLibraryWatcher() (libraryWatcher, error) { return newDirWatcher() }
