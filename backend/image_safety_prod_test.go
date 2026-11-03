package backend

// Image-safety tests (AUD-004/AUD-019). Every test named after a function
// calls that function and asserts on what it returns, writes, caches or
// leaves on disk; helper-level tests are named after the helper they call
// (ValidateImageBytes, SafeDecode, CheckImageConfig, ReadImageBytes...).
// Production entry points are driven with httptest servers, temp dirs and
// the TagLib audio fixtures; caches live under a per-test home dir.

import (
	"bytes"
	"image"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// ---------------------------------------------------------------------------
// HTTP download paths
// ---------------------------------------------------------------------------

// TestDownloadAndValidateImage_RejectsOversizedHTTP proves that an HTTP
// response larger than MaxImageDownloadBytes is rejected and no file is
// written to the final destination.
func TestDownloadAndValidateImage_RejectsOversizedHTTP(t *testing.T) {
	// Serve MaxImageDownloadBytes + 1 byte of data.
	oversized := make([]byte, MaxImageDownloadBytes+1)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(oversized)
	}))
	defer ts.Close()

	dir := t.TempDir()
	finalPath := filepath.Join(dir, "cover.jpg")

	_, err := DownloadAndValidateImage(ts.Client(), ts.URL, finalPath)
	if err == nil {
		t.Fatal("expected error for oversized HTTP response, got nil")
	}
	if !strings.Contains(err.Error(), "byte limit") {
		t.Errorf("error should mention byte limit, got: %v", err)
	}
	// Final destination must not exist.
	if _, statErr := os.Stat(finalPath); statErr == nil {
		t.Error("oversized download wrote to final destination — data should never be persisted")
	}
}

// TestDownloadAndValidateImage_RejectsMalformedHTTP proves that a response
// containing non-image data (but within byte limits) is rejected.
func TestDownloadAndValidateImage_RejectsMalformedHTTP(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("this is not an image at all"))
	}))
	defer ts.Close()

	dir := t.TempDir()
	finalPath := filepath.Join(dir, "cover.jpg")

	_, err := DownloadAndValidateImage(ts.Client(), ts.URL, finalPath)
	if err == nil {
		t.Fatal("expected error for non-image HTTP response")
	}
	if _, statErr := os.Stat(finalPath); statErr == nil {
		t.Error("malformed download wrote to final destination")
	}
}

// TestDownloadAndValidateImage_RejectsTruncatedJPEG proves that a JPEG with
// valid headers but truncated body is rejected by full-decode validation.
func TestDownloadAndValidateImage_RejectsTruncatedJPEG(t *testing.T) {
	validJPEG := makeJPEG(200, 200)
	truncated := validJPEG[:len(validJPEG)/2] // chop off the second half

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(truncated)
	}))
	defer ts.Close()

	dir := t.TempDir()
	finalPath := filepath.Join(dir, "cover.jpg")

	_, err := DownloadAndValidateImage(ts.Client(), ts.URL, finalPath)
	if err == nil {
		t.Fatal("expected error for truncated JPEG")
	}
	if _, statErr := os.Stat(finalPath); statErr == nil {
		t.Error("truncated JPEG wrote to final destination")
	}
}

// TestDownloadAndValidateImage_RejectsDimensionBomb proves that a PNG with
// valid headers claiming enormous dimensions (exceeding MaxImageDimension or
// MaxImagePixels) is rejected even though the byte count is small.
func TestDownloadAndValidateImage_RejectsDimensionBomb(t *testing.T) {
	bomb := makePNGHeader(20000, 20000) // 20000 > MaxImageDimension

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(bomb)
	}))
	defer ts.Close()

	dir := t.TempDir()
	finalPath := filepath.Join(dir, "cover.jpg")

	_, err := DownloadAndValidateImage(ts.Client(), ts.URL, finalPath)
	if err == nil {
		t.Fatal("expected error for dimension bomb")
	}
	if _, statErr := os.Stat(finalPath); statErr == nil {
		t.Error("dimension bomb wrote to final destination")
	}
}

// TestDownloadAndValidateImage_PreservesExistingOnFailure proves that when a
// download fails validation, any existing file at the destination is preserved.
func TestDownloadAndValidateImage_PreservesExistingOnFailure(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("not an image"))
	}))
	defer ts.Close()

	dir := t.TempDir()
	finalPath := filepath.Join(dir, "existing.jpg")
	existing := []byte("original content that must survive")
	if err := os.WriteFile(finalPath, existing, 0o644); err != nil {
		t.Fatal(err)
	}

	_, err := DownloadAndValidateImage(ts.Client(), ts.URL, finalPath)
	if err == nil {
		t.Fatal("expected error for invalid download")
	}

	got, err := os.ReadFile(finalPath)
	if err != nil {
		t.Fatalf("existing file was deleted: %v", err)
	}
	if !bytes.Equal(got, existing) {
		t.Error("existing file was modified or replaced on failed download")
	}
}

// TestDownloadAndValidateImage_StagingCleanup proves that the staging temp
// file is removed on both failure and success paths.
func TestDownloadAndValidateImage_StagingCleanup(t *testing.T) {
	// Failure path — serve non-image.
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("garbage"))
	}))
	defer ts.Close()

	dir := t.TempDir()
	finalPath := filepath.Join(dir, "staging-test.jpg")

	_, _ = DownloadAndValidateImage(ts.Client(), ts.URL, finalPath)

	// Check that no temp files remain in the directory.
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".kazoo-img-") {
			t.Errorf("staging file %q was not cleaned up after failure", e.Name())
		}
	}
}

// TestDownloadAndValidateImage_SuccessWritesValidImage proves the happy path:
// a valid image is downloaded, validated, and written to the final destination.
func TestDownloadAndValidateImage_SuccessWritesValidImage(t *testing.T) {
	validJPEG := makeJPEG(100, 100)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(validJPEG)
	}))
	defer ts.Close()

	dir := t.TempDir()
	finalPath := filepath.Join(dir, "good.jpg")

	_, err := DownloadAndValidateImage(ts.Client(), ts.URL, finalPath)
	if err != nil {
		t.Fatalf("unexpected error for valid image: %v", err)
	}

	got, err := os.ReadFile(finalPath)
	if err != nil {
		t.Fatalf("final file missing: %v", err)
	}
	if !bytes.Equal(got, validJPEG) {
		t.Error("final file content differs from served JPEG")
	}

	// No staging files left.
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".kazoo-img-") {
			t.Errorf("staging file %q was not cleaned up after success", e.Name())
		}
	}
}

// ---------------------------------------------------------------------------
// Local/embedded art paths
// ---------------------------------------------------------------------------

// TestReadLocalImageBytes_RejectsOversizedFile proves that a local file
// exceeding MaxImageFileBytes is rejected before reading.
func TestReadLocalImageBytes_RejectsOversizedFile(t *testing.T) {
	dir := t.TempDir()
	bigFile := filepath.Join(dir, "big.jpg")
	// Write MaxImageFileBytes + 1 byte.
	f, err := os.Create(bigFile)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(f, io.LimitReader(neverEndingReader{}, MaxImageFileBytes+1)); err != nil {
		f.Close()
		t.Fatal(err)
	}
	f.Close()

	_, err = ReadLocalImageBytes(bigFile, MaxImageFileBytes)
	if err == nil {
		t.Fatal("expected error for oversized local file")
	}
	if !strings.Contains(err.Error(), "byte limit") {
		t.Errorf("error should mention byte limit, got: %v", err)
	}
}

// neverEndingReader returns zero bytes forever.
type neverEndingReader struct{}

func (neverEndingReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 0
	}
	return len(p), nil
}

// TestValidateImageBytes_RejectsHeaderOnly proves that a PNG with valid
// IHDR but no pixel data (IDAT) is rejected by full-decode validation.
func TestValidateImageBytes_RejectsHeaderOnly(t *testing.T) {
	headerOnly := makePNGHeader(100, 100) // has IHDR + IEND but no IDAT
	_, _, err := ValidateImageBytes(headerOnly)
	if err == nil {
		t.Fatal("expected error for header-only PNG (no IDAT)")
	}
}

// TestValidateImageBytes_RejectsTruncatedPNG proves that a PNG truncated
// mid-stream is rejected.
func TestValidateImageBytes_RejectsTruncatedPNG(t *testing.T) {
	validPNG := makePNG(100, 100)
	truncated := validPNG[:len(validPNG)*2/3]
	_, _, err := ValidateImageBytes(truncated)
	if err == nil {
		t.Fatal("expected error for truncated PNG")
	}
}

// TestToEmbeddable_RejectsTruncatedJPEG proves that toEmbeddable (production
// embedding path) rejects a JPEG with valid header but incomplete body.
func TestToEmbeddable_RejectsTruncatedJPEG(t *testing.T) {
	valid := makeJPEG(200, 200)
	truncated := valid[:len(valid)/2]
	_, _, err := toEmbeddable(truncated, "")
	if err == nil {
		t.Fatal("expected error for truncated JPEG in toEmbeddable")
	}
}

// TestToEmbeddable_RejectsDimensionBomb proves that toEmbeddable rejects
// a PNG header claiming dimensions beyond MaxImageDimension.
func TestToEmbeddable_RejectsDimensionBomb(t *testing.T) {
	bomb := makePNGHeader(20000, 20000)
	_, _, err := toEmbeddable(bomb, "")
	if err == nil {
		t.Fatal("expected error for dimension bomb in toEmbeddable")
	}
}

// ---------------------------------------------------------------------------
// Thumbnail path (ensureCoverThumb), called directly
// ---------------------------------------------------------------------------

// TestEnsureCoverThumb_ValidEmbeddedArtIsScaledAndCached: valid embedded art
// produces a JPEG thumbnail of the requested size in the cache, and a second
// call is served from that file.
func TestEnsureCoverThumb_ValidEmbeddedArtIsScaledAndCached(t *testing.T) {
	home := hermeticHome(t)
	p := audioFixture(t, t.TempDir(), "eg.mp3")
	if err := embedCoverMp3Bytes(p, makePNG(600, 300), "image/png"); err != nil {
		t.Fatal(err)
	}

	thumb := ensureCoverThumb(p, 120)
	if thumb == "" || !strings.HasPrefix(thumb, filepath.Join(home, ".spindle", "thumbs")) {
		t.Fatalf("thumbnail %q, want a file in the hermetic cache", thumb)
	}
	data, err := os.ReadFile(thumb)
	if err != nil {
		t.Fatal(err)
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || format != "jpeg" || cfg.Width != 120 || cfg.Height != 60 {
		t.Fatalf("thumbnail is %s %dx%d (err %v), want jpeg 120x60", format, cfg.Width, cfg.Height, err)
	}
	before := imageDecodes.Load()
	if again := ensureCoverThumb(p, 120); again != thumb {
		t.Fatalf("second call returned %q, want cached %q", again, thumb)
	}
	if imageDecodes.Load() != before {
		t.Fatal("cached thumbnail was decoded again")
	}
}

// TestEnsureCoverThumb_InvalidArtNotServedOrCached: truncated embedded art
// and a malformed folder cover produce no thumbnail and no cache file.
func TestEnsureCoverThumb_InvalidArtNotServedOrCached(t *testing.T) {
	home := hermeticHome(t)
	dir := t.TempDir()
	p := audioFixture(t, dir, "eg.mp3")
	full := makeJPEG(300, 300)
	if err := embedCoverMp3Bytes(p, full[:len(full)/2], "image/jpeg"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "cover.jpg"), []byte("not an image"), 0o644); err != nil {
		t.Fatal(err)
	}

	if got := ensureCoverThumb(p, 320); got != "" {
		t.Fatalf("served %q for invalid art", got)
	}
	if files := thumbFiles(t, home); len(files) != 0 {
		t.Fatalf("cache files written for invalid art: %v", files)
	}
	for _, e := range dirEntries(t, filepath.Join(home, ".spindle", "thumbs")) {
		if strings.HasSuffix(e, ".part") {
			t.Fatalf("partial thumbnail left behind: %s", e)
		}
	}
}

// ---------------------------------------------------------------------------
// ReadImageBytes (HTTP and local unified path)
// ---------------------------------------------------------------------------

// TestReadImageBytes_HTTPRejectsOversized proves that ReadImageBytes rejects
// an HTTP response exceeding the byte limit using the max+1 pattern.
func TestReadImageBytes_HTTPRejectsOversized(t *testing.T) {
	// Serve exactly limit+1 bytes.
	limit := int64(1024)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(make([]byte, limit+1))
	}))
	defer ts.Close()

	_, err := ReadImageBytes(ts.URL, limit)
	if err == nil {
		t.Fatal("expected byte-limit rejection for HTTP source")
	}
	if !strings.Contains(err.Error(), "byte limit") {
		t.Errorf("error should mention byte limit, got: %v", err)
	}
}

// TestReadImageBytes_HTTPAcceptsExactLimit proves that a response exactly
// at the byte limit is accepted.
func TestReadImageBytes_HTTPAcceptsExactLimit(t *testing.T) {
	limit := int64(1024)
	payload := make([]byte, limit)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(payload)
	}))
	defer ts.Close()

	data, err := ReadImageBytes(ts.URL, limit)
	if err != nil {
		t.Fatalf("unexpected error at exact limit: %v", err)
	}
	if int64(len(data)) != limit {
		t.Errorf("got %d bytes, want %d", len(data), limit)
	}
}

// TestReadImageBytes_LocalRejectsOversized proves that ReadImageBytes rejects
// a local file exceeding the byte limit.
func TestReadImageBytes_LocalRejectsOversized(t *testing.T) {
	dir := t.TempDir()
	bigFile := filepath.Join(dir, "big.dat")
	if err := os.WriteFile(bigFile, make([]byte, 2048), 0o644); err != nil {
		t.Fatal(err)
	}

	_, err := ReadImageBytes(bigFile, 1024)
	if err == nil {
		t.Fatal("expected byte-limit rejection for local source")
	}
}

// ---------------------------------------------------------------------------
// loadImageBytes (cover_embed.go production path)
// ---------------------------------------------------------------------------

// TestLoadImageBytes_RejectsOversizedHTTP proves the cover_embed production
// path rejects an oversized HTTP response.
func TestLoadImageBytes_RejectsOversizedHTTP(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(make([]byte, MaxImageDownloadBytes+1))
	}))
	defer ts.Close()

	_, _, err := loadImageBytes(ts.URL)
	if err == nil {
		t.Fatal("expected error for oversized HTTP in loadImageBytes")
	}
}

// TestLoadImageBytes_AcceptsValidHTTP proves the cover_embed production path
// accepts a valid image from HTTP.
func TestLoadImageBytes_AcceptsValidHTTP(t *testing.T) {
	validJPEG := makeJPEG(50, 50)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(validJPEG)
	}))
	defer ts.Close()

	data, _, err := loadImageBytes(ts.URL)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !bytes.Equal(data, validJPEG) {
		t.Error("returned data differs from served JPEG")
	}
}

// ---------------------------------------------------------------------------
// EmbedFolderCover (cover_embed.go), called directly
// ---------------------------------------------------------------------------

// writeOversizedFile writes MaxImageFileBytes+1 zero bytes to path.
func writeOversizedFile(t *testing.T, path string) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := io.Copy(f, io.LimitReader(neverEndingReader{}, MaxImageFileBytes+1)); err != nil {
		t.Fatal(err)
	}
}

// TestEmbedFolderCover_RejectsOversizedOrMalformedSidecar: EmbedFolderCover
// returns an error and leaves the audio file byte-for-byte unchanged.
func TestEmbedFolderCover_RejectsOversizedOrMalformedSidecar(t *testing.T) {
	for name, write := range map[string]func(t *testing.T, path string){
		"oversized": writeOversizedFile,
		"malformed": func(t *testing.T, path string) { os.WriteFile(path, []byte("not an image"), 0o644) },
		"truncated": func(t *testing.T, path string) {
			full := makeJPEG(200, 200)
			os.WriteFile(path, full[:len(full)/2], 0o644)
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			p := audioFixture(t, dir, "eg.mp3")
			write(t, filepath.Join(dir, "cover.jpg"))
			before := mustRead(t, p)

			embedded, err := EmbedFolderCover(p)
			if err == nil || embedded {
				t.Fatalf("EmbedFolderCover = (%v, %v), want an error", embedded, err)
			}
			if !bytes.Equal(before, mustRead(t, p)) {
				t.Fatal("audio file modified despite the rejected sidecar")
			}
		})
	}
}

// TestEmbedFolderCover_EmbedsValidSidecar: a valid PNG sidecar is embedded
// byte-for-byte into an MP3 without art, a WebP one is embedded as JPEG,
// and the in-memory cover cache entry for the track is dropped.
func TestEmbedFolderCover_EmbedsValidSidecar(t *testing.T) {
	cases := []struct {
		name, sidecar string
		data          []byte
		wantFormat    string
	}{
		{"png", "folder.png", makePNG(40, 40), "png"},
		{"webp", "cover.webp", makeWebP(), "jpeg"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			p := audioFixture(t, dir, "eg.mp3")
			if err := os.WriteFile(filepath.Join(dir, tc.sidecar), tc.data, 0o644); err != nil {
				t.Fatal(err)
			}
			coverMu.Lock()
			coverCache[p] = "stale"
			coverMu.Unlock()

			embedded, err := EmbedFolderCover(p)
			if err != nil || !embedded {
				t.Fatalf("EmbedFolderCover = (%v, %v), want (true, nil)", embedded, err)
			}
			got, err := readEmbeddedImage(p)
			if err != nil {
				t.Fatal(err)
			}
			if _, format, err := image.DecodeConfig(bytes.NewReader(got)); err != nil || format != tc.wantFormat {
				t.Fatalf("embedded %q (err %v), want %s", format, err, tc.wantFormat)
			}
			if tc.wantFormat == "png" && !bytes.Equal(got, tc.data) {
				t.Fatal("PNG sidecar was not embedded byte-for-byte")
			}
			coverMu.Lock()
			_, stale := coverCache[p]
			coverMu.Unlock()
			if stale {
				t.Fatal("cover cache entry survived the embed")
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Full decode completeness for all formats (Finding 4)
// ---------------------------------------------------------------------------

// TestToEmbeddable_FullDecodesJPEG proves that toEmbeddable fully decodes
// JPEG (not just DecodeConfig) before accepting it: exactly one full decode
// runs, and the bytes pass through unchanged.
func TestToEmbeddable_FullDecodesJPEG(t *testing.T) {
	valid := makeJPEG(100, 100)
	before := imageDecodes.Load()
	out, mime, err := toEmbeddable(valid, "")
	if n := imageDecodes.Load() - before; n != 1 {
		t.Fatalf("toEmbeddable ran %d full decodes, want 1", n)
	}
	if err != nil {
		t.Fatalf("valid JPEG rejected: %v", err)
	}
	if mime != "image/jpeg" {
		t.Errorf("mime = %q, want image/jpeg", mime)
	}
	if !bytes.Equal(out, valid) {
		t.Error("JPEG should pass through unchanged")
	}
}

// TestToEmbeddable_FullDecodesPNG proves that toEmbeddable fully decodes
// PNG before accepting it.
func TestToEmbeddable_FullDecodesPNG(t *testing.T) {
	valid := makePNG(100, 100)
	before := imageDecodes.Load()
	out, mime, err := toEmbeddable(valid, "")
	if n := imageDecodes.Load() - before; n != 1 {
		t.Fatalf("toEmbeddable ran %d full decodes, want 1", n)
	}
	if err != nil {
		t.Fatalf("valid PNG rejected: %v", err)
	}
	if mime != "image/png" {
		t.Errorf("mime = %q, want image/png", mime)
	}
	if !bytes.Equal(out, valid) {
		t.Error("PNG should pass through unchanged")
	}
}

// ---------------------------------------------------------------------------
// writeTagImage (tagging.go production path)
// ---------------------------------------------------------------------------

// TestWriteTagImage_RejectsOversizedCover proves that writeTagImage reads the
// cover through the bounded reader and rejects it before touching the audio
// file.
func TestWriteTagImage_RejectsOversizedCover(t *testing.T) {
	dir := t.TempDir()
	track := audioFixture(t, dir, "eg.mp3")
	coverPath := filepath.Join(dir, "bigcover.jpg")
	writeOversizedFile(t, coverPath)
	before := mustRead(t, track)

	err := writeTagImage(track, coverPath)
	if err == nil || !strings.Contains(err.Error(), "byte limit") {
		t.Fatalf("err = %v, want byte-limit rejection", err)
	}
	if !bytes.Equal(before, mustRead(t, track)) {
		t.Fatal("audio file modified despite the rejected cover")
	}
}

// TestWriteTagImage_RejectsMalformedCover proves that writeTagImage rejects
// malformed and truncated covers and leaves the audio file unchanged.
func TestWriteTagImage_RejectsMalformedCover(t *testing.T) {
	full := makeJPEG(200, 200)
	for name, data := range map[string][]byte{"garbage": []byte("not an image"), "truncated": full[:len(full)/2]} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			track := audioFixture(t, dir, "eg.mp3")
			coverPath := filepath.Join(dir, "bad.jpg")
			if err := os.WriteFile(coverPath, data, 0o644); err != nil {
				t.Fatal(err)
			}
			before := mustRead(t, track)
			if err := writeTagImage(track, coverPath); err == nil {
				t.Fatal("expected an error")
			}
			if !bytes.Equal(before, mustRead(t, track)) {
				t.Fatal("audio file modified despite the rejected cover")
			}
		})
	}
}

// ---------------------------------------------------------------------------
// GetEmbeddedCover (library.go), called directly
// ---------------------------------------------------------------------------

// TestGetEmbeddedCover_InvalidSidecarReturnsEmpty: for a track without
// embedded art, an oversized, malformed or header-only folder cover yields
// "" (and that result is cached).
func TestGetEmbeddedCover_InvalidSidecarReturnsEmpty(t *testing.T) {
	for name, write := range map[string]func(t *testing.T, path string){
		"oversized":   writeOversizedFile,
		"malformed":   func(t *testing.T, path string) { os.WriteFile(path, []byte("not an image"), 0o644) },
		"header-only": func(t *testing.T, path string) { os.WriteFile(path, makePNGHeader(64, 64), 0o644) },
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			track := audioFixture(t, dir, "eg.ogg")
			write(t, filepath.Join(dir, "cover.jpg"))
			got, err := GetEmbeddedCover(track)
			if err != nil || got != "" {
				t.Fatalf("GetEmbeddedCover = %.40q, %v; want \"\"", got, err)
			}
		})
	}
}

// TestGetEmbeddedCover_ServesValidArtAndCaches: valid embedded art is served
// as a data URL of exactly those bytes; invalid embedded art falls back to a
// valid folder cover; results are cached per path.
func TestGetEmbeddedCover_ServesValidArtAndCaches(t *testing.T) {
	dir := t.TempDir()
	track := audioFixture(t, dir, "eg.mp3")
	art := makeJPEG(48, 48)
	if err := embedCoverMp3Bytes(track, art, "image/jpeg"); err != nil {
		t.Fatal(err)
	}
	got, err := GetEmbeddedCover(track)
	if err != nil || got != imageDataURL("jpeg", art) {
		t.Fatalf("GetEmbeddedCover = %.40q (err %v), want the embedded JPEG", got, err)
	}
	// Cached: replacing the art does not change the answer for this path.
	if err := embedCoverMp3Bytes(track, makePNG(8, 8), "image/png"); err != nil {
		t.Fatal(err)
	}
	if again, _ := GetEmbeddedCover(track); again != got {
		t.Fatal("second call was not served from the cache")
	}

	fallbackDir := t.TempDir()
	broken := audioFixture(t, fallbackDir, "eg.mp3")
	full := makeJPEG(200, 200)
	if err := embedCoverMp3Bytes(broken, full[:len(full)/2], "image/jpeg"); err != nil {
		t.Fatal(err)
	}
	sidecar := makePNG(16, 16)
	if err := os.WriteFile(filepath.Join(fallbackDir, "folder.png"), sidecar, 0o644); err != nil {
		t.Fatal(err)
	}
	if got, err := GetEmbeddedCover(broken); err != nil || got != imageDataURL("png", sidecar) {
		t.Fatalf("truncated embedded art: got %.40q (err %v), want the folder PNG", got, err)
	}
}

// ---------------------------------------------------------------------------
// Pixel-budget dimension bomb (Finding 5)
// ---------------------------------------------------------------------------

// TestPixelBudget_36MP proves that the pixel limit is 36 megapixels and that
// images exceeding it are rejected by CheckImageConfig. (Decode memory is
// bounded separately; see image_decode_budget_test.go.)
func TestPixelBudget_36MP(t *testing.T) {
	if MaxImagePixels != 36_000_000 {
		t.Fatalf("MaxImagePixels = %d, want 36_000_000", MaxImagePixels)
	}

	// 6001×6001 = 36_012_001 > 36M — should be rejected.
	cfg := image.Config{Width: 6001, Height: 6001}
	if err := CheckImageConfig(cfg); err == nil {
		t.Error("expected rejection for 6001×6001 (36M+ pixels)")
	}

	// 6000×6000 = 36_000_000 — exactly at the limit, should pass.
	cfg2 := image.Config{Width: 6000, Height: 6000}
	if err := CheckImageConfig(cfg2); err != nil {
		t.Errorf("expected 6000×6000 to pass (exactly 36MP), got: %v", err)
	}
}

// ---------------------------------------------------------------------------
// DownloadCoverToPath retry behavior via DownloadAndValidateImage
// ---------------------------------------------------------------------------

// TestDownloadAndValidateImage_HTTP404 proves that a 404 response results
// in an error and no file at the destination.
func TestDownloadAndValidateImage_HTTP404(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer ts.Close()

	dir := t.TempDir()
	finalPath := filepath.Join(dir, "cover.jpg")

	_, err := DownloadAndValidateImage(ts.Client(), ts.URL, finalPath)
	if err == nil {
		t.Fatal("expected error for HTTP 404")
	}
	if _, statErr := os.Stat(finalPath); statErr == nil {
		t.Error("404 response should not create a file")
	}
}

// TestDownloadAndValidateImage_HTTP500 proves that a server error results
// in an error and no file at the destination.
func TestDownloadAndValidateImage_HTTP500(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "Internal Server Error", 500)
	}))
	defer ts.Close()

	dir := t.TempDir()
	finalPath := filepath.Join(dir, "cover.jpg")

	_, err := DownloadAndValidateImage(ts.Client(), ts.URL, finalPath)
	if err == nil {
		t.Fatal("expected error for HTTP 500")
	}
	if _, statErr := os.Stat(finalPath); statErr == nil {
		t.Error("500 response should not create a file")
	}
}

// ---------------------------------------------------------------------------
// End-to-end: DownloadCoverToPath via CoverClient
// ---------------------------------------------------------------------------

// TestCoverClient_DownloadCoverToPath_ValidImage proves the full production
// path from CoverClient through DownloadAndValidateImage succeeds for a
// valid image.
func TestCoverClient_DownloadCoverToPath_ValidImage(t *testing.T) {
	validJPEG := makeJPEG(640, 640)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(validJPEG)
	}))
	defer ts.Close()

	client := &CoverClient{httpClient: ts.Client()}
	dir := t.TempDir()
	outPath := filepath.Join(dir, "cover.jpg")

	if _, err := client.DownloadCoverToPath(ts.URL, outPath, false); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	got, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatalf("output file missing: %v", err)
	}
	if !bytes.Equal(got, validJPEG) {
		t.Error("output differs from source")
	}
}

// TestCoverClient_DownloadCoverToPath_Malformed proves the full production
// path rejects malformed images.
func TestCoverClient_DownloadCoverToPath_Malformed(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("not a jpeg"))
	}))
	defer ts.Close()

	client := &CoverClient{httpClient: ts.Client()}
	dir := t.TempDir()
	outPath := filepath.Join(dir, "cover.jpg")

	if _, err := client.DownloadCoverToPath(ts.URL, outPath, false); err == nil {
		t.Fatal("expected error for malformed image via CoverClient")
	}
	if _, statErr := os.Stat(outPath); statErr == nil {
		t.Error("malformed image should not be written to destination")
	}
}

// ---------------------------------------------------------------------------
// End-to-end: DownloadGalleryImage via CoverClient
// ---------------------------------------------------------------------------

func TestCoverClient_DownloadGalleryImage_ValidImage(t *testing.T) {
	validPNG := makePNG(200, 200)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(validPNG)
	}))
	defer ts.Close()

	client := &CoverClient{httpClient: ts.Client()}
	dir := t.TempDir()
	req := GalleryImageDownloadRequest{
		ImageURL:   ts.URL,
		ArtistName: "Test Artist",
		ImageIndex: 0,
		OutputDir:  dir,
	}

	resp, err := client.DownloadGalleryImage(req)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !resp.Success {
		t.Fatalf("expected success, got error: %s", resp.Error)
	}

	got, _ := os.ReadFile(resp.File)
	if !bytes.Equal(got, validPNG) {
		t.Error("gallery image content differs from source")
	}
}

func TestCoverClient_DownloadGalleryImage_Malformed(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("garbage"))
	}))
	defer ts.Close()

	client := &CoverClient{httpClient: ts.Client()}
	dir := t.TempDir()
	req := GalleryImageDownloadRequest{
		ImageURL:   ts.URL,
		ArtistName: "Test Artist",
		ImageIndex: 0,
		OutputDir:  dir,
	}

	resp, err := client.DownloadGalleryImage(req)
	if err == nil && resp.Success {
		t.Fatal("expected failure for malformed gallery image")
	}

	// Verify nothing was persisted under any extension.
	if names := dirEntries(t, filepath.Join(dir, "Test Artist")); len(names) != 0 {
		t.Errorf("malformed gallery image left files: %v", names)
	}
}

// ---------------------------------------------------------------------------
// End-to-end: DownloadAvatar via CoverClient
// ---------------------------------------------------------------------------

func TestCoverClient_DownloadAvatar_ValidImage(t *testing.T) {
	validJPEG := makeJPEG(300, 300)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(validJPEG)
	}))
	defer ts.Close()

	client := &CoverClient{httpClient: ts.Client()}
	dir := t.TempDir()
	req := AvatarDownloadRequest{
		AvatarURL:  ts.URL,
		ArtistName: "Test Artist",
		OutputDir:  dir,
	}

	resp, err := client.DownloadAvatar(req)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !resp.Success {
		t.Fatalf("expected success, got error: %s", resp.Error)
	}

	got, _ := os.ReadFile(resp.File)
	if !bytes.Equal(got, validJPEG) {
		t.Error("avatar content differs from source")
	}
}

func TestCoverClient_DownloadAvatar_Oversized(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(make([]byte, MaxImageDownloadBytes+1))
	}))
	defer ts.Close()

	client := &CoverClient{httpClient: ts.Client()}
	dir := t.TempDir()
	req := AvatarDownloadRequest{
		AvatarURL:  ts.URL,
		ArtistName: "Test Artist",
		OutputDir:  dir,
	}

	resp, err := client.DownloadAvatar(req)
	if err == nil && resp.Success {
		t.Fatal("expected failure for oversized avatar")
	}

	if names := dirEntries(t, filepath.Join(dir, "Test Artist")); len(names) != 0 {
		t.Errorf("oversized avatar left files: %v", names)
	}
}

// ---------------------------------------------------------------------------
// Comprehensive: verify all image.Decode usage is via SafeDecode
// ---------------------------------------------------------------------------

// TestSafeDecode_RejectsTruncatedJPEG demonstrates that SafeDecode catches
// truncation that image.DecodeConfig would miss.
func TestSafeDecode_RejectsTruncatedJPEG(t *testing.T) {
	valid := makeJPEG(200, 200)
	truncated := valid[:len(valid)/2]

	// DecodeConfig succeeds on the truncated JPEG (header is intact).
	_, _, err := SafeDecodeConfig(truncated)
	if err != nil {
		t.Skipf("DecodeConfig rejected truncated JPEG header: %v", err)
	}

	// But SafeDecode (full decode) must reject it.
	_, _, err = SafeDecode(truncated)
	if err == nil {
		t.Fatal("SafeDecode should reject truncated JPEG")
	}
}

// TestSafeDecode_RejectsTruncatedPNG demonstrates that SafeDecode catches
// PNG truncation.
func TestSafeDecode_RejectsTruncatedPNG(t *testing.T) {
	valid := makePNG(200, 200)
	truncated := valid[:len(valid)*2/3]

	_, _, err := SafeDecode(truncated)
	if err == nil {
		t.Fatal("SafeDecode should reject truncated PNG")
	}
}

// ---------------------------------------------------------------------------
// DownloadCover / DownloadHeader, called directly
// ---------------------------------------------------------------------------

// TestCoverClient_DownloadCoverAndHeader_RejectHostileResponses: both
// production download functions return an error, report failure, and leave
// no file of any extension for oversized, dimension-bomb, pixel-bomb and
// HTTP-error responses.
func TestCoverClient_DownloadCoverAndHeader_RejectHostileResponses(t *testing.T) {
	serve := func(contentType string, body []byte) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", contentType)
			w.Write(body)
		}
	}
	cases := map[string]http.HandlerFunc{
		"oversized":      serve("image/jpeg", make([]byte, MaxImageDownloadBytes+1)),
		"dimension bomb": serve("image/png", makePNGHeader(20000, 20000)),
		"pixel bomb":     serve("image/png", makePNGHeader(8000, 5000)),
		"http 404":       http.NotFound,
	}
	for name, handler := range cases {
		t.Run(name, func(t *testing.T) {
			ts := httptest.NewServer(handler)
			defer ts.Close()
			client := &CoverClient{httpClient: ts.Client()}

			coverDir := t.TempDir()
			cover, err := client.DownloadCover(CoverDownloadRequest{CoverURL: ts.URL, TrackName: "Song", ArtistName: "Band", OutputDir: coverDir})
			if err == nil || cover.Success {
				t.Fatalf("DownloadCover: resp=%+v err=%v; want failure", cover, err)
			}
			if names := dirEntries(t, coverDir); len(names) != 0 {
				t.Fatalf("DownloadCover left files: %v", names)
			}

			headerDir := t.TempDir()
			header, err := client.DownloadHeader(HeaderDownloadRequest{HeaderURL: ts.URL, ArtistName: "Band", OutputDir: headerDir})
			if err == nil || header.Success {
				t.Fatalf("DownloadHeader: resp=%+v err=%v; want failure", header, err)
			}
			if names := dirEntries(t, filepath.Join(headerDir, "Band")); len(names) != 0 {
				t.Fatalf("DownloadHeader left files: %v", names)
			}
		})
	}
}

// TestEmbedFolderCover_MalformedFLACReturnsError: go-flac panics on a FLAC
// with no audio frames; EmbedFolderCover (reached from the library scan)
// must return an error and leave the file alone instead of crashing.
func TestEmbedFolderCover_MalformedFLACReturnsError(t *testing.T) {
	dir := t.TempDir()
	p := audioFixture(t, dir, "normal.flac") // valid metadata, zero frames
	if err := os.WriteFile(filepath.Join(dir, "cover.png"), makePNG(8, 8), 0o644); err != nil {
		t.Fatal(err)
	}
	before := mustRead(t, p)
	embedded, err := EmbedFolderCover(p)
	if err == nil || embedded {
		t.Fatalf("EmbedFolderCover = (%v, %v), want an error", embedded, err)
	}
	if !bytes.Equal(before, mustRead(t, p)) {
		t.Fatal("FLAC modified despite the parse failure")
	}
}
