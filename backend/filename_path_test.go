package backend

import (
	"runtime"
	"strings"
	"testing"
)

type sanitizeCase struct {
	name, in, want string
}

func runSanitizeCases(t *testing.T, cases []sanitizeCase) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := SanitizeFolderPath(tc.in); got != tc.want {
				t.Fatalf("SanitizeFolderPath(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// The path's anchor (drive, UNC server\share, extended-length prefix,
// leading separator) must survive sanitization untouched; only the folder
// names after it are cleaned.
func TestSanitizeFolderPathWindows(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows path semantics")
	}
	runSanitizeCases(t, []sanitizeCase{
		{"UNC share", `\\nas\share\Music\AC:DC`, `\\nas\share\Music\AC DC`},
		{"UNC with forward slashes", `//nas/share/Music/Artist`, `\\nas\share\Music\Artist`},
		{"UNC share root", `\\nas\share`, `\\nas\share`},
		{"UNC share root with separator", `\\nas\share\`, `\\nas\share\`},
		{"UNC admin share", `\\nas\C$\Music`, `\\nas\C$\Music`},
		{"extended drive path", `\\?\C:\Music\Who?`, `\\?\C:\Music\Who`},
		{"extended UNC path", `\\?\UNC\nas\share\Music`, `\\?\UNC\nas\share\Music`},
		{"device path", `\\.\C:\Music`, `\\.\C:\Music`},
		{"drive absolute", `C:\Music\Artist\Album`, `C:\Music\Artist\Album`},
		{"drive absolute, forward slashes", `C:/Music/Artist`, `C:\Music\Artist`},
		{"drive root", `C:\`, `C:\`},
		{"drive-relative", `C:Music\Artist`, `C:Music\Artist`},
		{"root-relative", `\Music\Artist`, `\Music\Artist`},
		{"relative", `Music\Artist`, `Music\Artist`},
		{"relative with dot", `.\Music`, `Music`},
		{"trailing separator", `C:\Music\`, `C:\Music`},
		{"doubled separator", `C:\Music\\Artist`, `C:\Music\Artist`},
		{"illegal characters", `C:\Music\Bad|Name<1>`, `C:\Music\Bad Name 1`},
		{"playlist folder with colon", `D:\Music\Playlist: Best of`, `D:\Music\Playlist Best of`},
		{"dot only", `.`, `.`},
		{"empty", ``, ``},
	})
}

func TestSanitizeFolderPathPOSIX(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX path semantics")
	}
	runSanitizeCases(t, []sanitizeCase{
		{"absolute", "/home/u/Music/AC:DC", "/home/u/Music/AC DC"},
		{"root", "/", "/"},
		{"relative", "Music/Artist", "Music/Artist"},
		{"trailing separator", "/home/u/Music/", "/home/u/Music"},
		{"doubled separators", "//home//u/Music", "/home/u/Music"},
		// Backslash is a filename character on POSIX, not a separator, and
		// SanitizeFilename replaces it.
		{"backslash in a name", `/music/a\b`, "/music/a b"},
		{"dot only", ".", "."},
		{"empty", "", ""},
	})
}

// ".." is a folder name to sanitize, never a way out of the anchor.
func TestSanitizeFolderPathNeverClimbs(t *testing.T) {
	for _, in := range []string{"Music/../../etc", "/music/../etc", `C:\Music\..\Windows`, `\\nas\share\..\..\other`} {
		got := SanitizeFolderPath(in)
		for _, part := range strings.FieldsFunc(got, func(r rune) bool { return r == '/' || r == '\\' }) {
			if part == ".." {
				t.Errorf("SanitizeFolderPath(%q) = %q still contains ..", in, got)
			}
		}
	}
}

// backfillFolders derives a root from the common directory of old tracks;
// two folders on one drive share the drive ROOT, not the drive-relative "C:".
func TestCommonDirWindowsRoots(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows path semantics")
	}
	for _, tc := range []struct{ a, b, want string }{
		{`C:\Music\A`, `C:\Music\B`, `C:\Music`},
		{`C:\Music`, `C:\Other`, `C:\`},
		{`\\nas\share\A`, `\\nas\share\B`, `\\nas\share`},
		{`C:\Music`, `D:\Music`, ``},
	} {
		if got := commonDir(tc.a, tc.b); got != tc.want {
			t.Errorf("commonDir(%q, %q) = %q, want %q", tc.a, tc.b, got, tc.want)
		}
	}
}
