package backend

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"strings"
	"testing"
)

// makeJPEG creates a minimal JPEG image of the given dimensions.
func makeJPEG(w, h int) []byte {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	var buf bytes.Buffer
	jpeg.Encode(&buf, img, &jpeg.Options{Quality: 10})
	return buf.Bytes()
}

// makePNG creates a minimal PNG image of the given dimensions.
func makePNG(w, h int) []byte {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	img.Set(0, 0, color.White)
	var buf bytes.Buffer
	png.Encode(&buf, img)
	return buf.Bytes()
}

// makePNGHeader crafts a valid PNG with a proper IHDR claiming arbitrary
// dimensions. Uses a CRC so DecodeConfig accepts the header. The IDAT/IEND
// chunks are minimal — enough for DecodeConfig but not full decode.
func makePNGHeader(w, h uint32) []byte {
	var buf bytes.Buffer
	// PNG magic
	buf.Write([]byte{0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A})

	// Build IHDR data
	ihdr := make([]byte, 13)
	binary.BigEndian.PutUint32(ihdr[0:4], w)
	binary.BigEndian.PutUint32(ihdr[4:8], h)
	ihdr[8] = 8  // bit depth
	ihdr[9] = 2  // color type RGB
	ihdr[10] = 0 // compression
	ihdr[11] = 0 // filter
	ihdr[12] = 0 // interlace

	// Write IHDR chunk with valid CRC
	writeChunk(&buf, []byte("IHDR"), ihdr)
	// Write empty IEND to make it a minimally valid PNG structure
	writeChunk(&buf, []byte("IEND"), nil)

	return buf.Bytes()
}

func writeChunk(w *bytes.Buffer, chunkType, data []byte) {
	// length
	l := make([]byte, 4)
	binary.BigEndian.PutUint32(l, uint32(len(data)))
	w.Write(l)
	// type + data for CRC
	crcData := append(chunkType, data...)
	w.Write(crcData)
	// CRC32
	crc := crc32Sum(crcData)
	c := make([]byte, 4)
	binary.BigEndian.PutUint32(c, crc)
	w.Write(c)
}

func crc32Sum(data []byte) uint32 {
	// CRC-32/ISO-HDLC (same as Go's hash/crc32 IEEE)
	var table [256]uint32
	for i := range table {
		c := uint32(i)
		for j := 0; j < 8; j++ {
			if c&1 != 0 {
				c = 0xedb88320 ^ (c >> 1)
			} else {
				c >>= 1
			}
		}
		table[i] = c
	}
	crc := ^uint32(0)
	for _, b := range data {
		crc = table[byte(crc)^b] ^ (crc >> 8)
	}
	return ^crc
}

func TestCheckImageConfig_ValidDimensions(t *testing.T) {
	cases := []struct {
		name string
		w, h int
	}{
		{"1x1", 1, 1},
		{"typical cover 640x640", 640, 640},
		{"large cover 3000x3000", 3000, 3000},
		{"max dimension 16384x1", MaxImageDimension, 1},
		{"max square within pixel budget", 10000, 10000},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := image.Config{Width: tc.w, Height: tc.h}
			if err := CheckImageConfig(cfg); err != nil {
				t.Errorf("expected valid, got: %v", err)
			}
		})
	}
}

func TestCheckImageConfig_InvalidDimensions(t *testing.T) {
	cases := []struct {
		name string
		w, h int
	}{
		{"zero width", 0, 100},
		{"zero height", 100, 0},
		{"negative width", -1, 100},
		{"negative height", 100, -1},
		{"exceeds max dimension width", MaxImageDimension + 1, 100},
		{"exceeds max dimension height", 100, MaxImageDimension + 1},
		{"exceeds max pixels", 10001, 10000}, // 100_010_000 > 100M
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := image.Config{Width: tc.w, Height: tc.h}
			if err := CheckImageConfig(cfg); err == nil {
				t.Errorf("expected rejection for %d×%d", tc.w, tc.h)
			}
		})
	}
}

func TestSafeDecodeConfig_ValidJPEG(t *testing.T) {
	data := makeJPEG(100, 200)
	cfg, format, err := SafeDecodeConfig(data)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Width != 100 || cfg.Height != 200 {
		t.Errorf("got %d×%d, want 100×200", cfg.Width, cfg.Height)
	}
	if format != "jpeg" {
		t.Errorf("got format %q, want jpeg", format)
	}
}

func TestSafeDecodeConfig_ValidPNG(t *testing.T) {
	data := makePNG(50, 50)
	cfg, format, err := SafeDecodeConfig(data)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Width != 50 || cfg.Height != 50 {
		t.Errorf("got %d×%d, want 50×50", cfg.Width, cfg.Height)
	}
	if format != "png" {
		t.Errorf("got format %q, want png", format)
	}
}

func TestSafeDecodeConfig_RejectsOversizedDimensions(t *testing.T) {
	// Craft a PNG header claiming to be 20000×20000 (exceeds MaxImageDimension).
	data := makePNGHeader(20000, 20000)
	_, _, err := SafeDecodeConfig(data)
	if err == nil {
		t.Fatal("expected rejection for 20000×20000 image")
	}
	if !strings.Contains(err.Error(), "too large") {
		t.Errorf("error should mention 'too large', got: %v", err)
	}
}

func TestSafeDecodeConfig_RejectsDecompressionBomb(t *testing.T) {
	// 16384×7000 = 114_688_000 pixels > MaxImagePixels (100M), both dims ≤ 16384.
	data := makePNGHeader(16384, 7000)
	_, _, err := SafeDecodeConfig(data)
	if err == nil {
		t.Fatal("expected rejection for decompression bomb (114M pixels)")
	}
	if !strings.Contains(err.Error(), "too many pixels") {
		t.Errorf("error should mention 'too many pixels', got: %v", err)
	}
}

func TestSafeDecodeConfig_RejectsMalformed(t *testing.T) {
	_, _, err := SafeDecodeConfig([]byte("not an image"))
	if err == nil {
		t.Fatal("expected error for malformed data")
	}
}

func TestSafeDecode_ValidImage(t *testing.T) {
	data := makeJPEG(64, 64)
	img, format, err := SafeDecode(data)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if format != "jpeg" {
		t.Errorf("got format %q, want jpeg", format)
	}
	b := img.Bounds()
	if b.Dx() != 64 || b.Dy() != 64 {
		t.Errorf("decoded image %d×%d, want 64×64", b.Dx(), b.Dy())
	}
}

func TestSafeDecode_RejectsOversized(t *testing.T) {
	// This exercises the dimension check inside SafeDecode (config check before
	// full decode). We use a header-only bomb so the test stays fast.
	data := makePNGHeader(20000, 1)
	_, _, err := SafeDecode(data)
	if err == nil {
		t.Fatal("expected rejection for oversized image")
	}
}

func TestSafeDecodeReader_EnforcesByteLimit(t *testing.T) {
	// 10 bytes of data with a 5-byte limit.
	r := strings.NewReader("1234567890")
	_, _, err := SafeDecodeReader(r, 5)
	if err == nil {
		t.Fatal("expected byte-limit error")
	}
	if !strings.Contains(err.Error(), "byte limit") {
		t.Errorf("error should mention 'byte limit', got: %v", err)
	}
}

func TestLimitedCopy_WithinLimit(t *testing.T) {
	src := strings.NewReader("hello")
	var dst bytes.Buffer
	n, err := LimitedCopy(&dst, src, 100)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if n != 5 {
		t.Errorf("copied %d bytes, want 5", n)
	}
	if dst.String() != "hello" {
		t.Errorf("content = %q, want hello", dst.String())
	}
}

func TestLimitedCopy_ExceedsLimit(t *testing.T) {
	src := strings.NewReader("hello world")
	var dst bytes.Buffer
	_, err := LimitedCopy(&dst, src, 5)
	if err == nil {
		t.Fatal("expected limit error")
	}
	if !strings.Contains(err.Error(), "byte limit") {
		t.Errorf("error should mention 'byte limit', got: %v", err)
	}
}

func TestLimitedCopy_ExactLimit(t *testing.T) {
	src := strings.NewReader("12345")
	var dst bytes.Buffer
	n, err := LimitedCopy(&dst, src, 5)
	if err != nil {
		t.Fatalf("unexpected error at exact limit: %v", err)
	}
	if n != 5 {
		t.Errorf("copied %d bytes, want 5", n)
	}
}

func TestLimitedCopy_EmptySource(t *testing.T) {
	src := strings.NewReader("")
	var dst bytes.Buffer
	n, err := LimitedCopy(&dst, src, 100)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if n != 0 {
		t.Errorf("copied %d bytes, want 0", n)
	}
}

func TestToEmbeddable_PassesThroughJPEG(t *testing.T) {
	data := makeJPEG(100, 100)
	out, mime, err := toEmbeddable(data)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if mime != "image/jpeg" {
		t.Errorf("mime = %q, want image/jpeg", mime)
	}
	if !bytes.Equal(out, data) {
		t.Error("JPEG should be passed through unchanged")
	}
}

func TestToEmbeddable_PassesThroughPNG(t *testing.T) {
	data := makePNG(100, 100)
	out, mime, err := toEmbeddable(data)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if mime != "image/png" {
		t.Errorf("mime = %q, want image/png", mime)
	}
	if !bytes.Equal(out, data) {
		t.Error("PNG should be passed through unchanged")
	}
}

func TestToEmbeddable_RejectsMalformed(t *testing.T) {
	_, _, err := toEmbeddable([]byte("not an image"))
	if err == nil {
		t.Fatal("expected error for malformed data")
	}
}

// Verify that SafeDecodeReader with a reader that exactly meets the limit
// still decodes successfully.
func TestSafeDecodeReader_ExactLimitValid(t *testing.T) {
	data := makeJPEG(8, 8)
	limit := int64(len(data))
	r := io.NopCloser(bytes.NewReader(data))
	img, format, err := SafeDecodeReader(r, limit)
	if err != nil {
		t.Fatalf("unexpected error at exact limit: %v", err)
	}
	if format != "jpeg" {
		t.Errorf("format = %q, want jpeg", format)
	}
	b := img.Bounds()
	if b.Dx() != 8 || b.Dy() != 8 {
		t.Errorf("decoded %d×%d, want 8×8", b.Dx(), b.Dy())
	}
}
