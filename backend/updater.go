package backend

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"kazoo/internal/releasesig"
)

// Self-updater: checks GitHub Releases for a newer tag and swaps the running
// binary in place (Windows exe / Linux AppImage). macOS gets the new DMG
// downloaded and opened, since replacing a mounted .app bundle in place is
// not reliable without signing.

const updateRepo = "loliver1823/kazoo"

type UpdateInfo struct {
	Available      bool   `json:"available"`
	CurrentVersion string `json:"current_version"`
	LatestVersion  string `json:"latest_version"`
	ReleaseNotes   string `json:"release_notes"`
	ReleaseURL     string `json:"release_url"`
	AssetURL       string `json:"asset_url"`
	AssetName      string `json:"asset_name"`
	// release is the raw GitHub response, kept so ApplyUpdate can fetch the
	// checksum manifest from the same release without a second API call.
	// Not serialized to JSON — this is internal plumbing.
	release ghRelease `json:"-"`
}

type ghRelease struct {
	TagName string `json:"tag_name"`
	HTMLURL string `json:"html_url"`
	Body    string `json:"body"`
	Assets  []struct {
		Name               string `json:"name"`
		BrowserDownloadURL string `json:"browser_download_url"`
	} `json:"assets"`
}

// parseVersion turns "v1.2.3" / "1.2.3" into comparable parts.
func parseVersion(v string) []int {
	v = strings.TrimPrefix(strings.TrimSpace(v), "v")
	parts := strings.Split(v, ".")
	out := make([]int, 0, len(parts))
	for _, p := range parts {
		// tolerate suffixes like "1.0.0-beta"
		p = strings.SplitN(p, "-", 2)[0]
		n, err := strconv.Atoi(p)
		if err != nil {
			return nil
		}
		out = append(out, n)
	}
	return out
}

func versionNewer(latest, current string) bool {
	l, c := parseVersion(latest), parseVersion(current)
	if l == nil || c == nil {
		return false
	}
	for i := 0; i < len(l) || i < len(c); i++ {
		var lv, cv int
		if i < len(l) {
			lv = l[i]
		}
		if i < len(c) {
			cv = c[i]
		}
		if lv != cv {
			return lv > cv
		}
	}
	return false
}

// expectedAssetName picks the release asset for this platform.
func expectedAssetName() string {
	switch runtime.GOOS {
	case "windows":
		return "Kazoo.exe"
	case "darwin":
		return "Kazoo.dmg"
	default:
		if runtime.GOARCH == "arm64" {
			return "Kazoo-ARM.AppImage"
		}
		return "Kazoo.AppImage"
	}
}

func CheckForUpdate() (UpdateInfo, error) {
	info := UpdateInfo{CurrentVersion: strings.TrimPrefix(AppVersion, "v")}
	// Dev builds (no real version) never self-update.
	if parseVersion(AppVersion) == nil {
		return info, nil
	}
	client := &http.Client{Timeout: 15 * time.Second}
	req, err := http.NewRequest("GET", "https://api.github.com/repos/"+updateRepo+"/releases/latest", nil)
	if err != nil {
		return info, err
	}
	req.Header.Set("User-Agent", "Kazoo Music Manager/"+AppVersion)
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := client.Do(req)
	if err != nil {
		return info, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return info, fmt.Errorf("release check failed: HTTP %d", resp.StatusCode)
	}
	var rel ghRelease
	if err := json.NewDecoder(resp.Body).Decode(&rel); err != nil {
		return info, err
	}
	info.LatestVersion = strings.TrimPrefix(rel.TagName, "v")
	info.ReleaseNotes = rel.Body
	info.ReleaseURL = rel.HTMLURL
	info.release = rel
	if !versionNewer(rel.TagName, AppVersion) {
		return info, nil
	}
	want := expectedAssetName()
	for _, a := range rel.Assets {
		if a.Name == want {
			info.Available = true
			info.AssetURL = a.BrowserDownloadURL
			info.AssetName = a.Name
			break
		}
	}
	return info, nil
}

// ---------------------------------------------------------------------------
// Download safety: host pinning, size limit, redirect restriction, SHA-256
// ---------------------------------------------------------------------------

// trustedDownloadHosts are the only hosts we fetch executables from. Adding
// one is a security decision: a compromised or redirected host can supply a
// substituted binary, and HTTPS alone does not prove the content is ours.
// TrustedDownloadHosts are the only hosts we fetch executables from.
// Exported so the FFmpeg installer can use the same validation.
var TrustedDownloadHosts = map[string]bool{
	"github.com":                    true,
	"objects.githubusercontent.com": true, // GitHub release asset CDN (legacy)
	// Where github.com/.../releases/download/... redirects as of 2026
	// (measured 2026-11-03). Without it every update and FFmpeg download
	// failed the redirect check.
	"release-assets.githubusercontent.com": true,
}

const maxUpdateAssetBytes = 200 * 1024 * 1024 // 200 MiB — generous for an exe/dmg/AppImage

// validateDownloadURL checks that a URL points to a trusted host over HTTPS,
// and rejects anything that would send the download somewhere unexpected.
func validateDownloadURL(rawURL string) error {
	u, err := url.Parse(rawURL)
	if err != nil {
		return fmt.Errorf("invalid URL: %w", err)
	}
	if u.Scheme != "https" {
		return fmt.Errorf("download URL must be HTTPS, got %q", u.Scheme)
	}
	host := strings.ToLower(u.Hostname())
	if !TrustedDownloadHosts[host] {
		return fmt.Errorf("download host %q is not trusted", host)
	}
	return nil
}

// restrictRedirects is an http.Client CheckRedirect that refuses to leave
// the trusted host set. A redirect from GitHub to their CDN is expected;
// a redirect to anywhere else is an attack or misconfiguration.
func restrictRedirects(req *http.Request, via []*http.Request) error {
	if len(via) > 10 {
		return fmt.Errorf("too many redirects")
	}
	if req.URL.Scheme != "https" {
		return fmt.Errorf("redirect to non-HTTPS URL %q", req.URL.Redacted())
	}
	host := strings.ToLower(req.URL.Hostname())
	if !TrustedDownloadHosts[host] {
		return fmt.Errorf("redirect to untrusted host %q", host)
	}
	return nil
}

// downloadUpdateAsset fetches a URL to a local file with host pinning, size
// limit, and redirect restriction. Returns the SHA-256 hex digest of the
// downloaded content.
func downloadUpdateAsset(assetURL, dest string) (sha256hex string, err error) {
	if err := validateDownloadURL(assetURL); err != nil {
		return "", err
	}
	client := &http.Client{
		Timeout:       10 * time.Minute,
		CheckRedirect: restrictRedirects,
	}
	req, err := http.NewRequest("GET", assetURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "Kazoo Music Manager/"+AppVersion)
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return "", fmt.Errorf("download failed: HTTP %d", resp.StatusCode)
	}
	out, err := os.Create(dest)
	if err != nil {
		return "", err
	}
	hasher := sha256.New()
	limited := io.LimitReader(resp.Body, maxUpdateAssetBytes+1)
	n, copyErr := io.Copy(out, io.TeeReader(limited, hasher))
	if closeErr := out.Close(); closeErr != nil {
		os.Remove(dest)
		return "", closeErr
	}
	if copyErr != nil {
		os.Remove(dest)
		return "", copyErr
	}
	if n > maxUpdateAssetBytes {
		os.Remove(dest)
		return "", fmt.Errorf("download exceeds %d bytes", maxUpdateAssetBytes)
	}
	return hex.EncodeToString(hasher.Sum(nil)), nil
}

const maxManifestBytes = 64 * 1024

// fetchReleaseAssetSmall downloads a small release asset (manifest or
// signature) through the same host pinning and redirect rules as binaries.
func fetchReleaseAssetSmall(rel ghRelease, name string) ([]byte, error) {
	for _, a := range rel.Assets {
		if a.Name != name {
			continue
		}
		if err := validateDownloadURL(a.BrowserDownloadURL); err != nil {
			return nil, err
		}
		client := &http.Client{Timeout: 30 * time.Second, CheckRedirect: restrictRedirects}
		req, err := http.NewRequest("GET", a.BrowserDownloadURL, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", "Kazoo Music Manager/"+AppVersion)
		resp, err := client.Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		if resp.StatusCode != 200 {
			return nil, fmt.Errorf("%s: HTTP %d", name, resp.StatusCode)
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, maxManifestBytes+1))
		if err != nil {
			return nil, err
		}
		if len(body) > maxManifestBytes {
			return nil, fmt.Errorf("%s exceeds %d bytes", name, maxManifestBytes)
		}
		return body, nil
	}
	return nil, fmt.Errorf("release has no %s", name)
}

// verifiedChecksums checks a manifest's Ed25519 signature against the key
// compiled into this build and returns file → SHA-256. A manifest that is
// missing, unsigned or signed by any other key yields an error: the same
// GitHub release could replace both files, so only the signature is an
// independent trust root (AUD-002).
func verifiedChecksums(manifest, signature []byte) (map[string]string, error) {
	if err := releasesig.Verify(releasesig.PublicKey, manifest, signature); err != nil {
		return nil, err
	}
	sums := releasesig.ParseManifest(manifest)
	if len(sums) == 0 {
		return nil, fmt.Errorf("signed manifest has no entries")
	}
	return sums, nil
}

func fetchVerifiedChecksums(rel ghRelease) (map[string]string, error) {
	manifest, err := fetchReleaseAssetSmall(rel, releasesig.ManifestName)
	if err != nil {
		return nil, err
	}
	signature, err := fetchReleaseAssetSmall(rel, releasesig.SignatureName)
	if err != nil {
		return nil, err
	}
	return verifiedChecksums(manifest, signature)
}

// ApplyUpdate resolves the latest release from GitHub, downloads the asset
// for this platform, verifies its SHA-256 digest against the release's
// checksum manifest, and stages the binary swap. The asset URL is resolved
// server-side and never accepted from the caller.
//
// AUD-002: the assetURL parameter was removed. A caller-controlled URL here
// was the updater half of the P0 RCE chain (AUD-001 exposed it through the
// reflective bridge).
//
// Verification: the release's SHA256SUMS must carry a valid Ed25519
// signature (SHA256SUMS.sig) from the release key compiled into this build
// (internal/releasesig), and the downloaded asset must match its entry,
// before anything is staged. Releases are signed by the CI release job.
// SelfUpdateEnabled is the desktop switch; serve mode never self-updates.
const SelfUpdateEnabled = true

func ApplyUpdate() (restarting bool, message string, err error) {
	if !SelfUpdateEnabled {
		return false, "", fmt.Errorf("self-update is disabled until a release-signing key is provisioned (AUD-002)")
	}
	info, err := CheckForUpdate()
	if err != nil {
		return false, "", fmt.Errorf("update check failed: %w", err)
	}
	if !info.Available || info.AssetURL == "" {
		return false, "No update available.", nil
	}
	if err := validateDownloadURL(info.AssetURL); err != nil {
		return false, "", fmt.Errorf("asset URL rejected: %w", err)
	}

	// Signed manifest first; anything missing or unverifiable fails closed.
	checksums, err := fetchVerifiedChecksums(info.release)
	if err != nil {
		return false, "", fmt.Errorf("update refused: the release's signed checksum manifest could not be verified (%v). Download it from the releases page instead", err)
	}
	expectedHash, ok := checksums[info.AssetName]
	if !ok || expectedHash == "" {
		return false, "", fmt.Errorf("SHA256SUMS does not contain an entry for %s — update refused", info.AssetName)
	}

	switch runtime.GOOS {
	case "windows":
		exe, err := os.Executable()
		if err != nil {
			return false, "", err
		}
		exe, _ = filepath.EvalSymlinks(exe)
		newExe := exe + ".new"
		digest, err := downloadUpdateAsset(info.AssetURL, newExe)
		if err != nil {
			return false, "", err
		}
		if digest != expectedHash {
			os.Remove(newExe)
			return false, "", fmt.Errorf("SHA-256 mismatch: expected %s, got %s", expectedHash, digest)
		}
		// A helper batch script waits for this process to release the exe,
		// swaps the files and relaunches.
		bat := filepath.Join(os.TempDir(), "kazoo-update.bat")
		script := "@echo off\r\n" +
			":try\r\n" +
			"timeout /t 1 /nobreak >nul\r\n" +
			"move /y \"" + newExe + "\" \"" + exe + "\" >nul 2>&1\r\n" +
			"if errorlevel 1 goto try\r\n" +
			"start \"\" \"" + exe + "\"\r\n" +
			"del \"%~f0\"\r\n"
		if err := os.WriteFile(bat, []byte(script), 0o755); err != nil {
			return false, "", err
		}
		cmd := exec.Command("cmd", "/c", "start", "/min", "", bat)
		setHideWindow(cmd)
		if err := cmd.Start(); err != nil {
			return false, "", err
		}
		return true, "Restarting to finish the update…", nil

	case "linux":
		target := os.Getenv("APPIMAGE")
		if target == "" {
			return false, "", fmt.Errorf("not running from an AppImage — download the update from the releases page")
		}
		newFile := target + ".new"
		digest, err := downloadUpdateAsset(info.AssetURL, newFile)
		if err != nil {
			return false, "", err
		}
		if digest != expectedHash {
			os.Remove(newFile)
			return false, "", fmt.Errorf("SHA-256 mismatch: expected %s, got %s", expectedHash, digest)
		}
		if err := os.Chmod(newFile, 0o755); err != nil {
			os.Remove(newFile)
			return false, "", err
		}
		if err := os.Rename(newFile, target); err != nil {
			os.Remove(newFile)
			return false, "", err
		}
		cmd := exec.Command(target)
		if err := cmd.Start(); err != nil {
			return false, "", err
		}
		return true, "Restarting to finish the update…", nil

	default: // darwin
		dest := filepath.Join(os.TempDir(), "Kazoo.dmg")
		digest, err := downloadUpdateAsset(info.AssetURL, dest)
		if err != nil {
			return false, "", err
		}
		if digest != expectedHash {
			os.Remove(dest)
			return false, "", fmt.Errorf("SHA-256 mismatch: expected %s, got %s", expectedHash, digest)
		}
		if err := exec.Command("open", dest).Start(); err != nil {
			return false, "", err
		}
		return false, "Update downloaded — drag Kazoo to Applications to finish.", nil
	}
}

// TestRestrictRedirects is exported for integration tests. It simulates a
// redirect to the given URL and returns the restriction error if any.
func TestRestrictRedirects(targetURL string) error {
	req, err := http.NewRequest("GET", targetURL, nil)
	if err != nil {
		return err
	}
	return restrictRedirects(req, []*http.Request{{URL: req.URL}})
}
