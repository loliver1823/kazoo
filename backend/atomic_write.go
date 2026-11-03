package backend

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"time"
)

// AtomicWriteOptions tunes WriteFileAtomic.
type AtomicWriteOptions struct {
	// BackupPath, when set, receives the file being replaced, so the previous
	// good copy survives a later bad write or a damaged primary file.
	BackupPath string
}

// atomicWriteHooks lets tests interrupt a write at a precise point. Nil in
// production.
var atomicWriteHooks struct {
	// afterTempSynced runs once the temporary file is fully written and
	// synced, before anything replaces the destination. A non-nil error
	// aborts the write as if the process had failed at that moment.
	afterTempSynced func(tmpPath string) error
}

// WriteFileAtomic replaces path with data so that a reader only ever sees
// the old complete file or the new complete file, never a partial one:
// write a temporary sibling, fsync it, then rename it over the destination
// (and fsync the directory where the platform supports it).
//
// Every failure is returned. On failure the destination is left untouched
// and the temporary file is removed.
// opts is optional; at most one is used. (Settings and fonts call it with
// none; the queue passes a BackupPath.)
func WriteFileAtomic(path string, data []byte, perm os.FileMode, optional ...AtomicWriteOptions) error {
	var opts AtomicWriteOptions
	if len(optional) > 0 {
		opts = optional[0]
	}
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("create temporary file: %w", err)
	}
	tmpPath := tmp.Name()
	committed := false
	defer func() {
		if !committed {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return fmt.Errorf("write temporary file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("sync temporary file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temporary file: %w", err)
	}
	if err := os.Chmod(tmpPath, perm); err != nil {
		return fmt.Errorf("set file mode: %w", err)
	}
	if hook := atomicWriteHooks.afterTempSynced; hook != nil {
		if err := hook(tmpPath); err != nil {
			return err
		}
	}

	if opts.BackupPath != "" {
		// Rotate the current file into the backup slot. A crash between the
		// two renames leaves no primary but a complete backup, which is what
		// recovery reads; it never leaves a half-written primary.
		if err := renameReplacing(path, opts.BackupPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("keep previous copy: %w", err)
		}
	}
	if err := renameReplacing(tmpPath, path); err != nil {
		return fmt.Errorf("replace %s: %w", filepath.Base(path), err)
	}
	committed = true
	syncDir(dir)
	return nil
}

// renameReplacing renames src over dst. Windows refuses to replace a file
// that another process (indexer, antivirus, sync client) has open for a
// moment, so transient sharing failures are retried briefly.
func renameReplacing(src, dst string) error {
	var err error
	for attempt := 0; attempt < 5; attempt++ {
		if err = os.Rename(src, dst); err == nil {
			return nil
		}
		if errors.Is(err, os.ErrNotExist) || runtime.GOOS != "windows" {
			return err
		}
		time.Sleep(time.Duration(attempt+1) * 15 * time.Millisecond)
	}
	return err
}

// syncDir makes a completed rename durable. Directory handles cannot be
// fsynced on Windows, where NTFS journals the rename itself.
func syncDir(dir string) {
	if runtime.GOOS == "windows" {
		return
	}
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		d.Close()
	}
}
