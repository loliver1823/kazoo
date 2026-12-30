package backend

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"os"
	"path/filepath"
	"testing"

	"kazoo/internal/releasesig"
)

// testdata/release/SHA256SUMS(.sig) was signed with the real release key, so
// these tests prove the key compiled into the app accepts genuine release
// signatures — and nothing else.

func readReleaseFixture(t *testing.T) (manifest, sig []byte) {
	t.Helper()
	m, err := os.ReadFile(filepath.Join("testdata", "release", "SHA256SUMS"))
	if err != nil {
		t.Fatal(err)
	}
	s, err := os.ReadFile(filepath.Join("testdata", "release", "SHA256SUMS.sig"))
	if err != nil {
		t.Fatal(err)
	}
	return m, s
}

func TestVerifiedChecksumsAcceptsGenuineReleaseSignature(t *testing.T) {
	m, s := readReleaseFixture(t)
	sums, err := verifiedChecksums(m, s)
	if err != nil {
		t.Fatalf("genuine signature rejected: %v", err)
	}
	if sums["Kazoo.exe"] != "32ce843a699eb08ac4efc3d6b794c3e3fa4cf499d2d0e72473043576a2b0d56e" {
		t.Fatalf("unexpected manifest contents: %v", sums)
	}
}

func TestVerifiedChecksumsRejectsSubstitutedHash(t *testing.T) {
	m, s := readReleaseFixture(t)
	tampered := bytes.Replace(m, []byte("32ce843a"), []byte("00ce843a"), 1)
	if _, err := verifiedChecksums(tampered, s); err == nil {
		t.Fatal("a manifest with a substituted hash was trusted")
	}
}

func TestVerifiedChecksumsRejectsMissingOrForeignSignature(t *testing.T) {
	m, _ := readReleaseFixture(t)
	_, otherKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	foreign, err := releasesig.Sign(base64.StdEncoding.EncodeToString(otherKey.Seed()), m)
	if err != nil {
		t.Fatal(err)
	}
	for name, sig := range map[string][]byte{
		"missing": nil,
		"garbage": []byte("not a signature"),
		// A valid signature over the same manifest, from a different key.
		"foreign": []byte(foreign),
	} {
		if _, err := verifiedChecksums(m, sig); err == nil {
			t.Fatalf("%s signature accepted", name)
		}
	}
}

func TestGitHubReleaseCDNIsTrusted(t *testing.T) {
	// github.com/.../releases/download/... redirects here (measured
	// 2026-11-03). Without it every update and FFmpeg install failed.
	if err := validateDownloadURL("https://release-assets.githubusercontent.com/github-production-release-asset/1/abc"); err != nil {
		t.Fatalf("release asset CDN rejected: %v", err)
	}
	if err := validateDownloadURL("https://evil.example.com/Kazoo.exe"); err == nil {
		t.Fatal("untrusted host accepted")
	}
}

func TestFFmpegArchivesArePinned(t *testing.T) {
	for _, name := range []string{
		"ffmpeg-windows.zip", "ffprobe-windows.zip",
		"ffmpeg-linux-amd64.zip", "ffprobe-linux-amd64.zip",
		"ffmpeg-linux-arm64v8.zip", "ffprobe-linux-arm64v8.zip",
		"ffmpeg-macos-amd64.zip", "ffprobe-macos-amd64.zip",
		"ffmpeg-macos-arm64.zip", "ffprobe-macos-arm64.zip",
	} {
		if len(ffmpegPinnedSHA256[name]) != 64 {
			t.Errorf("%s has no pinned digest", name)
		}
	}
	ff, fp, err := getFFmpegDownloadURLs()
	if err != nil {
		t.Skip(err)
	}
	for _, u := range append(ff, fp...) {
		name := u[len(ffmpegReleaseBaseURL)+1:]
		if _, ok := ffmpegPinnedSHA256[name]; !ok {
			t.Errorf("this platform downloads %s, which has no pin", name)
		}
	}
}

func TestVerifyPinnedArchiveRefusesWrongOrUnknown(t *testing.T) {
	p := filepath.Join(t.TempDir(), "a.zip")
	if err := os.WriteFile(p, []byte("not the real archive"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := verifyPinnedArchive(p, "ffmpeg-windows.zip"); err == nil {
		t.Fatal("archive with the wrong content accepted")
	}
	if err := verifyPinnedArchive(p, "ffmpeg-unknown.zip"); err == nil {
		t.Fatal("archive with no pin accepted")
	}
}
