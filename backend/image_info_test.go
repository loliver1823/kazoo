package backend

// Blocker 1 (AUD-004/AUD-019): GetImageInfo must never return partially
// validated bytes. These tests call the production GetImageInfo with local
// files and an httptest server.

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"image"
	"image/color"
	"image/gif"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// webpLossless6x4 is a 6x4 lossless WebP (42 bytes) produced by Pillow 11.3
// (Image.new("RGB",(6,4)).save(..., "WEBP", lossless=True)). Go has no WebP
// encoder, so the fixture is a literal.
const webpLossless6x4 = "5249464622000000574542505650384c160000002f05c000000f702be42bf85ec163fea305f313d1ff70"

func makeWebP() []byte {
	b, err := hex.DecodeString(webpLossless6x4)
	if err != nil {
		panic(err)
	}
	return b
}

func makeGIF(w, h int) []byte {
	img := image.NewPaletted(image.Rect(0, 0, w, h), color.Palette{color.Black, color.White})
	var buf bytes.Buffer
	if err := gif.Encode(&buf, img, nil); err != nil {
		panic(err)
	}
	return buf.Bytes()
}

func writeTemp(t *testing.T, name string, data []byte) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// truncatedJPEG is header-valid (SafeDecodeConfig accepts it) but its scan
// data is cut in half, so a full decode fails.
func truncatedJPEG(t *testing.T) []byte {
	t.Helper()
	full := makeJPEG(200, 200)
	trunc := full[:len(full)/2]
	if _, _, err := SafeDecodeConfig(trunc); err != nil {
		t.Fatalf("fixture: truncated JPEG header should still parse: %v", err)
	}
	return trunc
}

func TestGetImageInfo_RejectsHeaderValidTruncatedJPEG(t *testing.T) {
	p := writeTemp(t, "cover.jpg", truncatedJPEG(t))
	info, err := GetImageInfo(p)
	if err == nil {
		t.Fatal("GetImageInfo accepted a truncated JPEG")
	}
	if info != (ImageInfo{}) {
		t.Fatalf("returned data alongside the error: %+v", info)
	}
}

func TestGetImageInfo_RejectsHeaderOnlyPNG(t *testing.T) {
	p := writeTemp(t, "cover.png", makePNGHeader(100, 100))
	if info, err := GetImageInfo(p); err == nil || info.DataURL != "" {
		t.Fatalf("header-only PNG: info=%+v err=%v; want error and no data URL", info, err)
	}
}

func TestGetImageInfo_RejectsTruncatedPNGOverHTTP(t *testing.T) {
	full := makePNG(300, 300)
	trunc := full[:len(full)*2/3]
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		w.Write(trunc)
	}))
	defer ts.Close()

	if info, err := GetImageInfo(ts.URL + "/cover.png"); err == nil || info.DataURL != "" {
		t.Fatalf("truncated PNG over HTTP: info=%+v err=%v; want error and no data URL", info, err)
	}
}

// Each supported format is reported with its own MIME type and the exact
// bytes, even when the file name claims another format.
func TestGetImageInfo_DataURLUsesValidatedFormat(t *testing.T) {
	cases := []struct {
		name, file string
		data       []byte
		w, h       int
		format     string
		mime       string
	}{
		{"jpeg", "art.png", makeJPEG(40, 30), 40, 30, "JPEG", "image/jpeg"},
		{"png", "art.jpg", makePNG(20, 10), 20, 10, "PNG", "image/png"},
		{"webp", "art.jpg", makeWebP(), 6, 4, "WEBP", "image/webp"},
		{"gif", "art.jpg", makeGIF(5, 7), 5, 7, "GIF", "image/gif"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			info, err := GetImageInfo(writeTemp(t, tc.file, tc.data))
			if err != nil {
				t.Fatal(err)
			}
			if info.Width != tc.w || info.Height != tc.h || info.Format != tc.format {
				t.Fatalf("got %dx%d %s, want %dx%d %s", info.Width, info.Height, info.Format, tc.w, tc.h, tc.format)
			}
			prefix := "data:" + tc.mime + ";base64,"
			if !strings.HasPrefix(info.DataURL, prefix) {
				t.Fatalf("data URL starts %q, want %q", info.DataURL[:min(40, len(info.DataURL))], prefix)
			}
			payload, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(info.DataURL, prefix))
			if err != nil || !bytes.Equal(payload, tc.data) {
				t.Fatalf("data URL payload differs from the validated bytes (err=%v)", err)
			}
		})
	}
}

// fakeFormatMagic registers a decoder for a format Kazoo does not allow, to
// prove the allowlist rejects any registered-but-unlisted format.
const fakeFormatMagic = "KZTESTFMT"

func init() {
	image.RegisterFormat("kazoo-test", fakeFormatMagic,
		func(r io.Reader) (image.Image, error) { return image.NewGray(image.Rect(0, 0, 1, 1)), nil },
		func(r io.Reader) (image.Config, error) {
			return image.Config{ColorModel: color.GrayModel, Width: 1, Height: 1}, nil
		})
}

func TestImageValidation_RejectsRegisteredButUnlistedFormat(t *testing.T) {
	data := []byte(fakeFormatMagic + "payload")
	if _, _, err := SafeDecodeConfig(data); err == nil || !strings.Contains(err.Error(), "unsupported image format") {
		t.Fatalf("SafeDecodeConfig: err = %v, want unsupported-format rejection", err)
	}
	if _, _, err := ValidateImageBytes(data); err == nil {
		t.Fatal("ValidateImageBytes accepted an unlisted format")
	}
	if info, err := GetImageInfo(writeTemp(t, "x.jpg", data)); err == nil {
		t.Fatalf("GetImageInfo accepted an unlisted format: %+v", info)
	}
}
