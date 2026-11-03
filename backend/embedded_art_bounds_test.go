package backend

// Blocker 2 (AUD-004/AUD-019): embedded-art limits must apply before the
// dangerous allocation. These tests drive the real production entry points
// with an audio file whose embedded picture is larger than
// MaxImageFileBytes and check what each one returns, caches and writes.
// The bounded extraction itself (WASM memory cap, live-instance bound,
// check-before-copy) is tested in internal/taglib/taglib_bounds_test.go.

import (
	"bytes"
	"errors"
	"image"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"kazoo/backend/internal/taglib"
)

// audioFixture copies one of the TagLib fixtures (internal/taglib/testdata,
// unmodified upstream go-taglib test files) into dir and returns its path.
func audioFixture(t *testing.T, dir, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("internal", "taglib", "testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, b, 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// hermeticHome points the app data dir (~/.spindle) at a temp dir so tests
// that exercise caches never touch the real profile.
func hermeticHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	return home
}

// oversizedPicture is a JPEG-prefixed blob one MiB over MaxImageFileBytes.
func oversizedPicture() []byte {
	b := bytes.Repeat([]byte{0x42}, int(MaxImageFileBytes)+1<<20)
	copy(b, []byte{0xFF, 0xD8, 0xFF, 0xE0})
	return b
}

// mp3WithOversizedArt returns an MP3 in dir whose APIC frame is larger
// than MaxImageFileBytes.
func mp3WithOversizedArt(t *testing.T, dir string) string {
	t.Helper()
	p := audioFixture(t, dir, "eg.mp3")
	if err := embedCoverMp3Bytes(p, oversizedPicture(), "image/jpeg"); err != nil {
		t.Fatal(err)
	}
	return p
}

func thumbFiles(t *testing.T, home string) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(home, ".spindle", "thumbs"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func TestReadEmbeddedImage_OversizedRejectedBeforeCopy(t *testing.T) {
	p := mp3WithOversizedArt(t, t.TempDir())
	data, err := readEmbeddedImage(p)
	if !errors.Is(err, taglib.ErrImageTooLarge) {
		t.Fatalf("err = %v, want taglib.ErrImageTooLarge", err)
	}
	if data != nil {
		t.Fatalf("returned %d bytes for an oversized picture", len(data))
	}
	if peak := taglib.PeakModuleMemory(); peak > taglib.MaxModuleMemoryBytes {
		t.Fatalf("TagLib instance reached %d bytes, above its cap", peak)
	}
}

func TestEnsureCoverThumb_OversizedEmbeddedArtNotServed(t *testing.T) {
	home := hermeticHome(t)
	p := mp3WithOversizedArt(t, t.TempDir())

	if got := ensureCoverThumb(p, 320); got != "" {
		t.Fatalf("ensureCoverThumb served %q for oversized embedded art", got)
	}
	if files := thumbFiles(t, home); len(files) != 0 {
		t.Fatalf("thumbnail cache written for rejected art: %v", files)
	}
}

func TestEnsureCoverThumb_OversizedEmbeddedArtFallsBackToFolderCover(t *testing.T) {
	home := hermeticHome(t)
	dir := t.TempDir()
	p := mp3WithOversizedArt(t, dir)
	if err := os.WriteFile(filepath.Join(dir, "cover.png"), makePNG(400, 200), 0o644); err != nil {
		t.Fatal(err)
	}

	got := ensureCoverThumb(p, 100)
	if got == "" {
		t.Fatal("expected a thumbnail from the folder cover")
	}
	if !strings.HasPrefix(got, filepath.Join(home, ".spindle", "thumbs")) {
		t.Fatalf("thumbnail %q is outside the hermetic cache", got)
	}
	data, err := os.ReadFile(got)
	if err != nil {
		t.Fatal(err)
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || format != "jpeg" {
		t.Fatalf("thumbnail is not a JPEG: format=%q err=%v", format, err)
	}
	if cfg.Width != 100 || cfg.Height != 50 {
		t.Fatalf("thumbnail is %dx%d, want 100x50 (the 400x200 folder cover scaled)", cfg.Width, cfg.Height)
	}
}

func TestGetEmbeddedCover_OversizedEmbeddedArtNotServed(t *testing.T) {
	p := mp3WithOversizedArt(t, t.TempDir())
	got, err := GetEmbeddedCover(p)
	if err != nil {
		t.Fatal(err)
	}
	if got != "" {
		t.Fatalf("GetEmbeddedCover served %d chars for oversized embedded art", len(got))
	}
	coverMu.Lock()
	cached, ok := coverCache[p]
	coverMu.Unlock()
	if !ok || cached != "" {
		t.Fatalf("cache entry = %q (present=%v), want cached empty result", cached, ok)
	}
}

func TestExtractCoverArtWithTagLib_OversizedEmbeddedArt(t *testing.T) {
	p := mp3WithOversizedArt(t, t.TempDir())
	out, err := extractCoverArtWithTagLib(p)
	if !errors.Is(err, taglib.ErrImageTooLarge) {
		t.Fatalf("err = %v, want taglib.ErrImageTooLarge", err)
	}
	if out != "" {
		os.Remove(out)
		t.Fatalf("wrote %q for oversized embedded art", out)
	}
}

func TestEmbedFolderCover_NeverReplacesOversizedEmbeddedArt(t *testing.T) {
	dir := t.TempDir()
	p := mp3WithOversizedArt(t, dir)
	if err := os.WriteFile(filepath.Join(dir, "cover.jpg"), makeJPEG(64, 64), 0o644); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}

	embedded, err := EmbedFolderCover(p)
	if err != nil || embedded {
		t.Fatalf("EmbedFolderCover = (%v, %v), want (false, nil)", embedded, err)
	}
	after, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("EmbedFolderCover modified a file that already carries (oversized) art")
	}
}
