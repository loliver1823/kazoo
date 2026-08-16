package backend

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestIsContainedInBasicCases(t *testing.T) {
	cases := []struct {
		name     string
		root     string
		path     string
		want     bool
	}{
		{"child", "/music", "/music/artist/track.flac", true},
		{"exact root", "/music", "/music", true},
		{"sibling prefix", "/music", "/music2/track.flac", false},
		{"parent traversal", "/music", "/music/../etc/passwd", false},
		{"unrelated", "/music", "/var/log/syslog", false},
		{"empty path", "/music", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := filepath.Clean(tc.root)
			path := filepath.Clean(tc.path)
			if got := isContainedIn(root, path); got != tc.want {
				t.Fatalf("isContainedIn(%q, %q) = %v, want %v", root, path, got, tc.want)
			}
		})
	}
}

func TestIsContainedInWindowsPaths(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows-only test")
	}
	cases := []struct {
		name string
		root string
		path string
		want bool
	}{
		{"same drive", `C:\Music`, `C:\Music\artist\track.flac`, true},
		{"sibling dir", `C:\Music`, `C:\Music2\track.flac`, false},
		{"different drive", `C:\Music`, `D:\Music\track.flac`, false},
		{"traversal", `C:\Music`, `C:\Music\..\Windows\system32`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isContainedIn(tc.root, tc.path); got != tc.want {
				t.Fatalf("isContainedIn(%q, %q) = %v, want %v", tc.root, tc.path, got, tc.want)
			}
		})
	}
}

func TestResolveForContainmentFollowsSymlinks(t *testing.T) {
	// Create a temp dir structure with a symlink that escapes.
	tmpDir := t.TempDir()
	inside := filepath.Join(tmpDir, "library")
	outside := filepath.Join(tmpDir, "outside")
	os.MkdirAll(inside, 0755)
	os.MkdirAll(outside, 0755)
	os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("data"), 0644)

	// Create a symlink inside the library that points outside.
	link := filepath.Join(inside, "escape")
	if err := os.Symlink(outside, link); err != nil {
		t.Skipf("cannot create symlink (permissions): %v", err)
	}

	// Resolving the symlinked path should resolve to the outside directory.
	resolved := resolveForContainment(filepath.Join(link, "secret.txt"))
	// It should NOT be contained in the library.
	if isContainedIn(resolveForContainment(inside), resolved) {
		t.Fatalf("symlink escape was not caught: %q resolved to %q, should be outside %q",
			filepath.Join(link, "secret.txt"), resolved, inside)
	}
}

func TestResolveForContainmentNonExistentFile(t *testing.T) {
	// A file that doesn't exist yet: resolve the parent.
	tmpDir := t.TempDir()
	parent := filepath.Join(tmpDir, "library")
	os.MkdirAll(parent, 0755)

	newFile := filepath.Join(parent, "new-track.flac")
	resolved := resolveForContainment(newFile)
	if !isContainedIn(resolveForContainment(parent), resolved) {
		t.Fatalf("new file %q should be contained in %q, resolved to %q", newFile, parent, resolved)
	}
}

func TestTraversalPathRejected(t *testing.T) {
	root := filepath.Clean("/library/music")
	traversal := filepath.Clean("/library/music/../../etc/passwd")
	if isContainedIn(root, traversal) {
		t.Fatal("../.. traversal was accepted")
	}
}

func TestBatchPathArrayWithOneEscape(t *testing.T) {
	// Simulates a PreviewRenameFiles call where one path in the batch escapes.
	tmpDir := t.TempDir()
	inside := filepath.Join(tmpDir, "library")
	os.MkdirAll(inside, 0755)

	paths := []string{
		filepath.Join(inside, "track1.flac"),
		filepath.Join(inside, "track2.flac"),
		filepath.Join(tmpDir, "outside", "escape.flac"), // this one escapes
	}

	root := resolveForContainment(inside)
	for i, p := range paths {
		resolved := resolveForContainment(p)
		contained := isContainedIn(root, resolved)
		if i < 2 && !contained {
			t.Fatalf("path %d should be contained: %q", i, p)
		}
		if i == 2 && contained {
			t.Fatal("escaping path in batch was not caught")
		}
	}
}
