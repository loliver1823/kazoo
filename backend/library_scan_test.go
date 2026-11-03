package backend

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// writeFakeTrack creates a small file with an audio extension. The scanner
// indexes it by file name (its tags can't be read), which is all these
// tests need.
func writeFakeTrack(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("not really audio"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func trackCount(t *testing.T) int {
	t.Helper()
	return mustCount(t, libDB, "SELECT COUNT(*) FROM tracks")
}

func folderCount(t *testing.T) int {
	t.Helper()
	return mustCount(t, libDB, "SELECT COUNT(*) FROM library_folders")
}

// failListing makes walkLibraryDir report a listing failure for dir, the
// way filepath.WalkDir does when ReadDir fails: the directory is visited,
// then reported again with the error.
func failListing(t *testing.T, dir string, cause error) {
	t.Helper()
	prev := walkLibraryDir
	walkLibraryDir = func(root string, fn fs.WalkDirFunc) error {
		return filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err == nil && d != nil && d.IsDir() && samePath(p, dir) {
				if r := fn(p, d, nil); r != nil {
					return r
				}
				return fn(p, d, cause)
			}
			return fn(p, d, err)
		})
	}
	t.Cleanup(func() { walkLibraryDir = prev })
}

func TestScanLibraryFolderRejectsInvalidRoot(t *testing.T) {
	openTestLibrary(t)
	base := t.TempDir()
	file := filepath.Join(base, "notes.txt")
	os.WriteFile(file, []byte("x"), 0o644)
	for name, root := range map[string]string{
		"missing": filepath.Join(base, "does-not-exist"),
		"a file":  file,
		"empty":   "  ",
	} {
		t.Run(name, func(t *testing.T) {
			res, err := ScanLibraryFolder(root, false, nil)
			if err == nil {
				t.Fatalf("ScanLibraryFolder(%q) = %+v, nil; want an error", root, res)
			}
			if n := folderCount(t); n != 0 {
				t.Fatalf("an unscannable folder was registered (%d rows)", n)
			}
		})
	}
}

// The root itself failing to list is not "an empty folder": the scan fails
// and nothing is registered or pruned.
func TestScanLibraryFolderUnreadableRootFails(t *testing.T) {
	openTestLibrary(t)
	root := filepath.Join(t.TempDir(), "Music")
	writeFakeTrack(t, filepath.Join(root, "a.flac"))
	failListing(t, root, fs.ErrPermission)
	if _, err := ScanLibraryFolder(root, false, nil); err == nil || !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("err = %v, want the listing failure", err)
	}
	if folderCount(t) != 0 || trackCount(t) != 0 {
		t.Fatal("a failed scan recorded a folder or tracks")
	}
}

func TestScanLibraryFolderRegistersAfterValidScan(t *testing.T) {
	openTestLibrary(t)
	root := filepath.Join(t.TempDir(), "Music")
	writeFakeTrack(t, filepath.Join(root, "Artist", "Album", "01.flac"))
	writeFakeTrack(t, filepath.Join(root, "Artist", "Album", "02.mp3"))
	res, err := ScanLibraryFolder(root, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.Added != 2 || res.Total != 2 || res.ErrorCount != 0 || len(res.Errors) != 0 {
		t.Fatalf("result = %+v", res)
	}
	folders, err := GetLibraryFolders()
	if err != nil || len(folders) != 1 || !samePath(folders[0].Path, root) || folders[0].TrackCount != 2 {
		t.Fatalf("folders = %+v, %v", folders, err)
	}
}

// An unreadable subfolder doesn't abort the scan, is reported, and the
// tracks indexed beneath it are kept: their absence can't be confirmed.
func TestScanLibraryFolderReportsUnreadableSubfolder(t *testing.T) {
	openTestLibrary(t)
	root := filepath.Join(t.TempDir(), "Music")
	good := filepath.Join(root, "Good", "01.flac")
	locked := filepath.Join(root, "Locked")
	hidden := filepath.Join(locked, "01.flac")
	writeFakeTrack(t, good)
	writeFakeTrack(t, hidden)
	if res, err := ScanLibraryFolder(root, false, nil); err != nil || res.Added != 2 {
		t.Fatalf("initial scan = %+v, %v", res, err)
	}

	// The file under the locked folder is gone from disk, but the folder
	// can't be listed — exactly when a prune would wrongly drop live rows
	// (an offline share, a permissions hiccup).
	os.Remove(hidden)
	failListing(t, locked, fs.ErrPermission)
	writeFakeTrack(t, filepath.Join(root, "Good", "02.flac"))

	res, err := ScanLibraryFolder(root, false, nil)
	if err != nil {
		t.Fatalf("a subfolder listing failure must not fail the scan: %v", err)
	}
	if res.ErrorCount != 1 || len(res.Errors) != 1 || !strings.Contains(res.Errors[0], "Locked") {
		t.Fatalf("errors = %d %v, want the locked folder reported", res.ErrorCount, res.Errors)
	}
	if res.Added != 1 || res.Removed != 0 {
		t.Fatalf("result = %+v, want 1 added and nothing removed", res)
	}
	if n := mustCount(t, libDB, "SELECT COUNT(*) FROM tracks WHERE path = ?", hidden); n != 1 {
		t.Fatal("a track under an unreadable folder was pruned")
	}
}

// Real permissions, where the platform has them.
func TestScanLibraryFolderRealPermissionDenied(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permission bits")
	}
	if os.Geteuid() == 0 {
		t.Skip("root ignores permission bits")
	}
	openTestLibrary(t)
	root := filepath.Join(t.TempDir(), "Music")
	writeFakeTrack(t, filepath.Join(root, "Good", "01.flac"))
	locked := filepath.Join(root, "Locked")
	writeFakeTrack(t, filepath.Join(locked, "01.flac"))
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(locked, 0o755) })
	res, err := ScanLibraryFolder(root, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.Added != 1 || res.ErrorCount != 1 {
		t.Fatalf("result = %+v, want 1 added and the locked folder reported", res)
	}
}

func TestScanResultErrorsAreBounded(t *testing.T) {
	var r ScanResult
	for i := 0; i < maxScanErrors+5; i++ {
		r.noteError("problem %d", i)
	}
	var agg ScanResult
	agg.noteError("first")
	agg.merge(r)
	if agg.ErrorCount != maxScanErrors+6 || len(agg.Errors) != maxScanErrors || agg.Errors[0] != "first" {
		t.Fatalf("ErrorCount=%d len=%d first=%q", agg.ErrorCount, len(agg.Errors), agg.Errors[0])
	}
}

// One unavailable folder is reported without stopping the rest or wiping
// its entries; when every folder is unavailable the rescan fails.
func TestRescanAllFoldersReportsUnavailableFolder(t *testing.T) {
	openTestLibrary(t)
	base := t.TempDir()
	music := filepath.Join(base, "Music")
	share := filepath.Join(base, "Share")
	writeFakeTrack(t, filepath.Join(music, "a.flac"))
	writeFakeTrack(t, filepath.Join(share, "b.flac"))
	for _, root := range []string{music, share} {
		if _, err := ScanLibraryFolder(root, false, nil); err != nil {
			t.Fatal(err)
		}
	}
	// The share goes offline.
	offline := share + ".offline"
	if err := os.Rename(share, offline); err != nil {
		t.Fatal(err)
	}
	writeFakeTrack(t, filepath.Join(music, "c.flac"))
	mustExec(t, libDB, "PRAGMA user_version = 7") // a forced re-parse is due

	res, err := RescanAllFolders(nil)
	if err != nil {
		t.Fatalf("one unavailable folder failed the whole rescan: %v", err)
	}
	if res.Added != 1 || res.ErrorCount != 1 || !strings.Contains(res.Errors[0], "Share") {
		t.Fatalf("result = %+v", res)
	}
	if n := mustCount(t, libDB, "SELECT COUNT(*) FROM tracks WHERE path = ?", filepath.Join(share, "b.flac")); n != 1 {
		t.Fatal("the offline folder's tracks were pruned")
	}
	if v := mustCount(t, libDB, "PRAGMA user_version"); v != 7 {
		t.Fatalf("user_version = %d: the forced re-parse was marked done without reaching every folder", v)
	}

	// Everything offline: a failure, not an empty success.
	if err := os.Rename(music, music+".offline"); err != nil {
		t.Fatal(err)
	}
	if _, err := RescanAllFolders(nil); err == nil {
		t.Fatal("rescan with every folder unavailable reported success")
	}

	// Back online: the forced pass completes and is recorded.
	os.Rename(music+".offline", music)
	os.Rename(offline, share)
	if res, err := RescanAllFolders(nil); err != nil || res.ErrorCount != 0 {
		t.Fatalf("rescan = %+v, %v", res, err)
	}
	if v := mustCount(t, libDB, "PRAGMA user_version"); v != roleSchemaVersion {
		t.Fatalf("user_version = %d, want %d", v, roleSchemaVersion)
	}
}
