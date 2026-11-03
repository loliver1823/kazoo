package main

import (
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// The organizer must file a track under the root that really contains it:
// never a sibling root that merely shares a prefix, the closest of nested
// roots, and nothing when no root contains it.
func TestLibraryRootForContainment(t *testing.T) {
	base := t.TempDir()
	music := filepath.Join(base, "Music")
	music2 := filepath.Join(base, "Music2")
	nested := filepath.Join(music, "Downloads")
	roots := []string{music, music2, nested}

	cases := []struct {
		name, path, want string
	}{
		{"inside Music", filepath.Join(music, "Artist", "Album", "a.flac"), music},
		{"inside sibling Music2", filepath.Join(music2, "Artist", "a.flac"), music2},
		{"nested root wins", filepath.Join(nested, "Artist", "a.flac"), nested},
		{"sibling with suffix", filepath.Join(base, "Music Old", "a.flac"), ""},
		{"outside every root", filepath.Join(base, "Other", "a.flac"), ""},
		{"root itself is not a track", music, ""},
		{"traversal out of root", filepath.Join(music, "..", "Other", "a.flac"), ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := libraryRootFor(roots, tc.path); got != tc.want {
				t.Fatalf("libraryRootFor(%q) = %q, want %q", tc.path, got, tc.want)
			}
		})
	}
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		p := filepath.Join(strings.ToUpper(music), "Artist", "a.flac")
		if got := libraryRootFor(roots, p); got != music {
			t.Errorf("case-variant path: libraryRootFor(%q) = %q, want %q", p, got, music)
		}
	}
}

func TestLibraryRootForWindowsRoots(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows path semantics")
	}
	roots := []string{`C:\`, `\\nas\share\Music`, `D:\Music\`}
	for path, want := range map[string]string{
		`C:\Music\a.flac`:           `C:\`,
		`\\nas\share\Music\a.flac`:  `\\nas\share\Music`,
		`\\nas\share\Music2\a.flac`: ``,
		`\\nas\share2\Music\a.flac`: ``,
		`D:\Music\Artist\a.flac`:    `D:\Music\`,
		`D:\Music2\Artist\a.flac`:   ``,
		`E:\Music\a.flac`:           ``,
	} {
		if got := libraryRootFor(roots, path); got != want {
			t.Errorf("libraryRootFor(%q) = %q, want %q", path, got, want)
		}
	}
}
