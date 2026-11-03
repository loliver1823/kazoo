package backend

import (
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
)

type withinCase struct {
	name       string
	root, path string
	want       bool
}

func runWithinCases(t *testing.T, cases []withinCase) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := pathWithin(tc.root, tc.path); got != tc.want {
				t.Fatalf("pathWithin(%q, %q) = %v, want %v", tc.root, tc.path, got, tc.want)
			}
		})
	}
}

func TestPathWithinWindows(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows path semantics")
	}
	runWithinCases(t, []withinCase{
		{"child", `C:\Music`, `C:\Music\Artist\a.flac`, true},
		{"root itself", `C:\Music`, `C:\Music`, true},
		{"root with trailing separator", `C:\Music\`, `C:\Music\a.flac`, true},
		{"sibling prefix", `C:\Music`, `C:\Music2\a.flac`, false},
		{"sibling prefix with space", `C:\Music`, `C:\Music (old)\a.flac`, false},
		{"mixed case", `C:\Music`, `c:\MUSIC\Artist\a.flac`, true},
		{"forward slashes", `C:/Music`, `C:\Music\a.flac`, true},
		{"mixed separators", `C:\Music`, `C:/Music/Artist/a.flac`, true},
		{"traversal out", `C:\Music`, `C:\Music\..\Windows\a.flac`, false},
		{"traversal back in", `C:\Music`, `C:\Other\..\Music\a.flac`, true},
		{"dot-dot prefixed name", `C:\Music`, `C:\Music\..hidden\a.flac`, true},
		{"different drive", `C:\Music`, `D:\Music\a.flac`, false},
		{"drive root", `C:\`, `C:\Music\a.flac`, true},
		{"wildcard root", `C:\Mu_ic%`, `C:\MuXic%\a.flac`, false},
		{"UNC child", `\\nas\share\Music`, `\\nas\share\Music\a.flac`, true},
		{"UNC mixed case", `\\NAS\Share\Music`, `\\nas\share\music\a.flac`, true},
		{"UNC sibling share", `\\nas\share`, `\\nas\share2\a.flac`, false},
		{"UNC other server", `\\nas\share`, `\\nas2\share\a.flac`, false},
		{"UNC sibling folder", `\\nas\share\Music`, `\\nas\share\Music2\a.flac`, false},
		{"UNC vs drive", `\\nas\share`, `C:\share\a.flac`, false},
		{"extended path child", `\\?\C:\Music`, `\\?\C:\Music\a.flac`, true},
		{"extended path sibling", `\\?\C:\Music`, `\\?\C:\Music2\a.flac`, false},
		{"relative root vs absolute path", `Music`, `C:\Music\a.flac`, false},
		{"empty root", ``, `C:\Music\a.flac`, false},
		{"empty path", `C:\Music`, ``, false},
	})
}

func TestPathWithinPOSIX(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX path semantics")
	}
	runWithinCases(t, []withinCase{
		{"child", "/music", "/music/artist/a.flac", true},
		{"root itself", "/music", "/music", true},
		{"trailing separator", "/music/", "/music/a.flac", true},
		{"sibling prefix", "/music", "/music2/a.flac", false},
		{"traversal out", "/music", "/music/../etc/passwd", false},
		{"dot-dot prefixed name", "/music", "/music/..hidden/a.flac", true},
		{"filesystem root", "/", "/music/a.flac", true},
		{"wildcard root", "/mu_ic%", "/muXic%/a.flac", false},
		// Backslash is an ordinary filename character on POSIX: this is one
		// entry named `music\..\etc` beside /music, not a traversal.
		{"backslash is not a separator", "/music", `/music\..\etc`, false},
		{"backslash in a child name", "/music", `/music/a\b.flac`, true},
		{"case", "/music", "/MUSIC/a.flac", pathCaseInsensitive},
		{"empty root", "", "/music/a.flac", false},
	})
}

func TestSamePath(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "Music")
	if !samePath(a, a+string(filepath.Separator)) {
		t.Error("trailing separator must not change identity")
	}
	if !samePath(a, filepath.Join(dir, "x", "..", "Music")) {
		t.Error("cleaned forms must compare equal")
	}
	if samePath(a, a+"2") {
		t.Error("sibling prefix compared equal")
	}
	if got := samePath(a, strings.ToUpper(a)); got != pathCaseInsensitive {
		t.Errorf("case-variant samePath = %v, want %v", got, pathCaseInsensitive)
	}
	if samePath("", "") {
		t.Error("empty paths must not compare equal")
	}
}

// The "do I already have this track?" index must only see files inside the
// download root — not a sibling folder that shares its prefix.
func TestTracksForExistenceCheckExcludesSiblingRoots(t *testing.T) {
	openTestLibrary(t)
	base := t.TempDir()
	root := filepath.Join(base, "Music")
	in := []string{
		filepath.Join(root, "a.flac"),
		filepath.Join(root, "Artist", "Album", "b.flac"),
	}
	out := []string{
		filepath.Join(base, "Music2", "c.flac"),
		filepath.Join(base, "Music Old", "d.flac"),
		filepath.Join(base, "Musi_", "e.flac"),
		filepath.Join(base, "Other", "Music", "f.flac"),
	}
	for _, p := range append(append([]string{}, in...), out...) {
		mustExec(t, libDB, insertTrackSQL, p, filepath.Base(p))
	}
	check := func(label, scanRoot string, want []string) {
		t.Helper()
		var got []string
		for _, r := range TracksForExistenceCheck(scanRoot) {
			got = append(got, r.Path)
		}
		sort.Strings(got)
		w := append([]string{}, want...)
		sort.Strings(w)
		if strings.Join(got, "|") != strings.Join(w, "|") {
			t.Errorf("%s: TracksForExistenceCheck(%q) = %v, want %v", label, scanRoot, got, w)
		}
	}
	check("plain root", root, in)
	check("trailing separator", root+string(filepath.Separator), in)
	check("traversal back to the root", filepath.Join(base, "Other", "..", "Music"), in)
	if pathCaseInsensitive {
		check("case-variant root", strings.ToUpper(root), in)
	}
	check("whole library", "", append(append([]string{}, in...), out...))
}

// A folder is "already covered" only by a root that really contains it.
func TestEnsureLibraryFolderCoverage(t *testing.T) {
	openTestLibrary(t)
	base := t.TempDir()
	music := filepath.Join(base, "Music")
	if added, err := EnsureLibraryFolder(music); err != nil || !added {
		t.Fatalf("EnsureLibraryFolder(%q) = %v, %v; want added", music, added, err)
	}
	for _, tc := range []struct {
		path string
		want bool
	}{
		{filepath.Join(music, "Downloads"), false},
		{music + string(filepath.Separator), false},
		{filepath.Join(base, "Music2"), true},
		{filepath.Join(base, "Musi_"), true},
	} {
		if added, err := EnsureLibraryFolder(tc.path); err != nil || added != tc.want {
			t.Errorf("EnsureLibraryFolder(%q) = %v, %v; want %v", tc.path, added, err, tc.want)
		}
	}
	if pathCaseInsensitive {
		if added, _ := EnsureLibraryFolder(strings.ToUpper(music)); added {
			t.Error("a case-variant spelling of a registered root was registered again")
		}
	}
	if runtime.GOOS == "windows" {
		mustExec(t, libDB, "INSERT INTO library_folders(path, added_at) VALUES(?, 0)", `Q:\`)
		if added, _ := EnsureLibraryFolder(`Q:\Music`); added {
			t.Error(`Q:\Music registered although the drive root Q:\ already covers it`)
		}
		if !isLibraryRoot(`q:\`) || isLibraryRoot(`Q:\Music`) {
			t.Error("isLibraryRoot must match the registered drive root only")
		}
	}
}

func TestTracksForExistenceCheckWindowsRoots(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows path semantics")
	}
	openTestLibrary(t)
	for _, p := range []string{
		`\\nas\share\Music\a.flac`,
		`\\nas\share\Music2\b.flac`,
		`\\nas\share2\Music\c.flac`,
		`D:\Music\d.flac`,
	} {
		mustExec(t, libDB, insertTrackSQL, p, filepath.Base(p))
	}
	for root, want := range map[string]string{
		`\\nas\share\Music`:  `\\nas\share\Music\a.flac`,
		`//NAS/share/music/`: `\\nas\share\Music\a.flac`,
		`d:/music`:           `D:\Music\d.flac`,
	} {
		rows := TracksForExistenceCheck(root)
		if len(rows) != 1 || rows[0].Path != want {
			t.Errorf("TracksForExistenceCheck(%q) = %+v, want only %s", root, rows, want)
		}
	}
}
