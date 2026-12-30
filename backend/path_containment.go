package backend

// Lexical path containment for indexed library paths. The library stores
// paths as strings, and the files behind them may already be gone (that is
// exactly when deletions and prunes run), so these helpers never touch the
// filesystem. For paths that must be checked against symlink escapes, use
// resolveForContainment + isContainedIn instead.

import (
	"path/filepath"
	"runtime"
	"strings"

	"golang.org/x/text/unicode/norm"
)

// pathCaseInsensitive matches the default filesystems of the desktop
// platforms: NTFS and APFS ignore case, ext4 does not. The library's path
// index (idx_path_nocase) is already case-insensitive.
var pathCaseInsensitive = runtime.GOOS == "windows" || runtime.GOOS == "darwin"

// pathKey canonicalises a path for comparison: Unicode NFC (indexed paths
// are stored NFC), cleaned, and case-folded where the platform's filesystem
// is case-insensitive.
func pathKey(p string) string {
	k := filepath.Clean(norm.NFC.String(strings.TrimSpace(p)))
	if pathCaseInsensitive {
		k = strings.ToLower(k)
	}
	return k
}

// pathWithin reports whether p is root itself or lies beneath it. Uses
// cleaned paths and filepath.Rel, so it is volume-aware: C:\Music2 is not
// inside C:\Music, \\srv\other is not inside \\srv\share, and a root whose
// name contains SQL wildcards (_ or %) matches only itself.
func pathWithin(root, p string) bool {
	if strings.TrimSpace(root) == "" || strings.TrimSpace(p) == "" {
		return false
	}
	return keyWithin(pathKey(root), pathKey(p))
}

// keyWithin is pathWithin for keys already produced by pathKey, so a loop
// over many paths canonicalises its root once.
func keyWithin(rootKey, key string) bool { return isContainedIn(rootKey, key) }

// samePath reports whether a and b name the same location under the
// platform's comparison rules.
func samePath(a, b string) bool {
	if strings.TrimSpace(a) == "" || strings.TrimSpace(b) == "" {
		return false
	}
	return pathKey(a) == pathKey(b)
}

// PathWithin is the exported form of pathWithin, for the app-level
// organizer.
func PathWithin(root, p string) bool { return pathWithin(root, p) }
