package backend

// Decode memory budget (AUD-004/AUD-019, blocker 6).
//
// The pixel limit alone does not bound decoder memory: bytes per pixel vary
// by an order of magnitude between formats. For the decoders Kazoo uses
// (Go's image/jpeg, image/png, image/gif and x/image/webp):
//
//   - baseline JPEG 4:2:0 allocates ~1.5 B/px; 4:4:4 ~3 B/px;
//   - progressive JPEG additionally keeps every DCT coefficient
//     (64 int32 per 8x8 block = 4 B per component sample);
//   - 4-component (CMYK/YCCK) JPEG keeps four planes and then builds a
//     4 B/px CMYK image; 3-component RGB JPEG is converted to 4 B/px RGBA;
//   - PNG decodes to 1 (paletted), 4 (8-bit) or 8 (16-bit) B/px, and Adam7
//     interlacing allocates every pass image as well as the final image;
//   - lossless WebP decodes to a 4 B/px buffer and some transforms allocate
//     a second one; lossy WebP is 4:2:0 YCbCr plus an alpha plane, and a
//     lossless-coded alpha plane is decoded as a full VP8L image first.
//
// decodeCost turns the header into a conservative estimate of what the
// decoder will allocate, SafeDecodeConfig rejects anything over
// MaxImageDecodeBytes before a pixel buffer exists, and withDecodedImage
// lets at most maxConcurrentDecodes decodes (and their callers' use of the
// pixels) run at once. Worst-case decode memory is therefore
// maxConcurrentDecodes x MaxImageDecodeBytes (512 MiB). The estimate is
// checked against measured allocations in image_decode_budget_test.go.

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"sync/atomic"
)

const (
	// MaxImageDecodeBytes caps the memory a single decode may allocate, as
	// estimated by decodeCost from the image header.
	MaxImageDecodeBytes int64 = 256 << 20

	// maxConcurrentDecodes bounds how many full decodes, together with the
	// callers' use of the decoded pixels, can be in flight at once.
	maxConcurrentDecodes = 2

	// decodeOverheadBytes covers fixed decoder state (Huffman and
	// quantisation tables, zlib window, row buffers, VP8 per-macroblock
	// state) on top of the per-pixel estimate.
	decodeOverheadBytes int64 = 1 << 20
)

var decodeSlots = make(chan struct{}, maxConcurrentDecodes)

// imageDecodes counts full decodes; tests use it to prove a code path
// decodes once.
var imageDecodes atomic.Int64

// withDecodedImage validates data with SafeDecodeConfig (format allowlist,
// dimension/pixel limits, decode-cost budget), then fully decodes it while
// holding one of maxConcurrentDecodes slots and calls use (if non-nil) with
// the decoded image before releasing the slot. use must not retain img.
// This is the only place the application calls image.Decode.
func withDecodedImage(data []byte, use func(img image.Image, format string) error) (image.Config, string, error) {
	cfg, format, err := SafeDecodeConfig(data)
	if err != nil {
		return cfg, format, err
	}
	decodeSlots <- struct{}{}
	defer func() { <-decodeSlots }()

	imageDecodes.Add(1)
	img, decodedFormat, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return cfg, format, fmt.Errorf("image decode failed (truncated or corrupt): %w", err)
	}
	if b := img.Bounds(); decodedFormat != format || b.Dx() != cfg.Width || b.Dy() != cfg.Height {
		return cfg, format, fmt.Errorf("decoded image (%s %dx%d) does not match its header (%s %dx%d)",
			decodedFormat, b.Dx(), b.Dy(), format, cfg.Width, cfg.Height)
	}
	if use != nil {
		if err := use(img, format); err != nil {
			return cfg, format, err
		}
	}
	return cfg, format, nil
}

// checkDecodeBudget rejects an image whose estimated decode memory exceeds
// MaxImageDecodeBytes.
func checkDecodeBudget(data []byte, cfg image.Config, format string) error {
	cost, err := decodeCost(data, cfg, format)
	if err != nil {
		return err
	}
	if cost > MaxImageDecodeBytes {
		return fmt.Errorf("image too costly to decode: %dx%d %s needs ~%d MiB, limit %d MiB",
			cfg.Width, cfg.Height, format, cost>>20, MaxImageDecodeBytes>>20)
	}
	return nil
}

// decodeCost returns a conservative estimate of the bytes the decoder for
// format will allocate to decode data (header already parsed into cfg).
func decodeCost(data []byte, cfg image.Config, format string) (int64, error) {
	w, h := int64(cfg.Width), int64(cfg.Height)
	px := w * h
	var cost int64
	switch format {
	case "jpeg":
		c, err := jpegDecodeCost(data)
		if err != nil {
			return 0, err
		}
		cost = c
	case "png":
		c, err := pngDecodeCost(data, w, h)
		if err != nil {
			return 0, err
		}
		cost = c
	case "webp":
		c, err := webpDecodeCost(data, w, h)
		if err != nil {
			return 0, err
		}
		cost = c
	case "gif":
		// One paletted frame (frames may not exceed the logical screen).
		cost = px
	default:
		return 0, fmt.Errorf("no decode-cost model for format %q", format)
	}
	return cost + decodeOverheadBytes, nil
}

var errJPEGHeader = errors.New("jpeg: cannot read frame header for decode-cost estimate")

// jpegDecodeCost mirrors the allocations of Go's image/jpeg decoder. It
// walks the markers up to the first SOS, as the decoder does, reading SOF0/
// SOF1/SOF2 (components, sampling, progressive), APP0 JFIF and APP14 Adobe.
func jpegDecodeCost(data []byte) (int64, error) {
	if len(data) < 4 || data[0] != 0xFF || data[1] != 0xD8 {
		return 0, errJPEGHeader
	}
	var (
		jfif, adobe, progressive, haveSOF bool
		adobeTransform                    byte
		w, h                              int64
		ids                               []byte
		hs, vs                            []int64
	)
	i := 2
	for i < len(data) {
		// Skip anything up to the next 0xFF, then any fill 0xFF bytes.
		for i < len(data) && data[i] != 0xFF {
			i++
		}
		for i < len(data) && data[i] == 0xFF {
			i++
		}
		if i >= len(data) {
			break
		}
		marker := data[i]
		i++
		if marker == 0x00 || marker == 0x01 || (marker >= 0xD0 && marker <= 0xD8) {
			continue // stuffed byte, TEM, RSTn, SOI: no length
		}
		if marker == 0xD9 || i+2 > len(data) {
			break
		}
		segLen := int(binary.BigEndian.Uint16(data[i:]))
		if segLen < 2 || i+segLen > len(data) {
			break
		}
		seg := data[i+2 : i+segLen]
		switch {
		case marker == 0xDA: // SOS: the decoder has everything it needs
			i = len(data)
			continue
		case marker == 0xE0 && len(seg) >= 5 && string(seg[:5]) == "JFIF\x00":
			jfif = true
		case marker == 0xEE && len(seg) >= 12 && string(seg[:5]) == "Adobe":
			adobe, adobeTransform = true, seg[11]
		case marker == 0xC0 || marker == 0xC1 || marker == 0xC2:
			if haveSOF || len(seg) < 6 {
				return 0, errJPEGHeader
			}
			haveSOF, progressive = true, marker == 0xC2
			h = int64(binary.BigEndian.Uint16(seg[1:]))
			w = int64(binary.BigEndian.Uint16(seg[3:]))
			n := int(seg[5])
			if len(seg) < 6+3*n {
				return 0, errJPEGHeader
			}
			for c := 0; c < n; c++ {
				ids = append(ids, seg[6+3*c])
				hs = append(hs, int64(seg[7+3*c]>>4))
				vs = append(vs, int64(seg[7+3*c]&0x0F))
			}
		}
		i += segLen
	}
	n := len(ids)
	if !haveSOF || w <= 0 || h <= 0 || (n != 1 && n != 3 && n != 4) {
		return 0, errJPEGHeader
	}

	var hmax, vmax int64 = 1, 1
	for c := range n {
		if hs[c] < 1 || hs[c] > 4 || vs[c] < 1 || vs[c] > 4 {
			return 0, errJPEGHeader
		}
		hmax, vmax = max(hmax, hs[c]), max(vmax, vs[c])
	}
	if n == 1 {
		hmax, vmax, hs[0], vs[0] = 1, 1, 1, 1 // a single component is never subsampled
	}
	mcuX := (w + 8*hmax - 1) / (8 * hmax)
	mcuY := (h + 8*vmax - 1) / (8 * vmax)

	var cost int64
	for c := range n {
		blocks := mcuX * mcuY * hs[c] * vs[c]
		cost += blocks * 64 // the component's sample plane (Y/Cb/Cr, gray, or K)
		if progressive {
			cost += blocks * 256 // 64 int32 coefficients per block
		}
	}
	isRGB := n == 3 && !jfif && ((adobe && adobeTransform == 0) || (ids[0] == 'R' && ids[1] == 'G' && ids[2] == 'B'))
	if n == 4 || isRGB {
		cost += 4 * w * h // CMYK output, or the RGBA conversion
	}
	return cost, nil
}

// pngDecodeCost uses the IHDR (always the first chunk): 1 B/px for
// paletted images, 8 B/px for 16-bit, otherwise 4 B/px (8-bit gray with tRNS
// also decodes to NRGBA). Adam7 allocates the pass images as well.
func pngDecodeCost(data []byte, w, h int64) (int64, error) {
	if len(data) < 33 || string(data[12:16]) != "IHDR" {
		return 0, errors.New("png: missing IHDR for decode-cost estimate")
	}
	depth, colorType, interlace := data[24], data[25], data[28]
	bpp := int64(4)
	switch {
	case colorType == 3:
		bpp = 1
	case depth == 16:
		bpp = 8
	}
	cost := w * h * bpp
	if interlace == 1 {
		cost *= 2
	}
	// Two filter rows (current and previous) of up to 8 bytes per pixel.
	return cost + 2*(8*w+1), nil
}

// webpDecodeCost: lossy VP8 decodes to 4:2:0 YCbCr over 16-px aligned
// macroblocks (<2 B/px); lossless VP8L to a 4 B/px buffer plus up to one
// more for transforms (8 B/px); VP8X (extended) may carry a VP8L image or a
// VP8 image with an alpha plane that is itself VP8L-coded, so it is charged
// 2 + 1 + 8 B/px.
func webpDecodeCost(data []byte, w, h int64) (int64, error) {
	if len(data) < 16 || string(data[0:4]) != "RIFF" || string(data[8:12]) != "WEBP" {
		return 0, errors.New("webp: missing RIFF header for decode-cost estimate")
	}
	aw, ah := (w+15)/16*16, (h+15)/16*16
	switch string(data[12:16]) {
	case "VP8 ":
		return aw * ah * 2, nil
	case "VP8L":
		return w * h * 8, nil
	case "VP8X":
		return aw*ah*2 + w*h*(1+8), nil
	default:
		return 0, errors.New("webp: unknown chunk for decode-cost estimate")
	}
}
