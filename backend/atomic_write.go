package backend

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"time"
)

// WriteFileAtomic replaces path with data so that any reader — including
// the next launch after a crash or power loss mid-write — sees either the
// complete old file or the complete new one, never a truncated mix.
//
// The data is written to a temporary file in the same directory, flushed
// to disk, and renamed over path. On any failure the temporary file is
// removed, the existing file is left exactly as it was, and the error is
// returned for the caller to report.
func WriteFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".*.tmp")
	if err != nil {
		return fmt.Errorf("create temp file for %s: %w", filepath.Base(path), err)
	}
	tmpPath := tmp.Name()
	installed := false
	defer func() {
		if !installed {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return fmt.Errorf("write %s: %w", filepath.Base(path), err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("flush %s: %w", filepath.Base(path), err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close %s: %w", filepath.Base(path), err)
	}
	if err := os.Chmod(tmpPath, perm); err != nil {
		return fmt.Errorf("set permissions on %s: %w", filepath.Base(path), err)
	}
	if err := renameReplacing(tmpPath, path); err != nil {
		return fmt.Errorf("replace %s: %w", filepath.Base(path), err)
	}
	installed = true
	syncDir(dir)
	return nil
}

// renameReplacing renames src over dst. On Windows a replace fails while
// another handle (an antivirus scan, a concurrent reader) briefly holds
// dst open, so a few short retries ride that out; a persistent failure is
// still returned.
func renameReplacing(src, dst string) error {
	var err error
	for attempt := 0; attempt < 5; attempt++ {
		if err = os.Rename(src, dst); err == nil {
			return nil
		}
		if runtime.GOOS != "windows" {
			return err
		}
		time.Sleep(time.Duration(attempt+1) * 15 * time.Millisecond)
	}
	return err
}

// syncDir flushes a directory entry so a completed rename survives power
// loss. Best effort: Windows cannot sync a directory handle, and a failure
// here does not undo the already-installed file.
func syncDir(dir string) {
	if runtime.GOOS == "windows" {
		return
	}
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
}
