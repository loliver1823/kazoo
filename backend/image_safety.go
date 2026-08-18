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
)

const (
	// MaxImageDownloadBytes caps the size of an image downloaded over HTTP.
	// Covers, avatars, headers, and gallery images are all JPEG/PNG/WebP at
	// resolutions ≤ 3000×3000; 30 MB is generous.
	MaxImageDownloadBytes int64 = 30 << 20 // 30 MB

	// MaxImageFileBytes caps the size of a local image read into memory for
	// decoding or embedding. Same budget as downloads.
	MaxImageFileBytes int64 = 30 << 20 // 30 MB

	// MaxImageDimension is the largest width or height the decoder will
	// accept. 16384 px covers ultra-high-res artwork without enabling
	// decompression bombs.
	MaxImageDimension = 16384

	// MaxImagePixels is the total pixel budget (width × height) the
	// decoder will accept. 100 megapixels (≈ 400 MB at RGBA) is far
	// beyond any legitimate cover art.
	MaxImagePixels = 100_000_000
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

// SafeDecode decodes image bytes after validating the header dimensions.
// This is the ONLY image.Decode wrapper that should be used in the
// application — calling image.Decode directly bypasses safety checks.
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
		return nil, format, err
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

// LimitedCopy copies from src to dst with a byte limit. Returns an error if
// the source exceeds the limit. The caller is responsible for closing both.
func LimitedCopy(dst io.Writer, src io.Reader, maxBytes int64) (int64, error) {
	n, err := io.Copy(dst, io.LimitReader(src, maxBytes+1))
	if n > maxBytes {
		return n, fmt.Errorf("download exceeds %d byte limit", maxBytes)
	}
	return n, err
}
