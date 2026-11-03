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

// ExtractCoverArt (used by format conversion) must not hand art that the
// bounded reader refused to the unbounded in-process fallback parsers.
func TestExtractCoverArt_OversizedEmbeddedArtIsNotRetriedByFallbacks(t *testing.T) {
	p := mp3WithOversizedArt(t, t.TempDir())
	out, err := ExtractCoverArt(p)
	if !errors.Is(err, taglib.ErrImageTooLarge) {
		t.Fatalf("err = %v, want taglib.ErrImageTooLarge (no fallback attempt)", err)
	}
	if out != "" {
		os.Remove(out)
		t.Fatalf("extracted %q despite the refusal", out)
	}
}

func TestExtractCoverArt_WritesValidatedFormatExtension(t *testing.T) {
	png := makePNG(30, 20)
	p := audioFixture(t, t.TempDir(), "eg.mp3")
	if err := embedCoverMp3Bytes(p, png, "image/jpeg"); err != nil { // tag MIME lies
		t.Fatal(err)
	}
	out, err := ExtractCoverArt(p)
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(out)
	if filepath.Ext(out) != ".png" {
		t.Fatalf("extracted to %q, want a .png file", out)
	}
	if got, _ := os.ReadFile(out); !bytes.Equal(got, png) {
		t.Fatal("extracted bytes differ from the embedded PNG")
	}
}

func TestExtractCoverFromMp3_FallbackValidatesAndBounds(t *testing.T) {
	dir := t.TempDir()

	good := audioFixture(t, dir, "eg.mp3")
	if err := embedCoverMp3Bytes(good, makeGIF(9, 9), "image/jpeg"); err != nil {
		t.Fatal(err)
	}
	out, err := extractCoverFromMp3(good)
	if err != nil || filepath.Ext(out) != ".gif" {
		t.Fatalf("valid GIF: out %q, err %v", out, err)
	}
	os.Remove(out)

	truncated := filepath.Join(dir, "truncated.mp3")
	if err := os.WriteFile(truncated, mustRead(t, good), 0o644); err != nil {
		t.Fatal(err)
	}
	full := makeJPEG(200, 200)
	if err := embedCoverMp3Bytes(truncated, full[:len(full)/2], "image/jpeg"); err != nil {
		t.Fatal(err)
	}
	if out, err := extractCoverFromMp3(truncated); err == nil {
		os.Remove(out)
		t.Fatal("fallback wrote a truncated JPEG")
	}

	if out, err := extractCoverFromMp3(mp3WithOversizedArt(t, t.TempDir())); err == nil {
		os.Remove(out)
		t.Fatal("fallback extracted art larger than MaxImageFileBytes")
	}
}

// The FLAC fallback reads metadata blocks only. normal.flac has no audio
// frames, which made the old flac.ParseFile path panic.
func TestExtractCoverFromM4AOrFlac_ReadsFLACMetadataOnly(t *testing.T) {
	p := audioFixture(t, t.TempDir(), "normal.flac")
	png := makePNG(12, 12)
	if err := taglib.WriteImageOptions(p, png, 0, "Front Cover", "", "image/png"); err != nil {
		t.Fatal(err)
	}
	out, err := extractCoverFromM4AOrFlac(p)
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(out)
	if filepath.Ext(out) != ".png" {
		t.Fatalf("extracted to %q, want .png", out)
	}
	if got, _ := os.ReadFile(out); !bytes.Equal(got, png) {
		t.Fatal("extracted bytes differ from the embedded PNG")
	}
}

func mustRead(t *testing.T, p string) []byte {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
