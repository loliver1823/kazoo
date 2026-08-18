package backend

// Centralised image safety limits. Every downloaded or embedded image decode
// path in the application MUST use these checks before calling image.Decode
// or allocating pixel buffers. This prevents decompression bombs and
// resource-exhaustion attacks (AUD-004, AUD-019).

import (
	"bytes"
	"fmt"
	"image"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"
)

const imageHTTPTimeout = 30 * time.Second

const (
	// MaxImageDownloadBytes caps the size of an image downloaded over HTTP.
	// Covers, avatars, headers, and gallery images are all JPEG/PNG/WebP at
	// resolutions ≤ 3000×3000; 30 MB is generous.
	MaxImageDownloadBytes int64 = 30 << 20 // 30 MB

	// MaxImageFileBytes caps the size of a local image read into memory for
	// decoding or embedding. Same budget as downloads.
	MaxImageFileBytes int64 = 30 << 20 // 30 MB

	// MaxImageDimension is the largest width or height the decoder will
	// accept. 8192 px covers ultra-high-res artwork (8K) without enabling
	// decompression bombs.
	MaxImageDimension = 8192

	// MaxImagePixels is the total pixel budget (width × height) the
	// decoder will accept. Album art tops out around 3000×3000 (9 MP);
	// 36 megapixels (≈ 144 MB at RGBA) provides headroom for oversized
	// scans while keeping single-image memory bounded. With concurrent
	// requests each allocating one decode buffer, 144 MB is manageable
	// on any desktop — 10 concurrent decodes use under 1.5 GB.
	MaxImagePixels int64 = 36_000_000
)

// CheckImageConfig validates that an image's decoded dimensions are within
// safe limits. Call this on the result of image.DecodeConfig BEFORE calling
// image.Decode — DecodeConfig only reads the header, so the cost is minimal
// even for a malicious file.
func CheckImageConfig(cfg image.Config) error {
	if cfg.Width <= 0 || cfg.Height <= 0 {
		return fmt.Errorf("invalid image dimensions: %d×%d", cfg.Width, cfg.Height)
	}
	if cfg.Width > MaxImageDimension || cfg.Height > MaxImageDimension {
		return fmt.Errorf("image too large: %d×%d exceeds %d px limit",
			cfg.Width, cfg.Height, MaxImageDimension)
	}
	if int64(cfg.Width)*int64(cfg.Height) > MaxImagePixels {
		return fmt.Errorf("image too many pixels: %d×%d = %d exceeds %d limit",
			cfg.Width, cfg.Height, int64(cfg.Width)*int64(cfg.Height), MaxImagePixels)
	}
	return nil
}

// SafeDecodeConfig reads an image header and validates its dimensions.
// Returns the config and format string on success.
func SafeDecodeConfig(data []byte) (image.Config, string, error) {
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return cfg, format, fmt.Errorf("not a readable image: %w", err)
	}
	if err := CheckImageConfig(cfg); err != nil {
		return cfg, format, err
	}
	return cfg, format, nil
}

// SafeDecode fully decodes image bytes after validating the header
// dimensions. A successful return means the image is complete, well-formed,
// and within resource limits. This is the ONLY image.Decode wrapper that
// should be used in the application — calling image.Decode directly bypasses
// safety checks.
func SafeDecode(data []byte) (image.Image, string, error) {
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, "", fmt.Errorf("not a readable image: %w", err)
	}
	if err := CheckImageConfig(cfg); err != nil {
		return nil, format, err
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, format, fmt.Errorf("image decode failed (truncated or corrupt): %w", err)
	}
	return img, format, nil
}

// SafeDecodeReader reads up to maxBytes from r into memory, then decodes
// with dimension checks. Useful when the source is a file or other reader.
func SafeDecodeReader(r io.Reader, maxBytes int64) (image.Image, string, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if err != nil {
		return nil, "", err
	}
	if int64(len(data)) > maxBytes {
		return nil, "", fmt.Errorf("image exceeds %d byte limit", maxBytes)
	}
	return SafeDecode(data)
}

// ReadImageBytes reads image bytes from an HTTP URL, local path, or raw
// byte slice, enforcing the byte limit. For HTTP sources it rejects (not
// truncates) responses that exceed the limit by reading maxBytes+1.
func ReadImageBytes(source string, maxBytes int64) ([]byte, error) {
	if isHTTP(source) {
		client := &http.Client{Timeout: imageHTTPTimeout}
		resp, err := client.Get(source)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		if resp.StatusCode != 200 {
			return nil, fmt.Errorf("download failed: HTTP %d", resp.StatusCode)
		}
		data, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
		if err != nil {
			return nil, err
		}
		if int64(len(data)) > maxBytes {
			return nil, fmt.Errorf("image exceeds %d byte limit", maxBytes)
		}
		return data, nil
	}
	return ReadLocalImageBytes(source, maxBytes)
}

// ReadLocalImageBytes reads a local file with a byte-size cap. The file
// size is checked before reading so oversized files fail fast without
// partial allocation.
func ReadLocalImageBytes(path string, maxBytes int64) ([]byte, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if fi.Size() > maxBytes {
		return nil, fmt.Errorf("image file %q exceeds %d byte limit", path, maxBytes)
	}
	return os.ReadFile(path)
}

// ValidateImageBytes fully decodes data to confirm it is a complete,
// well-formed image within dimension and pixel limits. Returns the decoded
// config and format. Use this to gate persistence — never write image bytes
// to a final destination without a successful call to this function.
func ValidateImageBytes(data []byte) (image.Config, string, error) {
	cfg, format, err := SafeDecodeConfig(data)
	if err != nil {
		return cfg, format, err
	}
	// Full decode proves the image is not truncated or corrupt.
	if _, _, err := image.Decode(bytes.NewReader(data)); err != nil {
		return cfg, format, fmt.Errorf("image decode failed (truncated or corrupt): %w", err)
	}
	return cfg, format, nil
}

// LimitedCopy copies from src to dst with a byte limit. Returns an error if
// the source exceeds the limit. The caller is responsible for closing both.
func LimitedCopy(dst io.Writer, src io.Reader, maxBytes int64) (int64, error) {
	n, err := io.Copy(dst, io.LimitReader(src, maxBytes+1))
	if n > maxBytes {
		return n, fmt.Errorf("download exceeds %d byte limit", maxBytes)
	}
	return n, err
}

// DownloadAndValidateImage downloads an image from a URL to a staging file,
// validates it (byte limit, format magic, full decode, dimension checks),
// and atomically renames it to finalPath on success. On any failure, the
// staging file is removed and any existing finalPath is preserved.
func DownloadAndValidateImage(httpClient *http.Client, url, finalPath string) error {
	dir := filepath.Dir(finalPath)
	staging, err := os.CreateTemp(dir, ".kazoo-img-*.tmp")
	if err != nil {
		return fmt.Errorf("failed to create staging file: %w", err)
	}
	stagingPath := staging.Name()
	defer func() {
		staging.Close()
		os.Remove(stagingPath) // no-op if already renamed
	}()

	resp, err := httpClient.Get(url)
	if err != nil {
		return fmt.Errorf("download failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download failed: HTTP %d", resp.StatusCode)
	}

	if _, err := LimitedCopy(staging, resp.Body, MaxImageDownloadBytes); err != nil {
		return err
	}
	staging.Close()

	// Re-read the staged file for validation.
	data, err := os.ReadFile(stagingPath)
	if err != nil {
		return fmt.Errorf("failed to read staged image: %w", err)
	}
	if _, _, err := ValidateImageBytes(data); err != nil {
		return fmt.Errorf("downloaded image is invalid: %w", err)
	}

	// Atomic replace.
	if err := os.Rename(stagingPath, finalPath); err != nil {
		return fmt.Errorf("failed to install image: %w", err)
	}
	return nil
}

// isHTTP returns true if source looks like an HTTP(S) URL.
func isHTTP(s string) bool {
	return len(s) > 8 && (s[:7] == "http://" || s[:8] == "https://")
}
