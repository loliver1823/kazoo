package backend

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// isolatedHome points os.UserHomeDir at a fresh temp dir so nothing here
// can read or write the real ~/.spindle. Returns the app dir (~/.spindle).
func isolatedHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOME", home)
	t.Setenv("KAZOO_DEFAULT_MUSIC_DIR", filepath.Join(home, "Music"))
	dir, err := EnsureAppDir()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(dir, home) {
		t.Fatalf("app dir %q escaped the temp home %q", dir, home)
	}
	return dir
}

// tempLeftovers lists WriteFileAtomic temp files left in dir.
func tempLeftovers(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		// WriteFileAtomic stages ".<name>.tmp-<random>" beside the target.
		if strings.Contains(e.Name(), ".tmp") {
			out = append(out, e.Name())
		}
	}
	return out
}

// makeUnwritable makes replacing path fail with a permission error: a
// read-only file cannot be replaced on Windows, and a read-only directory
// cannot gain the temp file elsewhere. It returns false if this process
// can write regardless (root on POSIX).
func makeUnwritable(t *testing.T, path string) bool {
	t.Helper()
	if runtime.GOOS == "windows" {
		if err := os.Chmod(path, 0o444); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.Chmod(path, 0o644) })
		return true
	}
	dir := filepath.Dir(path)
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o755) })
	probe := filepath.Join(dir, ".probe")
	if f, err := os.Create(probe); err == nil {
		f.Close()
		os.Remove(probe)
		return false
	}
	return true
}

func TestWriteFileAtomicReplacesWholeFileAndCleansUp(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, []byte(`{"old":true,"padding":"`+strings.Repeat("x", 4096)+`"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := WriteFileAtomic(path, []byte(`{"new":true}`), 0o644); err != nil {
		t.Fatalf("WriteFileAtomic: %v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != `{"new":true}` {
		t.Fatalf("content = %q, want exactly the new bytes (no tail of the old file)", got)
	}
	if left := tempLeftovers(t, dir); len(left) != 0 {
		t.Fatalf("temp files left behind: %v", left)
	}
}

func TestWriteFileAtomicFailureLeavesTargetUntouched(t *testing.T) {
	// Disk-level failure at the final step: the target is a directory, so
	// nothing can be renamed over it. The error must surface and no temp
	// file may be left behind.
	dir := t.TempDir()
	target := filepath.Join(dir, "config.json")
	if err := os.MkdirAll(filepath.Join(target, "keep"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := WriteFileAtomic(target, []byte(`{}`), 0o644); err == nil {
		t.Fatal("WriteFileAtomic over a directory succeeded, want an error")
	}
	if info, err := os.Stat(filepath.Join(target, "keep")); err != nil || !info.IsDir() {
		t.Fatalf("target directory disturbed: %v", err)
	}
	if left := tempLeftovers(t, dir); len(left) != 0 {
		t.Fatalf("temp files left behind: %v", left)
	}

	// Failure at the first step: the directory does not exist.
	missing := filepath.Join(dir, "no-such-dir", "config.json")
	if err := WriteFileAtomic(missing, []byte(`{}`), 0o644); err == nil {
		t.Fatal("WriteFileAtomic into a missing directory succeeded, want an error")
	}
}

func TestSaveConfigSettingsSurvivesRestart(t *testing.T) {
	dir := isolatedHome(t)
	want := map[string]interface{}{
		"downloadPath":     filepath.Join(dir, "Music"),
		"filenameTemplate": "{title} - {artist}",
		"folderTemplate":   "{album_artist}/[{year}] {album}",
		"previewVolume":    float64(42),
	}
	if err := SaveConfigSettings(want); err != nil {
		t.Fatalf("SaveConfigSettings: %v", err)
	}
	// A fresh read from disk is what the next launch sees.
	got, err := LoadConfigSettings()
	if err != nil {
		t.Fatalf("LoadConfigSettings: %v", err)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("after restart %s = %v, want %v", k, got[k], v)
		}
	}
	if left := tempLeftovers(t, dir); len(left) != 0 {
		t.Fatalf("temp files left behind: %v", left)
	}
}

func writeConfig(t *testing.T, dir, content string) string {
	t.Helper()
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestSaveConfigSettingsUnencodableValueKeepsPreviousFile(t *testing.T) {
	dir := isolatedHome(t)
	const previous = `{"downloadPath":"kept","filenameTemplate":"{title}"}`
	path := writeConfig(t, dir, previous)

	err := SaveConfigSettings(map[string]interface{}{"downloadPath": "new", "previewVolume": math.NaN()})
	if err == nil {
		t.Fatal("SaveConfigSettings with a NaN value succeeded, want an error")
	}
	if got, _ := os.ReadFile(path); string(got) != previous {
		t.Fatalf("config.json changed after a failed save: %q", got)
	}
}

func TestSaveConfigSettingsRejectsNil(t *testing.T) {
	dir := isolatedHome(t)
	const previous = `{"downloadPath":"kept"}`
	path := writeConfig(t, dir, previous)
	if err := SaveConfigSettings(nil); err == nil {
		t.Fatal("SaveConfigSettings(nil) succeeded, want an error (it would write null)")
	}
	if got, _ := os.ReadFile(path); string(got) != previous {
		t.Fatalf("config.json changed: %q", got)
	}
}

func TestSaveConfigSettingsPermissionFailureKeepsPreviousFile(t *testing.T) {
	dir := isolatedHome(t)
	const previous = `{"downloadPath":"kept"}`
	path := writeConfig(t, dir, previous)
	if !makeUnwritable(t, path) {
		t.Skip("this process can write through read-only permissions (root)")
	}
	err := SaveConfigSettings(map[string]interface{}{"downloadPath": "new"})
	if err == nil {
		t.Fatal("SaveConfigSettings succeeded on an unwritable config, want an error")
	}
	if got, _ := os.ReadFile(path); string(got) != previous {
		t.Fatalf("config.json changed after a failed save: %q", got)
	}
	if left := tempLeftovers(t, dir); len(left) != 0 {
		t.Fatalf("temp files left behind: %v", left)
	}
}

func TestLoadConfigSettingsInvalidJSONIsAnErrorAndLeavesFile(t *testing.T) {
	dir := isolatedHome(t)
	const broken = `{"downloadPath": "half-writ`
	path := writeConfig(t, dir, broken)
	if _, err := LoadConfigSettings(); err == nil {
		t.Fatal("LoadConfigSettings on invalid JSON succeeded, want an error")
	}
	if got, _ := os.ReadFile(path); string(got) != broken {
		t.Fatalf("loading rewrote the broken file: %q", got)
	}
}

func TestSanitizePersistedConfigSettingsRewritesAtomically(t *testing.T) {
	// The startup sanitizer rewrites config.json too; it must go through
	// the same atomic writer and produce valid JSON.
	dir := isolatedHome(t)
	path := writeConfig(t, dir, `{"downloader":"bogus","filenameTemplate":"{artist} - {title}"}`)
	if err := SanitizePersistedConfigSettings(); err != nil {
		t.Fatalf("SanitizePersistedConfigSettings: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]interface{}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("rewritten config is not valid JSON: %v", err)
	}
	if got["downloader"] != "auto" {
		t.Fatalf("downloader = %v, want sanitized to auto", got["downloader"])
	}
	if left := tempLeftovers(t, dir); len(left) != 0 {
		t.Fatalf("temp files left behind: %v", left)
	}
}
